package routes

import (
	"time"

	commentsAPI "Coves/internal/api/handlers/comments"
	"Coves/internal/api/middleware"
	"Coves/internal/core/blueskypost"
	commentsCore "Coves/internal/core/comments"
	"Coves/internal/core/moderation"
	"Coves/internal/core/votes"

	"github.com/go-chi/chi/v5"
)

// Comment search is full-text search like searchPosts, so it carries its own
// per-client cap at the same rate.
const (
	commentSearchRateLimit  = 30
	commentSearchRateWindow = time.Minute
)

// RegisterCommentSearchRoute registers social.coves.feed.searchComments.
func RegisterCommentSearchRoute(
	r chi.Router,
	commentService commentsCore.Service,
	voteService votes.Service,
	blueskyService blueskypost.Service,
	authMiddleware *middleware.OAuthAuthMiddleware,
	// authority decides whether the viewer is an instance admin; instanceDID
	// identifies this instance's own removals and labels.
	authority moderation.Authority,
	instanceDID string,
	opts ...ViewerModerationRouteOption,
) {
	cfg := newViewerModerationRouteConfig(opts)
	handler := commentsAPI.NewSearchCommentsHandler(commentService, voteService, blueskyService).
		WithViewerModeration(authority, instanceDID)
	handler.SavedLookup = cfg.savedLookup
	if cfg.communityViewer != nil {
		handler.WithCommunityViewerModeration(cfg.communityViewer)
	}
	limiter := middleware.NewNamedRateLimiter("commentSearch", commentSearchRateLimit, commentSearchRateWindow)

	// GET /xrpc/social.coves.feed.searchComments
	r.With(limiter.Middleware, authMiddleware.OptionalAuth).
		Get("/xrpc/social.coves.feed.searchComments", handler.HandleSearchComments)
}
