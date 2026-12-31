// Package comments provides HTTP handlers for the comment query API.
// These handlers follow XRPC conventions and integrate with the comments service layer.
package comments

import (
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strconv"

	"Coves/internal/api/handlers/common"
	"Coves/internal/api/middleware"
	"Coves/internal/core/comments"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/internal/core/votes"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

// GetCommentsHandler handles comment retrieval for posts
type GetCommentsHandler struct {
	service     Service
	voteService votes.Service
	authority   moderation.Authority
	instanceDID string
	communities moderation.CommunityViewer
	SavedLookup common.SavedLookup
}

// Service defines the interface for comment business logic.
type Service interface {
	GetComments(r *http.Request, req *GetCommentsRequest) (*comments.GetCommentsResponse, error)
}

// GetCommentsRequest represents the query parameters for fetching comments
// Matches social.coves.community.comment.getComments lexicon input
type GetCommentsRequest struct {
	Cursor     *string `json:"cursor,omitempty"`
	ViewerDID  *string `json:"-"`
	PostURI    string  `json:"post"`
	ParentRkey string  `json:"parentRkey,omitempty"`
	Feed       string  `json:"feed,omitempty"`
	Sort       string  `json:"sort,omitempty"`
	Timeframe  string  `json:"timeframe,omitempty"`
	Depth      int     `json:"depth,omitempty"`
	Limit      int     `json:"limit,omitempty"`
}

// NewGetCommentsHandler creates a new handler for fetching comments.
// authority decides whether the viewer is an instance admin; instanceDID
// identifies this instance's own removals and labels. Both are required.
func NewGetCommentsHandler(service Service, voteService votes.Service, authority moderation.Authority, instanceDID string) *GetCommentsHandler {
	if authority == nil || instanceDID == "" {
		panic("comments.NewGetCommentsHandler: authority and instanceDID are required")
	}
	return &GetCommentsHandler{
		service:     service,
		voteService: voteService,
		authority:   authority,
		instanceDID: instanceDID,
	}
}

// HandleGetComments handles GET /xrpc/social.coves.feed.getComments
// Retrieves comments on a post with threading support
func (h *GetCommentsHandler) HandleGetComments(w http.ResponseWriter, r *http.Request) {
	// 1. Only allow GET method
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// 2. Parse query parameters
	query := r.URL.Query()
	post := query.Get("post")
	parentRkey := query.Get("parentRkey")
	feed := query.Get("feed")
	sort := query.Get("sort")
	timeframe := query.Get("timeframe")
	depthStr := query.Get("depth")
	limitStr := query.Get("limit")
	cursor := query.Get("cursor")

	// 3. Validate required parameters
	if post == "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest", "post parameter is required")
		return
	}

	// 3b. Validate parentRkey syntax if provided (optional; scopes response to a comment subtree)
	if parentRkey != "" {
		if _, err := syntax.ParseRecordKey(parentRkey); err != nil {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "parentRkey must be a valid record key")
			return
		}
	}

	// 3c. Validate feed syntax if provided (the comment generator's at-uri)
	if feed != "" {
		if _, err := syntax.ParseATURI(feed); err != nil {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "feed must be a valid at-uri")
			return
		}
	}

	// 4. Parse and validate depth with default
	depth := 10 // Default depth
	if depthStr != "" {
		parsed, err := strconv.Atoi(depthStr)
		if err != nil {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "depth must be a valid integer")
			return
		}
		if parsed < 0 {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "depth must be non-negative")
			return
		}
		depth = parsed
	}

	// 5. Parse and validate limit with default and max
	limit := 50 // Default limit
	if limitStr != "" {
		parsed, err := strconv.Atoi(limitStr)
		if err != nil {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "limit must be a valid integer")
			return
		}
		if parsed < 1 {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "limit must be positive")
			return
		}
		if parsed > 100 {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "limit cannot exceed 100")
			return
		}
		limit = parsed
	}

	// 6. Validate sort parameter (if provided)
	if sort != "" && sort != "hot" && sort != "top" && sort != "new" {
		writeError(w, http.StatusBadRequest, "InvalidRequest",
			"sort must be one of: hot, top, new")
		return
	}

	// 7. Validate timeframe values. Which feed accepts a timeframe is the
	// service's rule, since it depends on the resolved feed.
	if timeframe != "" {
		validTimeframes := map[string]bool{
			"hour": true, "day": true, "week": true,
			"month": true, "year": true, "all": true,
		}
		if !validTimeframes[timeframe] {
			writeError(w, http.StatusBadRequest, "InvalidRequest",
				"timeframe must be one of: hour, day, week, month, year, all")
			return
		}
	}

	// 8. Extract viewer DID from context (set by OptionalAuth middleware)
	viewerDID := middleware.GetUserDID(r)
	var viewerPtr *string
	if viewerDID != "" {
		viewerPtr = &viewerDID
	}

	// 9. Build service request
	req := &GetCommentsRequest{
		PostURI:    post,
		ParentRkey: parentRkey,
		Feed:       feed,
		Sort:       sort,
		Timeframe:  timeframe,
		Depth:      depth,
		Limit:      limit,
		Cursor:     ptrOrNil(cursor),
		ViewerDID:  viewerPtr,
	}

	// 10. Call service layer
	resp, err := h.service.GetComments(r, req)
	if err != nil {
		handleServiceError(w, err)
		return
	}

	if resp != nil {
		resp = new(*resp)
		h.populateViewerState(r, resp)
	}

	// 11. Return JSON response
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		// Log encoding errors but don't return error response (headers already sent)
		log.Printf("Failed to encode comments response: %v", err)
	}
}

// ptrOrNil converts an empty string to nil pointer, otherwise returns pointer to string
func ptrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func responseThread(nodes []*comments.ThreadViewComment, cards *common.ResponseCards) []*comments.ThreadViewComment {
	result := slices.Clone(nodes)
	for i, node := range nodes {
		if node != nil {
			result[i] = new(*node)
			result[i].Comment = cards.Comment(node.Comment)
			result[i].Replies = responseThread(node.Replies, cards)
		}
	}
	return result
}

// Include the separate header in the same saved lookup, even on an empty page.
func (h *GetCommentsHandler) populateViewerState(r *http.Request, response *comments.GetCommentsResponse) {
	var cards common.ResponseCards
	response.Comments = responseThread(response.Comments, &cards)
	common.PopulateCommentViewerVoteState(r, h.voteService, cards.Comments)
	common.PopulateCommentViewerModeration(r, h.authority, h.instanceDID, cards.Comments)
	header, _ := response.Post.(*posts.PostView)
	if header != nil {
		header = cards.Post(header)
		response.Post = header
		common.PopulateViewerModeration(r, h.authority, h.instanceDID, []*posts.FeedViewPost{{Post: header}})
	}
	common.PopulateThreadCommunityViewerModeration(r, h.communities, cards.Comments, header)
	h.SavedLookup.Populate(r, cards.Posts, cards.Comments)
}

// WithCommunityViewerModeration makes the handler report, in
// viewer.communityModeration, the community moderation actions the viewer may
// take on each comment.
func (h *GetCommentsHandler) WithCommunityViewerModeration(viewer moderation.CommunityViewer) *GetCommentsHandler {
	if viewer == nil {
		panic("comments.GetCommentsHandler.WithCommunityViewerModeration: viewer is required")
	}
	h.communities = viewer
	return h
}
