package user

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"Coves/internal/api/reqbody"
	"Coves/internal/core/signupemail"
	"Coves/internal/core/users"
)

// CreateAccountHandler serves social.coves.actor.createAccount.
type CreateAccountHandler struct {
	userService users.UserService
}

// NewCreateAccountHandler constructs a CreateAccountHandler.
func NewCreateAccountHandler(userService users.UserService) *CreateAccountHandler {
	return &CreateAccountHandler{userService: userService}
}

// HandleCreateAccount serves POST social.coves.actor.createAccount: it creates
// an account on this instance's PDS behind the sign-up ticket and terms checks and
// answers with the new account's DID and handle only. The invite code and the
// PDS session tokens never leave the AppView.
func (h *CreateAccountHandler) HandleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var req users.CreateHostedAccountRequest
	if err := reqbody.DecodeJSON(w, r, reqbody.LimitTiny, &req, reqbody.WithDisallowUnknownFields()); err != nil {
		var tooLarge *reqbody.TooLargeError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "PayloadTooLarge", "Request body too large")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "InvalidRequest", "Invalid request body")
		return
	}
	resp, err := h.userService.CreateHostedAccount(r.Context(), req)
	if err != nil {
		writeCreateAccountError(w, err)
		return
	}

	responseBytes, err := json.Marshal(users.CreateHostedAccountResponse{DID: resp.DID, Handle: resp.Handle})
	if err != nil {
		slog.Error("create account: encoding the response failed",
			slog.String("did", resp.DID), slog.String("error", err.Error()))
		writeJSONError(w, http.StatusInternalServerError, "InternalServerError", "Failed to encode response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(responseBytes); err != nil {
		slog.Warn("create account: writing the response failed",
			slog.String("did", resp.DID), slog.String("error", err.Error()))
	}
}

// writeCreateAccountError maps a CreateHostedAccount error to the status and
// XRPC error name the signup form branches on. Service errors carry no email,
// password, invite code or token, so they are safe to log.
func writeCreateAccountError(w http.ResponseWriter, err error) {
	var (
		invalidHandle      *users.InvalidHandleError
		handleNotAvailable *users.HandleNotAvailableError
		invalidEmail       *users.InvalidEmailError
		weakPassword       *users.WeakPasswordError
		setupIncomplete    *users.AccountSetupIncompleteError
		invalidInvite      *users.InvalidInviteCodeError
		inviteMint         *users.InviteMintError
	)

	switch {
	case errors.Is(err, signupemail.ErrInvalidCode):
		writeJSONError(w, http.StatusBadRequest, "InvalidEmailCode", "The email code is not correct")
	case errors.Is(err, signupemail.ErrExpiredTicket):
		writeJSONError(w, http.StatusBadRequest, "ExpiredSignupTicket", "The sign-up code has expired; request a new one")
	case errors.Is(err, signupemail.ErrInvalidTicket):
		writeJSONError(w, http.StatusBadRequest, "InvalidSignupTicket", "The sign-up ticket is not valid; request a new code")
	case errors.Is(err, signupemail.ErrCodeRequired):
		writeJSONError(w, http.StatusBadRequest, "InvalidRequest", "An email code is required")
	case errors.Is(err, signupemail.ErrCodeNotExpected):
		writeJSONError(w, http.StatusBadRequest, "InvalidRequest", "No email code was sent for this sign-up")
	case errors.Is(err, users.ErrEmailAlreadyRegistered):
		writeJSONError(w, http.StatusBadRequest, "EmailAlreadyRegistered", "An account with this email address already exists")
	case errors.Is(err, users.ErrSignupDisabled):
		slog.Error("create account: signup is not configured")
		writeJSONError(w, http.StatusServiceUnavailable, "SignupDisabled", "Signup is temporarily unavailable")
	case errors.Is(err, users.ErrPDSAdminUnavailable):
		slog.Warn("create account: PDS admin API unavailable", slog.String("error", err.Error()))
		writeJSONError(w, http.StatusServiceUnavailable, "PDSUnavailable", "Account service unavailable, please try again")
	case errors.As(err, &invalidHandle):
		writeJSONError(w, http.StatusBadRequest, "InvalidHandle", invalidHandle.Error())
	case errors.As(err, &handleNotAvailable):
		writeJSONError(w, http.StatusBadRequest, "HandleNotAvailable", "That handle is already taken")
	case errors.As(err, &invalidEmail):
		writeJSONError(w, http.StatusBadRequest, "InvalidEmail", "The email address is invalid")
	case errors.As(err, &weakPassword):
		writeJSONError(w, http.StatusBadRequest, "WeakPassword", weakPassword.Error())
	case errors.Is(err, users.ErrInvalidTermsVersion):
		writeJSONError(w, http.StatusBadRequest, "InvalidTermsVersion", "The current terms of service must be accepted")
	case errors.Is(err, users.ErrAccountDetailsNotAccepted):
		writeJSONError(w, http.StatusBadRequest, "AccountNotCreated", users.ErrAccountDetailsNotAccepted.Error())
	case errors.As(err, &setupIncomplete):
		writeJSONError(w, http.StatusInternalServerError, "AccountSetupIncomplete",
			"Your account was created but could not be fully set up; try signing in")
	case errors.As(err, &invalidInvite):
		// The invite was minted by this AppView a moment ago, so a refusal is
		// ours to fix, not the caller's.
		slog.Error("create account: PDS refused the invite this AppView minted")
		writeJSONError(w, http.StatusInternalServerError, "InternalServerError", "An internal error occurred")
	case errors.As(err, &inviteMint):
		slog.Error("create account: PDS admin invite mint failed",
			slog.Int("pds_status", inviteMint.StatusCode()),
			slog.String("pds_body", inviteMint.Body()),
		)
		writeJSONError(w, http.StatusInternalServerError, "InternalServerError", "An internal error occurred")
	default:
		slog.Error("create account: unexpected error", slog.String("error", err.Error()))
		writeJSONError(w, http.StatusInternalServerError, "InternalServerError", "An internal error occurred")
	}
}
