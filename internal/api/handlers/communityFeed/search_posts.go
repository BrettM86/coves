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
	SavedLookup    common.SavedLookup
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
	var cards common.ResponseCards
	feed := make([]*communityFeeds.FeedViewPost, len(response.Feed))
	for i, item := range response.Feed {
		feed[i] = new(*item)
		feed[i].Post = cards.Post(item.Post)
	}

	common.PopulateViewerVoteState(r.Context(), r, h.voteService, feed)
	common.PopulateViewerModeration(r, h.authority, h.instanceDID, feed)
	common.PopulateCommunityViewerModeration(r, h.communities, feed)
	for _, post := range cards.Posts {
		posts.TransformBlobRefsToURLs(post)
		posts.TransformPostEmbeds(r.Context(), post, h.blueskyService)
	}
	h.SavedLookup.Populate(r, cards.Posts, nil)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(communityFeeds.FeedResponse{Feed: feed, Cursor: response.Cursor}); err != nil {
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
