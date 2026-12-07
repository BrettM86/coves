package community

import (
	"net/http"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/communities"
)

// GetCreationAllowanceHandler answers social.coves.community.getCreationAllowance.
type GetCreationAllowanceHandler struct {
	service  communities.Service
	creation communities.CreationPolicy
	admins   communities.InstanceAdminChecker
}

// NewGetCreationAllowanceHandler creates a getCreationAllowance handler. It
// decides who may create a community the same way as NewCreateHandler: anyone
// under CreationAnyone, otherwise only callers admins recognizes as instance
// admins.
func NewGetCreationAllowanceHandler(service communities.Service, creation communities.CreationPolicy, admins communities.InstanceAdminChecker) *GetCreationAllowanceHandler {
	if admins == nil {
		panic("community.NewGetCreationAllowanceHandler: instance admin checker is required")
	}
	return &GetCreationAllowanceHandler{service: service, creation: creation, admins: admins}
}

// creationAllowanceResponse is the getCreationAllowance output. The limit
// fields are present only when the per-account limit applies to the viewer.
type creationAllowanceResponse struct {
	CanCreate       bool    `json:"canCreate"`
	Limit           *int    `json:"limit,omitempty"`
	Remaining       *int    `json:"remaining,omitempty"`
	NextAvailableAt *string `json:"nextAvailableAt,omitempty"`
}

// HandleGetCreationAllowance answers GET /xrpc/social.coves.community.getCreationAllowance.
func (h *GetCreationAllowanceHandler) HandleGetCreationAllowance(w http.ResponseWriter, r *http.Request) {
	viewerDID := middleware.GetUserDID(r)
	if viewerDID == "" {
		writeError(w, http.StatusUnauthorized, "AuthenticationRequired", "Authentication required")
		return
	}

	if h.creation != communities.CreationAnyone && !h.admins.IsInstanceAdmin(viewerDID) {
		xrpc.WriteJSON(w, http.StatusOK, creationAllowanceResponse{CanCreate: false})
		return
	}

	allowance, err := h.service.CreationAllowance(r.Context(), viewerDID)
	if err != nil {
		handleServiceError(w, err)
		return
	}

	response := creationAllowanceResponse{CanCreate: true}
	if allowance.Limited {
		response.Limit = &allowance.Limit
		response.Remaining = &allowance.Remaining
		if allowance.NextAvailableAt != nil {
			next := allowance.NextAvailableAt.UTC().Format(time.RFC3339Nano)
			response.NextAvailableAt = &next
		}
	}
	xrpc.WriteJSON(w, http.StatusOK, response)
}
