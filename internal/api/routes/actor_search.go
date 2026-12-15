package routes

import (
	"time"

	"Coves/internal/api/handlers/actor"
	"Coves/internal/api/middleware"
	"Coves/internal/core/users"

	"github.com/go-chi/chi/v5"
)

// People search carries its own per-client caps: searchActors at the rate of
// the other searches, typeahead at twice that because clients call it as the
// user types.
const (
	actorSearchRateLimit          = 30
	actorSearchTypeaheadRateLimit = 60
	actorSearchRateWindow         = time.Minute
)

// RegisterActorSearchRoutes registers social.coves.actor.searchActors and
// social.coves.actor.searchActorsTypeahead.
func RegisterActorSearchRoutes(r chi.Router, service users.ActorSearchService, authMiddleware *middleware.OAuthAuthMiddleware) {
	handler := actor.NewSearchActorsHandler(service)
	searchLimiter := middleware.NewNamedRateLimiter("actorSearch", actorSearchRateLimit, actorSearchRateWindow)
	typeaheadLimiter := middleware.NewNamedRateLimiter("actorSearchTypeahead", actorSearchTypeaheadRateLimit, actorSearchRateWindow)

	// GET /xrpc/social.coves.actor.searchActors
	r.With(searchLimiter.Middleware, authMiddleware.OptionalAuth).
		Get("/xrpc/social.coves.actor.searchActors", handler.HandleSearchActors)

	// GET /xrpc/social.coves.actor.searchActorsTypeahead
	r.With(typeaheadLimiter.Middleware, authMiddleware.OptionalAuth).
		Get("/xrpc/social.coves.actor.searchActorsTypeahead", handler.HandleSearchActorsTypeahead)
}
