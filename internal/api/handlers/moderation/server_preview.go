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

func parseServerBanTarget(query url.Values) (kind, hostname, actor string, err error) {
	kind = query.Get("kind")
	if len(query["kind"]) != 1 || (kind != moderation.ServerKindPDS && kind != moderation.ServerKindActivityPub) ||
		len(query["hostname"])+len(query["actor"]) != 1 {
		return "", "", "", moderation.ErrInvalidRequest
	}
	if query.Has("actor") {
		actor = query.Get("actor")
		if _, err := syntax.ParseDID(actor); err != nil {
			return "", "", "", moderation.ErrInvalidRequest
		}
		return kind, "", actor, nil
	}
	hostname, err = moderation.NormalizeServerHostname(kind, query.Get("hostname"))
	if err != nil {
		return "", "", "", moderation.ErrInvalidRequest
	}
	return kind, hostname, "", nil
}

// PreviewServerBan reads the current impact for a validated server target.
type PreviewServerBan func(ctx context.Context, kind, hostname, actor string) (moderation.ServerBanPreview, error)

// HandlePreviewServerBan serves the instance admin's read-only preview.
func (preview PreviewServerBan) HandlePreviewServerBan(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidRequest", "Invalid server query")
		return
	}
	kind, hostname, actor, err := parseServerBanTarget(query)
	if err != nil {
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidRequest", "Supply a server kind and either a hostname or an actor DID")
		return
	}
	result, err := preview(r.Context(), kind, hostname, actor)
	switch {
	case errors.Is(err, moderation.ErrInvalidSubject):
		xrpc.WriteError(w, http.StatusBadRequest, "InvalidSubject", "No verified server of this kind for the account")
	case err != nil:
		xrpc.WriteError(w, http.StatusServiceUnavailable, "ModerationUnavailable", "Server preview temporarily unavailable")
	default:
		xrpc.WriteJSON(w, http.StatusOK, result)
	}
}
