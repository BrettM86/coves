package moderation

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"Coves/internal/api/xrpc"
	"Coves/internal/core/moderation"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

func parseServerBanTarget(query url.Values) (hostname, actor string, err error) {
	if query.Has("kind") || len(query["hostname"])+len(query["actor"]) != 1 {
		return "", "", moderation.ErrInvalidRequest
	}
	if query.Has("actor") {
		actor = query.Get("actor")
		if _, err := syntax.ParseDID(actor); err != nil {
			return "", "", moderation.ErrInvalidRequest
		}
		return "", actor, nil
	}
	hostname, err = moderation.NormalizeServerHostname(query.Get("hostname"))
	return hostname, "", err
}

// PreviewServerBan reads the current impact for a validated server target.
type PreviewServerBan func(ctx context.Context, hostname, actor string) (moderation.ServerBanPreview, error)

// HandlePreviewServerBan serves the instance admin's read-only preview.
func (preview PreviewServerBan) HandlePreviewServerBan(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidRequest", "Invalid server query")
		return
	}
	hostname, actor, err := parseServerBanTarget(query)
	if err != nil {
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidRequest", "Supply either a hostname or an actor DID")
		return
	}
	result, err := preview(r.Context(), hostname, actor)
	switch {
	case errors.Is(err, moderation.ErrInvalidSubject):
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidSubject", "No verified server for the account")
	case err != nil:
		xrpc.WriteError(w, http.StatusServiceUnavailable, "ModerationUnavailable", "Server preview temporarily unavailable")
	default:
		xrpc.WriteJSON(w, http.StatusOK, result)
	}
}
