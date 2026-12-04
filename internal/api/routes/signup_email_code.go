package routes

import (
	"time"

	"Coves/internal/api/handlers/user"
	"Coves/internal/api/middleware"
	"Coves/internal/core/signupemail"

	"github.com/go-chi/chi/v5"
)

// RegisterSignupEmailCodeRoute registers
// social.coves.actor.requestSignupEmailCode, the sign-up form's email
// verification step. It needs no auth; a per-client-address limit of 5 a
// minute sits in front of the captcha and the per-address email caps.
func RegisterSignupEmailCodeRoute(r chi.Router, svc signupemail.Service) {
	limiter := middleware.NewNamedRateLimiter("requestSignupEmailCode", 5, time.Minute)
	handler := user.NewRequestSignupEmailCodeHandler(svc)
	r.With(limiter.Middleware).Post(
		"/xrpc/social.coves.actor.requestSignupEmailCode",
		handler.HandleRequestSignupEmailCode,
	)
}
