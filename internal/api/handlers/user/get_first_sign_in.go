package user

import (
	"context"
	"net/http"

	"Coves/internal/api/middleware"
	"Coves/internal/api/xrpc"
)

// FirstSignInReader reports whether the first-sign-in flow is shown.
type FirstSignInReader interface {
	ShouldShowFirstSignIn(ctx context.Context, did string) (bool, error)
}

// GetFirstSignInResponse is the response of getFirstSignIn.
type GetFirstSignInResponse struct {
	Show bool `json:"show"`
}

// GetFirstSignInHandler handles social.coves.actor.getFirstSignIn.
type GetFirstSignInHandler struct {
	reader FirstSignInReader
}

// NewGetFirstSignInHandler creates the handler.
// Panics if reader is nil.
func NewGetFirstSignInHandler(reader FirstSignInReader) *GetFirstSignInHandler {
	if reader == nil {
		panic("NewGetFirstSignInHandler: reader is required")
	}
	return &GetFirstSignInHandler{reader: reader}
}

// ServeHTTP handles GET /xrpc/social.coves.actor.getFirstSignIn.
func (h *GetFirstSignInHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed")
		return
	}

	// SECURITY: the DID comes from the authenticated session, never the request.
	userDID := middleware.GetUserDID(r)
	if userDID == "" {
		xrpc.WriteError(w, http.StatusUnauthorized, "AuthRequired", "Authentication required")
		return
	}

	show, err := h.reader.ShouldShowFirstSignIn(r.Context(), userDID)
	if err != nil {
		handleServiceError(w, err, userDID, "first-sign-in state")
		return
	}
	xrpc.WriteJSON(w, http.StatusOK, GetFirstSignInResponse{Show: show})
}
