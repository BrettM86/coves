package adminreport

import (
	"net/http"
	"strconv"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/adminreports"
)

// DenyAppealHandler serves social.coves.moderation.denyAppeal.
type DenyAppealHandler struct {
	service adminreports.AppealQueueService
}

// NewDenyAppealHandler builds the denyAppeal handler.
func NewDenyAppealHandler(service adminreports.AppealQueueService) *DenyAppealHandler {
	return &DenyAppealHandler{service: service}
}

type denyAppealInput struct {
	AppealID       string `json:"appealId"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type denyAppealOutput struct {
	AppealID   string `json:"appealId"`
	Status     string `json:"status"`
	Outcome    string `json:"outcome"`
	ResolvedAt string `json:"resolvedAt"`
}

// HandleDenyAppeal answers the denyAppeal procedure as the authenticated
// admin.
func (h *DenyAppealHandler) HandleDenyAppeal(w http.ResponseWriter, r *http.Request) {
	callerDID := middleware.GetUserDID(r)
	if callerDID == "" {
		xrpc.WriteError(w, http.StatusUnauthorized, "AuthRequired", "Authentication required")
		return
	}
	var input denyAppealInput
	if !xrpc.DecodeJSON(w, r, reqbody.LimitSmall, &input) {
		return
	}
	appealID, err := strconv.ParseInt(input.AppealID, 10, 64)
	if err != nil {
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidRequest", "appealId must be a positive integer")
		return
	}
	denied, err := h.service.DenyAppeal(r.Context(), adminreports.DenyAppealRequest{
		AppealID:       appealID,
		AdminDID:       callerDID,
		IdempotencyKey: input.IdempotencyKey,
	})
	if err != nil {
		handleServiceError(w, err)
		return
	}
	output := denyAppealOutput{AppealID: strconv.FormatInt(denied.ID, 10), Status: string(denied.Status)}
	if denied.AppealOutcome != nil {
		output.Outcome = *denied.AppealOutcome
	}
	if denied.ResolvedAt != nil {
		output.ResolvedAt = denied.ResolvedAt.UTC().Format(time.RFC3339Nano)
	}
	xrpc.WriteJSON(w, http.StatusOK, output)
}
