package feed

import (
	"context"
	"encoding/json/v2"
	"errors"
	"mime"
	"net/http"

	oauthlib "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"

	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/api/xrpc"
	"Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"
)

type CreateBookmarkHandler struct {
	Service interface {
		Save(context.Context, syntax.DID, string, string) (saves.PageItem, error)
		Unsave(context.Context, syntax.DID, string, string, string) (saves.PageItem, error)
	}
}

type createBookmarkInput struct {
	Subject string `json:"subject"`
}

type deleteBookmarkInput struct {
	Subject     string `json:"subject"`
	SaveVersion string `json:"saveVersion"`
}

// Keep reqbody's size and trailing-data checks, but reject duplicate and
// case-folded keys as well as unknown fields at this private write boundary.
func (in *createBookmarkInput) UnmarshalJSON(data []byte) error {
	type input createBookmarkInput
	return json.Unmarshal(data, (*input)(in), json.RejectUnknownMembers(true))
}

func (in *deleteBookmarkInput) UnmarshalJSON(data []byte) error {
	type input deleteBookmarkInput
	return json.Unmarshal(data, (*input)(in), json.RejectUnknownMembers(true))
}

func decodeBookmarkRequest(w http.ResponseWriter, r *http.Request, limit reqbody.Limit, input any) *oauthlib.ClientSessionData {
	session := middleware.GetOAuthSession(r)
	if session == nil || session.SessionID == "" || session.AccountDID == "" || session.AccountDID.String() != middleware.GetUserDID(r) {
		writePrivateError(w, http.StatusUnauthorized, "AuthenticationRequired", "Authentication required")
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" || r.URL.RawQuery != "" {
		writePrivateError(w, http.StatusBadRequest, "InvalidRequest", "Expected a JSON body without query parameters")
		return nil
	}
	if err := reqbody.DecodeJSON(w, r, limit, input); err != nil {
		var tooLarge *reqbody.TooLargeError
		if errors.As(err, &tooLarge) {
			writePrivateError(w, http.StatusRequestEntityTooLarge, "PayloadTooLarge", "Request body too large")
			return nil
		}
		writePrivateError(w, http.StatusBadRequest, "InvalidRequest", "Invalid bookmark request")
		return nil
	}
	return session
}

func (h CreateBookmarkHandler) HandleCreateBookmark(w http.ResponseWriter, r *http.Request) {
	var input createBookmarkInput
	session := decodeBookmarkRequest(w, r, reqbody.LimitTiny, &input)
	if session == nil {
		return
	}
	if input.Subject == "" {
		writePrivateError(w, http.StatusBadRequest, "InvalidRequest", "Expected a JSON subject only")
		return
	}
	if h.Service == nil {
		writeBookmarkError(w, oauth.ErrSavesNotAuthorized)
		return
	}
	item, err := h.Service.Save(r.Context(), session.AccountDID, session.SessionID, input.Subject)
	writeBookmarkResult(w, item, err)
}

func (h CreateBookmarkHandler) HandleDeleteBookmark(w http.ResponseWriter, r *http.Request) {
	var input deleteBookmarkInput
	session := decodeBookmarkRequest(w, r, reqbody.LimitSmall, &input)
	if session == nil {
		return
	}
	if input.Subject == "" || input.SaveVersion == "" || len(input.SaveVersion) > 4096 {
		writePrivateError(w, http.StatusBadRequest, "InvalidRequest", "Expected a subject and saveVersion")
		return
	}
	if h.Service == nil {
		writeBookmarkError(w, oauth.ErrSavesNotAuthorized)
		return
	}
	item, err := h.Service.Unsave(r.Context(), session.AccountDID, session.SessionID, input.Subject, input.SaveVersion)
	writeBookmarkResult(w, item, err)
}

func writeBookmarkResult(w http.ResponseWriter, item saves.PageItem, err error) {
	if err != nil {
		writeBookmarkError(w, err)
		return
	}
	// A lost response is not a reason to resubmit or log private diagnostics.
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]string{"subject": item.Subject, "saveVersion": item.SaveVersion})
}

// Like a successful private response, a failed write must not log socket details.
func writePrivateError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, xrpc.Error{Error: code, Message: message})
}

func writeBookmarkError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, oauth.ErrSavesNotAuthorized), errors.Is(err, oauth.ErrSavesReconnect):
		writePrivateError(w, http.StatusForbidden, "ConsentRequired", "Enable private saves to manage bookmarks")
	case errors.Is(err, saves.ErrSpacesUnsupported):
		writePrivateError(w, http.StatusBadRequest, "UnsupportedProvider", "Provider does not support private saves")
	case errors.Is(err, saves.ErrInvalidSubject):
		writePrivateError(w, http.StatusBadRequest, "InvalidSubject", "Invalid bookmark subject")
	case errors.Is(err, saves.ErrStaleVersion):
		writePrivateError(w, http.StatusConflict, "StaleVersion", "Refresh saved state before taking another action")
	case errors.Is(err, saves.ErrOutcomeUnknown):
		writePrivateError(w, http.StatusServiceUnavailable, "OutcomeUnknown", "Refresh saved state before taking another action")
	default:
		writePrivateError(w, http.StatusServiceUnavailable, "TemporarilyUnavailable", "Saves temporarily unavailable")
	}
}
