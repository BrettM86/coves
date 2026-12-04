package user

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/core/emailbudget"
	"Coves/internal/core/signupemail"
	"Coves/internal/core/users"
)

// RequestSignupEmailCodeHandler serves social.coves.actor.requestSignupEmailCode.
type RequestSignupEmailCodeHandler struct {
	service signupemail.Service
}

// NewRequestSignupEmailCodeHandler builds the handler.
func NewRequestSignupEmailCodeHandler(svc signupemail.Service) *RequestSignupEmailCodeHandler {
	return &RequestSignupEmailCodeHandler{service: svc}
}

// requestSignupEmailCodeInput is the request body.
type requestSignupEmailCodeInput struct {
	Email          string `json:"email"`
	TurnstileToken string `json:"turnstileToken"`
}

// HandleRequestSignupEmailCode serves POST
// social.coves.actor.requestSignupEmailCode: behind the captcha it emails a
// 6-digit code to the address and answers with a sign-up ticket saying
// whether a code was sent or verification is skipped.
func (h *RequestSignupEmailCodeHandler) HandleRequestSignupEmailCode(w http.ResponseWriter, r *http.Request) {
	var input requestSignupEmailCodeInput
	if err := reqbody.DecodeJSON(w, r, reqbody.LimitTiny, &input, reqbody.WithDisallowUnknownFields()); err != nil {
		var tooLarge *reqbody.TooLargeError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "PayloadTooLarge", "Request body too large")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "InvalidRequest", "Invalid request body")
		return
	}

	resp, err := h.service.RequestCode(r.Context(), signupemail.RequestCodeRequest{
		Email:          input.Email,
		TurnstileToken: input.TurnstileToken,
		// The captcha is checked against the address the request came from,
		// never a value the caller supplies.
		RemoteIP: middleware.GetClientIP(r),
	})
	if err != nil {
		writeRequestSignupEmailCodeError(w, err)
		return
	}

	responseBytes, err := json.Marshal(signupemail.RequestCodeResponse{
		SignupTicket: resp.SignupTicket,
		Verification: resp.Verification,
	})
	if err != nil {
		slog.Error("request signup email code: encoding the response failed", slog.String("error", err.Error()))
		writeJSONError(w, http.StatusInternalServerError, "InternalServerError", "Failed to encode response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(responseBytes); err != nil {
		slog.Warn("request signup email code: writing the response failed", slog.String("error", err.Error()))
	}
}

// writeRequestSignupEmailCodeError maps a RequestCode error to the status and
// XRPC error name the sign-up form branches on. Service errors carry no
// address, code, ticket or token, so the unexpected ones are safe to log.
func writeRequestSignupEmailCodeError(w http.ResponseWriter, err error) {
	var (
		invalidCaptcha     *users.InvalidCaptchaError
		captchaUnavailable *users.CaptchaUnavailableError
	)
	switch {
	case errors.As(err, &invalidCaptcha):
		writeJSONError(w, http.StatusForbidden, "InvalidCaptcha", "Captcha verification failed")
	case errors.As(err, &captchaUnavailable):
		slog.Warn("request signup email code: captcha verifier unavailable", slog.String("reason", captchaUnavailable.Reason))
		writeJSONError(w, http.StatusServiceUnavailable, "CaptchaUnavailable", "Captcha service unavailable, please try again")
	case errors.Is(err, users.ErrSignupDisabled), errors.Is(err, signupemail.ErrSignupDisabled):
		slog.Error("request signup email code: signup is not configured")
		writeJSONError(w, http.StatusServiceUnavailable, "SignupDisabled", "Signup is temporarily unavailable")
	case errors.Is(err, signupemail.ErrInvalidEmail):
		writeJSONError(w, http.StatusBadRequest, "InvalidEmail", "The email address is invalid")
	case errors.Is(err, emailbudget.ErrAccountLimitReached):
		writeJSONError(w, http.StatusTooManyRequests, "RateLimitExceeded", "Too many codes requested for this address, please try again later")
	default:
		slog.Error("request signup email code: unexpected error", slog.String("error", err.Error()))
		writeJSONError(w, http.StatusInternalServerError, "InternalServerError", "An internal error occurred")
	}
}
