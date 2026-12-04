package routes

import (
	"Coves/internal/api/handlers/user"
	"Coves/internal/api/middleware"

	"github.com/go-chi/chi/v5"
)

// RegisterEmailVerificationRoutes registers social.coves.actor.requestEmailVerification
// and social.coves.actor.confirmEmailVerification. Neither has a route
// limiter: the email budget spent on each request is the limiter, and
// confirmation sends no email.
func RegisterEmailVerificationRoutes(r chi.Router, service user.EmailVerificationService, authMiddleware *middleware.OAuthAuthMiddleware) {
	h := user.NewEmailVerificationHandler(service)
	r.With(authMiddleware.RequireAuth).Post("/xrpc/social.coves.actor.requestEmailVerification", h.HandleRequestEmailVerification)
	r.With(authMiddleware.RequireAuth).Post("/xrpc/social.coves.actor.confirmEmailVerification", h.HandleConfirmEmailVerification)
}
