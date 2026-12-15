package comments

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"Coves/internal/api/handlers/common"
	"Coves/internal/api/middleware"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/blueskypost"
	"Coves/internal/core/comments"
	coreerrors "Coves/internal/core/errors"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/internal/core/votes"
)

// Comment search parameter bounds, as social.coves.feed.searchComments
// declares them. Lexicon maxLength counts UTF-8 bytes, so lengths are len().
//
// The cursor bound covers the longest cursor the repository can mint. Its
// payload is "commentsearch" (13) + 32-hex scope hash + float32 rank (at most
// 14) + int score (at most 20) + RFC 3339 nano timestamp (at most 32) + the
// comment URI, joined by five 2-byte delimiters, then "::" and a 64-hex HMAC.
// The longest comment URI is "at://" + a 2048-byte DID (DID Core's ceiling)
// + "/social.coves.community.comment/" + a 512-byte record key = 2597 bytes,
// so the payload is at most 2784 bytes and its base64 at most 3712; 4096
// leaves room above that.
const (
	maxCommentSearchQueryLength     = 500
	maxCommentSearchCommunityLength = 320
	maxCommentSearchCursorLength    = 4096
	defaultCommentSearchLimit       = 15
	maxCommentSearchLimit           = 50
	defaultCommentSearchSort        = "relevance"
)

// searchErrorMapper maps comment search service errors to XRPC responses. It
// is separate from errorMapper because search answers an invalid cursor with
// InvalidCursor where getComments answers InvalidRequest. The cursor sentinel
// comes first: comments.IsValidationError would also match it.
var searchErrorMapper = xrpc.NewMapper("commentSearch",
	xrpc.Sentinel(comments.ErrInvalidCursor, http.StatusBadRequest,
		"InvalidCursor", "Invalid pagination cursor"),
	xrpc.Sentinel(comments.ErrCommunityNotFound, http.StatusNotFound,
		"CommunityNotFound", "Community not found"),
	xrpc.MatchDetail(coreerrors.IsValidationError, http.StatusBadRequest, "InvalidRequest"),
)

// SearchCommentsHandler serves social.coves.feed.searchComments.
type SearchCommentsHandler struct {
	service        comments.Service
	voteService    votes.Service
	blueskyService blueskypost.Service
	authority      moderation.Authority
	instanceDID    string
	communities    moderation.CommunityViewer
}

// NewSearchCommentsHandler creates the comment search handler.
func NewSearchCommentsHandler(service comments.Service, voteService votes.Service, blueskyService blueskypost.Service) *SearchCommentsHandler {
	return &SearchCommentsHandler{
		service:        service,
		voteService:    voteService,
		blueskyService: blueskyService,
	}
}

// WithViewerModeration makes the handler report, in viewer.moderation, the
// moderation actions an instance admin viewer may take on each result.
func (h *SearchCommentsHandler) WithViewerModeration(authority moderation.Authority, instanceDID string) *SearchCommentsHandler {
	if authority == nil || instanceDID == "" {
		panic("comments.SearchCommentsHandler.WithViewerModeration: authority and instanceDID are required")
	}
	h.authority = authority
	h.instanceDID = instanceDID
	return h
}

// WithCommunityViewerModeration makes the handler report, in
// viewer.communityModeration, the community moderation actions the viewer may
// take on each result.
func (h *SearchCommentsHandler) WithCommunityViewerModeration(viewer moderation.CommunityViewer) *SearchCommentsHandler {
	if viewer == nil {
		panic("comments.SearchCommentsHandler.WithCommunityViewerModeration: viewer is required")
	}
	h.communities = viewer
	return h
}

