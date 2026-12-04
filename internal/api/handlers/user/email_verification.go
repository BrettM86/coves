package user

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/emailbudget"
	"Coves/internal/core/emailverification"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
)

// EmailVerificationService sends and checks the signed-in account's email
// verification code.
type EmailVerificationService interface {
	RequestVerification(ctx context.Context, session *oauth.ClientSessionData) error
	ConfirmVerification(ctx context.Context, session *oauth.ClientSessionData, code string) error
}

// confirmEmailVerificationRequest is the input of
// social.coves.actor.confirmEmailVerification.
type confirmEmailVerificationRequest struct {
	Code string `json:"code"`
}

// EmailVerificationHandler serves social.coves.actor.requestEmailVerification
// and social.coves.actor.confirmEmailVerification.
type EmailVerificationHandler struct {
	service EmailVerificationService
}

// NewEmailVerificationHandler creates the email verification handler.
// Panics if service is nil.
func NewEmailVerificationHandler(service EmailVerificationService) *EmailVerificationHandler {
	if service == nil {
		panic("NewEmailVerificationHandler: service is required")
	}
	return &EmailVerificationHandler{service: service}
}

// HandleRequestEmailVerification handles POST /xrpc/social.coves.actor.requestEmailVerification.
func (h *EmailVerificationHandler) HandleRequestEmailVerification(w http.ResponseWriter, r *http.Request) {
	session, ok := requireOAuthSession(w, r)
	if !ok {
		return
	}
	if err := h.service.RequestVerification(r.Context(), session); err != nil {
		writeEmailVerificationError(w, "requestEmailVerification", err)
		return
	}
	xrpc.WriteJSON(w, http.StatusOK, struct{}{})
}

// HandleConfirmEmailVerification handles POST /xrpc/social.coves.actor.confirmEmailVerification.
func (h *EmailVerificationHandler) HandleConfirmEmailVerification(w http.ResponseWriter, r *http.Request) {
	session, ok := requireOAuthSession(w, r)
	if !ok {
		return
	}
	// reqbody directly rather than xrpc.DecodeJSON: the shared decoder logs the
	// decode error text, which can repeat user-supplied keys such as an address.
	var input confirmEmailVerificationRequest
	if err := reqbody.DecodeJSON(w, r, reqbody.LimitTiny, &input); err != nil {
		var tooLarge *reqbody.TooLargeError
		if errors.As(err, &tooLarge) {
			xrpc.WriteError(w, http.StatusRequestEntityTooLarge, "PayloadTooLarge", "Request body too large")
			return
		}
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidRequest", "Invalid request body")
		return
	}
	if input.Code == "" {
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidRequest", "code is required")
		return
	}
	if err := h.service.ConfirmVerification(r.Context(), session, input.Code); err != nil {
		writeEmailVerificationError(w, "confirmEmailVerification", err)
		return
	}
	xrpc.WriteJSON(w, http.StatusOK, struct{}{})
}

// writeEmailVerificationError maps a service error to its XRPC response.
// It is resolved here rather than through the shared mapper: every failure
// outside the listed refusals, a PDS read deadline included, is an upstream
// failure (502), never the shared mapper's 504 Timeout. Logging the error is
// safe: the PDS email reader and the mailer keep the address out of their
// errors, and the repository sees only the code's keyed hash.
func writeEmailVerificationError(w http.ResponseWriter, procedure string, err error) {
	switch {
	case errors.Is(err, emailverification.ErrNotCovesHosted):
		xrpc.WriteError(w, http.StatusForbidden, "AccountNotHosted", "Your account is not hosted on the Coves PDS")
	case errors.Is(err, emailbudget.ErrDailyBudgetExhausted):
		xrpc.WriteError(w, http.StatusTooManyRequests, "EmailBudgetExhausted",
			"Coves has sent its email allowance for today; please try again tomorrow")
	case errors.Is(err, emailbudget.ErrAccountLimitReached):
		xrpc.WriteError(w, http.StatusTooManyRequests, "RateLimitExceeded",
			"Too many verification emails; please try again later")
	case errors.Is(err, emailverification.ErrAlreadyVerified):
		xrpc.WriteError(w, http.StatusBadRequest, "EmailAlreadyVerified", "Your email is already verified")
	case errors.Is(err, emailverification.ErrInvalidCode):
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidEmailCode", "The verification code is not valid")
	case errors.Is(err, emailverification.ErrExpiredCode):
		xrpc.WriteError(w, http.StatusBadRequest, "ExpiredEmailCode",
			"The verification code has expired; request a new one")
	default:
		slog.Error("email verification failed",
			slog.String("procedure", procedure),
			slog.String("error", err.Error()),
		)
		xrpc.WriteError(w, http.StatusBadGateway, "UpstreamFailure", "The email verification could not be completed")
	}
}

// requireOAuthSession returns the request's OAuth session, answering 401 when
// RequireAuth left none (a non-OAuth credential).
func requireOAuthSession(w http.ResponseWriter, r *http.Request) (*oauth.ClientSessionData, bool) {
	session := middleware.GetOAuthSession(r)
	if session == nil {
		xrpc.WriteError(w, http.StatusUnauthorized, "AuthenticationRequired", "OAuth sign-in required")
		return nil, false
	}
	return session, true
}
