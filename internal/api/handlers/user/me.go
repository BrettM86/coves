package user

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"Coves/internal/api/middleware"
	"Coves/internal/core/users"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
)

// MeHandler handles requests for the authenticated user's own profile.
type MeHandler struct {
	userService           users.UserService
	verifiedMethodsReader VerifiedMethodsReader
}

// MeHandlerOption configures a MeHandler.
type MeHandlerOption func(*MeHandler)

// VerifiedMethodsReader reports the signed-in account's verified methods; nil
// means they are not reported.
type VerifiedMethodsReader interface {
	VerifiedMethods(ctx context.Context, session *oauth.ClientSessionData) ([]string, error)
}

// WithVerifiedMethods adds verifiedMethods to the /api/me response.
func WithVerifiedMethods(reader VerifiedMethodsReader) MeHandlerOption {
	return func(h *MeHandler) {
		h.verifiedMethodsReader = reader
	}
}

// NewMeHandler creates a new MeHandler.
func NewMeHandler(userService users.UserService, opts ...MeHandlerOption) *MeHandler {
	h := &MeHandler{userService: userService}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// meResponse is the /api/me body: the profile, plus the verified methods when
// they are reported. A nil slice leaves verifiedMethods out; an empty one
// reports [].
type meResponse struct {
	*users.ProfileViewDetailed
	VerifiedMethods []string `json:"verifiedMethods,omitzero"`
}

// HandleMe handles GET /api/me
// Returns the authenticated user's full profile with stats.
func (h *MeHandler) HandleMe(w http.ResponseWriter, r *http.Request) {
	userDID := middleware.GetUserDID(r)
	if userDID == "" {
		writeJSONError(w, http.StatusUnauthorized, "AuthRequired", "Authentication required")
		return
	}

	// The account reads its own profile: full, with its ban notice while banned.
	profile, err := h.userService.GetProfileForViewer(r.Context(), userDID, userDID)
	if err != nil {
		handleServiceError(w, err, userDID, "get profile")
		return
	}

	response := meResponse{ProfileViewDetailed: profile, VerifiedMethods: h.verifiedMethods(r)}
	responseBytes, err := json.Marshal(response)
	if err != nil {
		slog.Error("failed to marshal profile response",
			slog.String("did", userDID),
			slog.String("error", err.Error()),
		)
		writeJSONError(w, http.StatusInternalServerError, "InternalServerError", "Failed to encode response")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, writeErr := w.Write(responseBytes); writeErr != nil {
		slog.Warn("failed to write me response",
			slog.String("did", userDID),
			slog.String("error", writeErr.Error()),
		)
	}
}

// verifiedMethods asks the reader for the account's verified methods. A
// failure leaves them unreported rather than failing the profile.
func (h *MeHandler) verifiedMethods(r *http.Request) []string {
	if h.verifiedMethodsReader == nil {
		return nil
	}
	session := middleware.GetOAuthSession(r)
	if session == nil {
		return nil
	}
	methods, err := h.verifiedMethodsReader.VerifiedMethods(r.Context(), session)
	if err != nil {
		slog.Warn("failed to read verified methods",
			slog.String("did", session.AccountDID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	return methods
}
