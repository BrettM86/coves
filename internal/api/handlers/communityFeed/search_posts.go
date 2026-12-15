package communityFeed

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"

	"Coves/internal/api/handlers/common"
	"Coves/internal/api/middleware"
	"Coves/internal/core/blueskypost"
	"Coves/internal/core/communityFeeds"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/internal/core/votes"
)

// SearchPostsHandler serves social.coves.feed.searchPosts.
type SearchPostsHandler struct {
	service        communityFeeds.Service
	voteService    votes.Service
	blueskyService blueskypost.Service
	authority      moderation.Authority
	instanceDID    string
	communities    moderation.CommunityViewer
}

// NewSearchPostsHandler creates the post search handler.
func NewSearchPostsHandler(service communityFeeds.Service, voteService votes.Service, blueskyService blueskypost.Service) *SearchPostsHandler {
	return &SearchPostsHandler{
		service:        service,
		voteService:    voteService,
		blueskyService: blueskyService,
	}
}

// WithViewerModeration makes the handler report, in viewer.moderation, the
// moderation actions an instance admin viewer may take on each post.
func (h *SearchPostsHandler) WithViewerModeration(authority moderation.Authority, instanceDID string) *SearchPostsHandler {
	if authority == nil || instanceDID == "" {
		panic("communityFeed.SearchPostsHandler.WithViewerModeration: authority and instanceDID are required")
	}
	h.authority = authority
	h.instanceDID = instanceDID
	return h
}

// HandleSearchPosts handles GET /xrpc/social.coves.feed.searchPosts.
func (h *SearchPostsHandler) HandleSearchPosts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	query := r.URL.Query()
	searchQuery := query.Get("q")
	if searchQuery == "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest", "q parameter is required")
		return
	}

	req := communityFeeds.SearchPostsRequest{
		Query:     searchQuery,
		Community: query.Get("community"),
		ViewerDID: middleware.GetUserDID(r),
		Sort:      query.Get("sort"),
		Timeframe: query.Get("timeframe"),
	}
	if _, present := query["limit"]; present {
		limit, err := strconv.Atoi(query.Get("limit"))
		if err != nil {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "limit must be an integer")
			return
		}
		if limit < 1 {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "limit must be at least 1")
			return
		}
		req.Limit = limit
	}
	if cursor := query.Get("cursor"); cursor != "" {
		req.Cursor = &cursor
	}

	response, err := h.service.SearchPosts(r.Context(), req)
	if err != nil {
		// Search errors can quote the query, so their text stays out of the logs.
		errorMapper.WriteWithoutErrorText(w, err)
		return
	}
	if response.Feed == nil {
		response.Feed = []*communityFeeds.FeedViewPost{}
	}

	processFeedPosts(r, response.Feed, h.voteService, h.blueskyService, h.authority, h.instanceDID, h.communities)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("ERROR: Failed to encode post search response: %v", err)
	}
}

// WithCommunityViewerModeration makes the handler report, in
// viewer.communityModeration, the community moderation actions the viewer may
// take on each post.
func (h *SearchPostsHandler) WithCommunityViewerModeration(viewer moderation.CommunityViewer) *SearchPostsHandler {
	if viewer == nil {
		panic("communityFeed.SearchPostsHandler.WithCommunityViewerModeration: viewer is required")
	}
	h.communities = viewer
	return h
}

// processFeedPosts adds the viewer's vote state and moderation actions to each
// post and resolves its blob URLs and embeds.
func processFeedPosts(r *http.Request, feed []*communityFeeds.FeedViewPost, voteService votes.Service, blueskyService blueskypost.Service,
	authority moderation.Authority, instanceDID string, communityViewer moderation.CommunityViewer,
) {
	common.PopulateViewerVoteState(r.Context(), r, voteService, feed)
	common.PopulateViewerModeration(r, authority, instanceDID, feed)
	common.PopulateCommunityViewerModeration(r, communityViewer, feed)
	for _, feedPost := range feed {
		if feedPost.Post != nil {
			posts.TransformBlobRefsToURLs(feedPost.Post)
			posts.TransformPostEmbeds(r.Context(), feedPost.Post, blueskyService)
		}
	}
}
