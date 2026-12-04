package user

import (
	"context"
	"net/http"

	"Coves/internal/api/middleware"
)

// FirstSignInDismisser records that the user completed or skipped the
// first-sign-in flow.
type FirstSignInDismisser interface {
	CompleteFirstSignIn(ctx context.Context, did string) error
}

// DismissFirstSignInHandler handles social.coves.actor.dismissFirstSignIn.
// It serves both completing and skipping the flow. Idempotent: an existing
// completion is kept.
type DismissFirstSignInHandler struct {
	dismisser FirstSignInDismisser
}

// NewDismissFirstSignInHandler creates the handler.
// Panics if dismisser is nil.
func NewDismissFirstSignInHandler(dismisser FirstSignInDismisser) *DismissFirstSignInHandler {
	if dismisser == nil {
		panic("NewDismissFirstSignInHandler: dismisser is required")
	}
	return &DismissFirstSignInHandler{dismisser: dismisser}
}

// ServeHTTP handles POST /xrpc/social.coves.actor.dismissFirstSignIn.
// It takes no input and answers 200 with an empty body.
func (h *DismissFirstSignInHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed")
		return
	}

	// SECURITY: the DID comes from the authenticated session, never the request.
	userDID := middleware.GetUserDID(r)
	if userDID == "" {
		writeJSONError(w, http.StatusUnauthorized, "AuthRequired", "Authentication required")
		return
	}

	// A client that goes away after asking must not lose the completion.
	ctx, cancel := detachedWriteContext(r.Context())
	defer cancel()
	if err := h.dismisser.CompleteFirstSignIn(ctx, userDID); err != nil {
		handleServiceError(w, err, userDID, "first-sign-in completion")
		return
	}

	w.WriteHeader(http.StatusOK)
}
