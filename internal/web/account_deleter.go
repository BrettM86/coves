package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"Coves/internal/core/accountdeletion"
	"Coves/internal/core/emailbudget"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
)

// AccountDeleter deletes a Coves-hosted account on its PDS and erases the
// AppView's copy.
type AccountDeleter interface {
	CovesHosted(session *indigooauth.ClientSessionData) bool
	RequestCode(ctx context.Context, session *indigooauth.ClientSessionData, password string) error
	DeleteAccount(ctx context.Context, session *indigooauth.ClientSessionData, password, code string) error
}

// Hosted deletion steps, as the page's data-delete-step values.
const (
	deleteStepPassword = "password"
	deleteStepCode     = "code"
)

// Hosted deletion form steps, as the POST step field values.
const (
	submitStepRequestCode = "request_code"
	submitStepDelete      = "delete"
)

// SetAccountDeleter sets the deleter used for Coves-hosted accounts.
func (h *Handlers) SetAccountDeleter(d AccountDeleter) {
	h.accountDeleter = d
}

// covesHosted reports whether the hosted two-step flow applies to session.
func (h *Handlers) covesHosted(session *indigooauth.ClientSessionData) bool {
	return h.accountDeleter != nil && h.accountDeleter.CovesHosted(session)
}

// hostedDeleteSubmit runs one step of the Coves-hosted deletion. Errors
// re-render the step with an error code and keep the session cookie.
func (h *Handlers) hostedDeleteSubmit(w http.ResponseWriter, r *http.Request, session *indigooauth.ClientSessionData) {
	ctx := r.Context()
	did := session.AccountDID.String()
	password := r.PostFormValue("password")

	switch r.PostFormValue("step") {
	case submitStepRequestCode:
		if err := h.accountDeleter.RequestCode(ctx, session, password); err != nil {
			h.renderHostedDeleteError(w, r, did, deleteStepPassword, err)
			return
		}
		h.renderDeleteAccountPage(w, r, http.StatusOK, did, deleteStepCode, "")
	case submitStepDelete:
		if err := h.accountDeleter.DeleteAccount(ctx, session, password, r.PostFormValue("code")); err != nil {
			h.renderHostedDeleteError(w, r, did, deleteStepCode, err)
			return
		}
		slog.Info("Coves-hosted account deleted via web", "did", did)
		h.clearSessionCookie(w)
		http.Redirect(w, r, "/delete-account/success?account=pds", http.StatusFound)
	default:
		// Includes the confirm-only form, which would erase the AppView copy
		// and leave the PDS account behind.
		slog.Warn("delete account submit: unknown step for a Coves-hosted account", "did", did)
		http.Error(w, "Bad request", http.StatusBadRequest)
	}
}

func (h *Handlers) renderHostedDeleteError(w http.ResponseWriter, r *http.Request, did, step string, err error) {
	code, status := hostedDeleteErrorCode(err)
	// A step 2 failure that is not a refusal may follow a committed PDS
	// deletion, so it must not say nothing was deleted.
	if code == deleteErrorUnavailable && step == deleteStepCode {
		code = deleteErrorDeleteUnconfirmed
	}
	switch code {
	case deleteErrorUnavailable, deleteErrorDeleteUnconfirmed, deleteErrorErasureIncomplete:
		slog.Error("delete account submit: Coves-hosted deletion failed", "did", did, "step", step, "error", err)
	default:
		slog.Warn("delete account submit: Coves-hosted deletion refused", "did", did, "step", step, "reason", code)
	}
	h.renderDeleteAccountPage(w, r, status, did, step, code)
}

// Hosted deletion error codes, as the page's data-delete-error values.
const (
	deleteErrorWrongPassword        = "wrong_password"
	deleteErrorAppPassword          = "app_password"
	deleteErrorInvalidCode          = "invalid_code"
	deleteErrorAccountTakedown      = "account_takedown"
	deleteErrorAttemptLimit         = "attempt_limit"
	deleteErrorEmailRateLimited     = "email_rate_limited"
	deleteErrorEmailBudgetExhausted = "email_budget_exhausted"
	deleteErrorUnavailable          = "unavailable"
	deleteErrorDeleteUnconfirmed    = "delete_unconfirmed"
	deleteErrorErasureIncomplete    = "erasure_incomplete"
)

// hostedDeleteErrorCode maps a deleter error to the page error code and the
// response status.
func hostedDeleteErrorCode(err error) (string, int) {
	switch {
	case errors.Is(err, accountdeletion.ErrWrongPassword):
		return deleteErrorWrongPassword, http.StatusBadRequest
	case errors.Is(err, accountdeletion.ErrAppPassword):
		return deleteErrorAppPassword, http.StatusBadRequest
	case errors.Is(err, accountdeletion.ErrInvalidCode):
		return deleteErrorInvalidCode, http.StatusBadRequest
	case errors.Is(err, accountdeletion.ErrAccountTakenDown):
		return deleteErrorAccountTakedown, http.StatusForbidden
	case errors.Is(err, accountdeletion.ErrAttemptLimit):
		return deleteErrorAttemptLimit, http.StatusTooManyRequests
	case errors.Is(err, accountdeletion.ErrEmailRateLimited), errors.Is(err, emailbudget.ErrAccountLimitReached):
		return deleteErrorEmailRateLimited, http.StatusTooManyRequests
	case errors.Is(err, emailbudget.ErrDailyBudgetExhausted):
		return deleteErrorEmailBudgetExhausted, http.StatusTooManyRequests
	case errors.Is(err, accountdeletion.ErrErasureIncomplete):
		return deleteErrorErasureIncomplete, http.StatusInternalServerError
	default:
		return deleteErrorUnavailable, http.StatusBadGateway
	}
}
