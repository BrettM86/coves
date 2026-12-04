package routes

import (
	"time"

	"Coves/internal/api/handlers/user"
	"Coves/internal/api/middleware"
	"Coves/internal/core/handleavailability"

	"github.com/go-chi/chi/v5"
)

// RegisterHandleAvailabilityRoute registers
// social.coves.actor.checkHandleAvailability, the sign-up form's advisory
// handle check. NOT a published atProto lexicon. Unauthenticated, so each
// client IP is limited to 60 queries per minute on top of the global limit;
// every query that passes validation reaches the PDS.
func RegisterHandleAvailabilityRoute(r chi.Router, checker *handleavailability.Checker) {
	limiter := middleware.NewNamedRateLimiter("checkHandleAvailability", 60, time.Minute)
	handler := user.NewCheckHandleAvailabilityHandler(checker)
	r.With(limiter.Middleware).Get(
		"/xrpc/social.coves.actor.checkHandleAvailability",
		handler.HandleCheckHandleAvailability,
	)
}
