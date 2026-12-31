package post

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"

	"Coves/internal/api/handlers/common"
	"Coves/internal/api/middleware"
	"Coves/internal/core/blueskypost"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/internal/core/votes"
)

// maxURILength caps each URI to prevent abuse via oversized query params.
// The batch size limit is shared with the service layer via posts.MaxGetPostsURIs.
const maxURILength = 512

// GetHandler handles batch post retrieval by AT-URI.
// Implements social.coves.community.post.get (feed hydration + permalink/cold-load).
type GetHandler struct {
	SavedLookup    common.SavedLookup
	service        posts.Service
	voteService    votes.Service
	blueskyService blueskypost.Service
	authority      moderation.Authority
	instanceDID    string
	communities    moderation.CommunityViewer
}

// NewGetHandler creates a new get handler.
// voteService is used to populate the viewer's vote state (may be nil);
// WithViewerModeration adds the viewer's moderation actions.
// blueskyService is used to resolve embedded Bluesky posts (may be nil).
func NewGetHandler(service posts.Service, voteService votes.Service, blueskyService blueskypost.Service) *GetHandler {
	return &GetHandler{
		service:        service,
		voteService:    voteService,
		blueskyService: blueskyService,
	}
}

// WithViewerModeration makes the handler report, in viewer.moderation, the
// moderation actions an instance admin viewer may take on each live post and removal tombstone.
func (h *GetHandler) WithViewerModeration(authority moderation.Authority, instanceDID string) *GetHandler {
	if authority == nil || instanceDID == "" {
		panic("post.GetHandler.WithViewerModeration: authority and instanceDID are required")
	}
	h.authority = authority
	h.instanceDID = instanceDID
	return h
}

// HandleGet handles GET /xrpc/social.coves.community.post.get?uris=at://...&uris=at://...
// Batch-fetches post views by AT-URI for feed hydration and permalink rendering.
// Posts are returned in the same order as the input URIs; missing or deleted posts
// are returned as notFoundPost markers ({uri, notFound: true}).
func (h *GetHandler) HandleGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse and validate the repeated `uris` query parameter
	uris := r.URL.Query()["uris"]
	if len(uris) == 0 {
		writeError(w, http.StatusBadRequest, "InvalidRequest", "uris parameter is required")
		return
	}
	if len(uris) > posts.MaxGetPostsURIs {
		writeError(w, http.StatusBadRequest, "InvalidRequest", fmt.Sprintf("too many URIs (max %d)", posts.MaxGetPostsURIs))
		return
	}
	for _, uri := range uris {
		if len(uri) > maxURILength {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "URI exceeds maximum length")
			return
		}
	}

	// Optional viewer DID (set by OptionalAuth) for viewer-specific state
	viewerDID := middleware.GetUserDID(r)

	shared, err := h.service.GetPosts(r.Context(), posts.GetPostsRequest{
		URIs:      uris,
		ViewerDID: viewerDID,
	})
	if err != nil {
		handleServiceError(w, err)
		return
	}

	results := make([]*posts.PostResult, len(shared))
	cards := make([]*posts.PostView, 0, len(results))
	projected := make(map[*posts.PostView]*posts.PostView)
	tombstones := make([]*posts.ModeratedPost, 0, len(results))
	for i, original := range shared {
		res := new(*original)
		if source := original.Post; source != nil {
			// Repeated URIs share a source. Resolve even unavailable quotes once,
			// but keep each occurrence's viewer independent.
			if card := projected[source]; card != nil {
				res.Post = common.ResponsePost(card)
			} else {
				res.Post = common.ResponsePost(source)
				posts.TransformBlobRefsToURLs(res.Post)
				posts.TransformPostEmbeds(r.Context(), res.Post, h.blueskyService)
				projected[source] = res.Post
			}
			cards = append(cards, res.Post)
		}
		if res.Removed != nil {
			res.Removed = new(*res.Removed)
			res.Removed.Viewer = nil
		}
		if res.Moderated != nil {
			res.Moderated = new(*res.Moderated)
			if res.Moderated.Viewer != nil {
				res.Moderated.Viewer = new(*res.Moderated.Viewer)
			}
			tombstones = append(tombstones, res.Moderated)
		}
		results[i] = res
	}
	common.PopulateViewerVoteState(r.Context(), r, h.voteService, results)
	common.PopulateViewerModeration(r, h.authority, h.instanceDID, results)
	common.PopulateModeratedPostViewerModeration(r, h.authority, h.instanceDID, tombstones)
	common.PopulatePostResultsCommunityViewerModeration(r, h.communities, results)
	h.SavedLookup.Populate(r, cards, nil)

	// Build the union output array in request order. Every slot must be exactly one
	// union member (postView, blockedPost, or notFoundPost); a result with no member
	// set is an internal bug and must not be emitted as a null array entry, which would
	// violate the lexicon's union.
	out := make([]interface{}, len(results))
	for i, res := range results {
		member, ok := res.Member()
		if !ok {
			log.Printf("ERROR: getPosts result %d has no union member set", i)
			writeError(w, http.StatusInternalServerError, "InternalServerError", "Failed to assemble response")
			return
		}
		out[i] = member
	}

	// Pre-encode to a buffer so an encoding failure still yields a proper error response
	responseBytes, err := json.Marshal(map[string]interface{}{"posts": out})
	if err != nil {
		log.Printf("ERROR: Failed to encode getPosts response: %v", err)
		writeError(w, http.StatusInternalServerError, "InternalServerError", "Failed to encode response")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(responseBytes); err != nil {
		log.Printf("ERROR: Failed to write getPosts response: %v", err)
	}
}

// WithCommunityViewerModeration makes the handler report, in
// viewer.communityModeration, the community moderation actions the viewer may
// take on each live post and removal tombstone.
func (h *GetHandler) WithCommunityViewerModeration(viewer moderation.CommunityViewer) *GetHandler {
	if viewer == nil {
		panic("post.GetHandler.WithCommunityViewerModeration: viewer is required")
	}
	h.communities = viewer
	return h
}