// HandleSearchComments handles GET /xrpc/social.coves.feed.searchComments.
func (h *SearchCommentsHandler) HandleSearchComments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	req, message := parseSearchCommentsRequest(r)
	if message != "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest", message)
		return
	}
	req.ViewerDID = middleware.GetUserDID(r)

	response, err := h.service.SearchComments(r.Context(), req)
	if err != nil {
		// Search errors can quote the query, so their text stays out of the logs.
		searchErrorMapper.WriteWithoutErrorText(w, err)
		return
	}
	results := response.Comments
	if results == nil {
		results = []*comments.CommentSearchResult{}
	}

	common.PopulateViewerVoteState(r.Context(), r, h.voteService, results)
	common.PopulateViewerModeration(r, h.authority, h.instanceDID, results)
	common.PopulateCommunityViewerModeration(r, h.communities, results)

	commentViews := make([]*comments.CommentView, 0, len(results))
	// Two results can share a root post view, and the transforms rewrite the
	// view in place.
	transformed := make(map[*posts.PostView]bool, len(results))
	for _, result := range results {
		if result.Post != nil && !transformed[result.Post] {
			transformed[result.Post] = true
			posts.TransformBlobRefsToURLs(result.Post)
			posts.TransformPostEmbeds(r.Context(), result.Post, h.blueskyService)
		}
		if result.Comment != nil {
			commentViews = append(commentViews, result.Comment)
		}
	}
	common.PopulateCommentViewerVoteState(r, h.voteService, commentViews)
	common.PopulateCommentViewerModeration(r, h.authority, h.instanceDID, commentViews)
	common.PopulateCommentCommunityViewerModeration(r, h.communities, commentViews)

	// Pre-encode so an encoding failure can still be answered as an error.
	responseBytes, err := json.Marshal(comments.SearchCommentsResponse{Comments: results, Cursor: response.Cursor})
	if err != nil {
		log.Printf("ERROR: Failed to encode comment search response: %v", err)
		writeError(w, http.StatusInternalServerError, "InternalServerError", "Failed to encode response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(responseBytes); err != nil {
		log.Printf("ERROR: Failed to write comment search response: %v", err)
	}
}

// parseSearchCommentsRequest validates the query parameters and applies their
// defaults. A rejected request returns a non-empty message, which never quotes
// the parameter's value.
func parseSearchCommentsRequest(r *http.Request) (comments.SearchCommentsRequest, string) {
	query := r.URL.Query()
	req := comments.SearchCommentsRequest{
		Sort:  defaultCommentSearchSort,
		Limit: defaultCommentSearchLimit,
	}

	// The byte bound applies to q as sent, before trimming.
	rawQuery := query.Get("q")
	if len(rawQuery) > maxCommentSearchQueryLength {
		return req, "q must be at most 500 bytes"
	}
	req.Query = strings.TrimSpace(rawQuery)
	if req.Query == "" {
		return req, "q parameter is required"
	}
	// Postgres rejects NUL in text, so it is a client error, not a 500.
	if !isSearchableText(req.Query) {
		return req, "q must be valid UTF-8 without NUL characters"
	}

	req.Community = query.Get("community")
	if len(req.Community) > maxCommentSearchCommunityLength {
		return req, "community must be at most 320 bytes"
	}
	if !isSearchableText(req.Community) {
		return req, "community must be valid UTF-8 without NUL characters"
	}

	if sort := query.Get("sort"); sort != "" {
		switch sort {
		case "relevance", "new", "top":
			req.Sort = sort
		default:
			return req, "sort must be one of relevance, new, top"
		}
	}

	if _, present := query["limit"]; present {
		limit, err := strconv.Atoi(query.Get("limit"))
		if err != nil {
			return req, "limit must be an integer"
		}
		if limit < 1 || limit > maxCommentSearchLimit {
			return req, "limit must be between 1 and 50"
		}
		req.Limit = limit
	}

	if cursor := query.Get("cursor"); cursor != "" {
		if len(cursor) > maxCommentSearchCursorLength {
			return req, "cursor must be at most 4096 bytes"
		}
		req.Cursor = &cursor
	}

	return req, ""
}

// isSearchableText reports whether value can be passed to Postgres as text:
// valid UTF-8 with no NUL character.
func isSearchableText(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}
