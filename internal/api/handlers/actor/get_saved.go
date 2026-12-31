package actor

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"Coves/internal/api/middleware"
	"Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"
)

type GetSavedHandler struct {
	Pages    saves.PageService
	Hydrator SavedHydrator
}

func (h GetSavedHandler) HandleGetSaved(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetOAuthSession(r)
	if session == nil || session.SessionID == "" || session.AccountDID == "" || session.AccountDID.String() != middleware.GetUserDID(r) {
		writeError(w, http.StatusUnauthorized, "AuthenticationRequired", "Authentication required")
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	filter, limit := "all", 50
	if query.Has("filter") {
		filter = query.Get("filter")
	}
	if err == nil && query.Has("limit") {
		limit, err = strconv.Atoi(query.Get("limit"))
	}
	if err != nil || query.Has("actor") || len(query["filter"]) > 1 || len(query["limit"]) > 1 || len(query["cursor"]) > 1 ||
		(filter != "all" && filter != "posts" && filter != "comments") || limit < 1 || limit > 100 {
		writeError(w, http.StatusBadRequest, "InvalidRequest", "Invalid saved page parameters")
		return
	}
	if h.Pages.Access == nil {
		writeSavedError(w, oauth.ErrSavesNotAuthorized)
		return
	}
	ctx := r.Context()
	page, grant, err := h.Pages.ReadWithGrant(ctx, session.AccountDID, session.SessionID, filter, limit, query.Get("cursor"))
	if err != nil {
		writeSavedError(w, err)
		return
	}
	view, lookupErr := h.Hydrator.Hydrate(r, grant, page)
	if err := h.Pages.RecheckGrant(ctx, grant, session.SessionID, lookupErr); err != nil {
		writeSavedError(w, err)
		return
	}
	// Buffer before committing headers. Encoding failures can contain private
	// values, so don't send them to the general XRPC response logger.
	body, err := json.Marshal(view)
	if err != nil {
		writeSavedError(w, saves.ErrScopeRetry)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func writeSavedError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, oauth.ErrSavesNotAuthorized), errors.Is(err, oauth.ErrSavesReconnect):
		writeError(w, http.StatusForbidden, "ConsentRequired", "Enable saves to read your library")
	case errors.Is(err, saves.ErrSpacesUnsupported):
		writeError(w, http.StatusBadRequest, "UnsupportedProvider", "Provider does not support private saves")
	case errors.Is(err, saves.ErrInvalidCursor):
		writeError(w, http.StatusBadRequest, "InvalidCursor", "Refresh your saved library")
	default:
		writeError(w, http.StatusServiceUnavailable, "TemporarilyUnavailable", "Saved library temporarily unavailable")
	}
}
