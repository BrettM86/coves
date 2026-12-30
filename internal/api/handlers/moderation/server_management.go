package moderation

import (
	"context"
	"net/http"

	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/moderation"
)

// ServerBanStore manages decisions for this instance only.
type ServerBanStore interface {
	ChangeServerBan(ctx context.Context, actor string, target moderation.ServerTarget, action, reason string) (string, error)
	ListServerBans(ctx context.Context) ([]moderation.ServerTarget, error)
}

// ServerBanHandler serves the three instance-admin server management endpoints.
type ServerBanHandler struct {
	Store ServerBanStore
}

func (h ServerBanHandler) HandleBanServer(w http.ResponseWriter, r *http.Request) {
	var input struct {
		moderation.ServerTarget
		Reason string `json:"reason"`
	}
	// Never silently broaden a request from a client still sending a protocol.
	if !requireMutationPOSTJSON(w, r) || !decodeMutationRequest(w, r, &input, reqbody.WithDisallowUnknownFields()) {
		return
	}
	if err := moderation.ValidateRemovalReason(input.Reason); err != nil {
		writeMutationError(w, "banServer", err)
		return
	}
	h.change(w, r, input.ServerTarget, moderation.ActionBanServer, input.Reason)
}

func (h ServerBanHandler) HandleUnbanServer(w http.ResponseWriter, r *http.Request) {
	var target moderation.ServerTarget
	if !requireMutationPOSTJSON(w, r) || !decodeMutationRequest(w, r, &target, reqbody.WithDisallowUnknownFields()) {
		return
	}
	h.change(w, r, target, moderation.ActionUnbanServer, "")
}

func (h ServerBanHandler) change(w http.ResponseWriter, r *http.Request, target moderation.ServerTarget, action, reason string) {
	host, err := moderation.NormalizeServerHostname(target.Hostname)
	if err != nil {
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidRequest", "Supply an exact hostname")
		return
	}
	target.Hostname = host
	outcome, err := h.Store.ChangeServerBan(r.Context(), middleware.GetUserDID(r), target, action, reason)
	if err != nil {
		xrpc.WriteError(w, http.StatusServiceUnavailable, "ModerationUnavailable", "Server moderation temporarily unavailable")
		return
	}
	xrpc.WriteJSON(w, http.StatusOK, map[string]string{"outcome": outcome})
}

func (h ServerBanHandler) HandleListServerBans(w http.ResponseWriter, r *http.Request) {
	bans, err := h.Store.ListServerBans(r.Context())
	if err != nil {
		xrpc.WriteError(w, http.StatusServiceUnavailable, "ModerationUnavailable", "Server moderation temporarily unavailable")
		return
	}
	xrpc.WriteJSON(w, http.StatusOK, struct {
		Bans []moderation.ServerTarget `json:"bans"`
	}{bans})
}
