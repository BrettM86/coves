package actor

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"Coves/internal/api/middleware"
	"Coves/internal/api/xrpc"
	coreerrors "Coves/internal/core/errors"
	"Coves/internal/core/users"
)

// People-search parameter bounds, as social.coves.actor.searchActors and
// searchActorsTypeahead declare them. Lexicon maxLength counts UTF-8 bytes,
// so lengths are len().
//
// The cursor bound covers the longest cursor the repository can mint. Its
// payload is "actorsearch" (11) + 32-hex scope hash + tier (1) + native flag
// (at most 5) + float32 similarity (at most 14) + a 253-byte handle (the
// atproto maximum) + a 2048-byte DID (DID Core's ceiling), joined by six
// 2-byte delimiters, then "::" and a 64-hex HMAC: at most 2442 bytes, whose
// base64 is at most 3256. 4096 leaves room above that.
const (
	maxActorSearchQueryLength         = 500
	maxActorSearchCursorLength        = 4096
	defaultSearchActorsLimit          = 25
	maxSearchActorsLimit              = 50
	defaultSearchActorsTypeaheadLimit = 10
	maxSearchActorsTypeaheadLimit     = 100
)

// actorSearchErrorMapper maps people-search service errors to XRPC responses.
// The cursor sentinel comes before the validation matcher.
var actorSearchErrorMapper = xrpc.NewMapper("actorSearch",
	xrpc.Sentinel(users.ErrInvalidCursor, http.StatusBadRequest,
		"InvalidCursor", "Invalid pagination cursor"),
	xrpc.MatchDetail(coreerrors.IsValidationError, http.StatusBadRequest, "InvalidRequest"),
)

// SearchActorsHandler serves social.coves.actor.searchActors and
// social.coves.actor.searchActorsTypeahead.
type SearchActorsHandler struct {
	service users.ActorSearchService
}

// NewSearchActorsHandler builds the people-search handler.
func NewSearchActorsHandler(service users.ActorSearchService) *SearchActorsHandler {
	return &SearchActorsHandler{service: service}
}

// HandleSearchActors serves GET /xrpc/social.coves.actor.searchActors.
func (h *SearchActorsHandler) HandleSearchActors(w http.ResponseWriter, r *http.Request) {
	req, message := parseActorSearchRequest(r, defaultSearchActorsLimit, maxSearchActorsLimit, true)
	if message != "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest", message)
		return
	}
	response, err := h.service.SearchActors(r.Context(), req)
	if err != nil {
		// Search errors can quote the query, so their text stays out of the logs.
		actorSearchErrorMapper.WriteWithoutErrorText(w, err)
		return
	}
	if response.Actors == nil {
		response.Actors = []users.ProfileView{}
	}
	writeActorSearchResponse(w, response)
}

// HandleSearchActorsTypeahead serves GET /xrpc/social.coves.actor.searchActorsTypeahead.
func (h *SearchActorsHandler) HandleSearchActorsTypeahead(w http.ResponseWriter, r *http.Request) {
	req, message := parseActorSearchRequest(r, defaultSearchActorsTypeaheadLimit, maxSearchActorsTypeaheadLimit, false)
	if message != "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest", message)
		return
	}
	response, err := h.service.SearchActorsTypeahead(r.Context(), req)
	if err != nil {
		// Search errors can quote the query, so their text stays out of the logs.
		actorSearchErrorMapper.WriteWithoutErrorText(w, err)
		return
	}
	if response.Actors == nil {
		response.Actors = []users.ProfileView{}
	}
	writeActorSearchResponse(w, response)
}

// parseActorSearchRequest validates the query parameters and applies the
// limit default. The cursor is read only when acceptsCursor is set. A rejected
// request returns a non-empty message, which never quotes the parameter's
// value. The viewer comes only from the auth middleware.
func parseActorSearchRequest(r *http.Request, defaultLimit, maxLimit int, acceptsCursor bool) (users.ActorSearchRequest, string) {
	query := r.URL.Query()
	req := users.ActorSearchRequest{Limit: defaultLimit, ViewerDID: middleware.GetUserDID(r)}

	req.Query = query.Get("q")
	if req.Query == "" {
		return req, "q parameter is required"
	}
	if len(req.Query) > maxActorSearchQueryLength {
		return req, "q must be at most 500 bytes"
	}
	// Postgres rejects NUL in text, so it is a client error, not a 500.
	if strings.ContainsRune(req.Query, 0) || !utf8.ValidString(req.Query) {
		return req, "q must be valid UTF-8 without NUL characters"
	}

	if _, present := query["limit"]; present {
		limit, err := strconv.Atoi(query.Get("limit"))
		if err != nil {
			return req, "limit must be an integer"
		}
		if limit < 1 || limit > maxLimit {
			return req, "limit must be between 1 and " + strconv.Itoa(maxLimit)
		}
		req.Limit = limit
	}

	if acceptsCursor {
		if cursor := query.Get("cursor"); cursor != "" {
			if len(cursor) > maxActorSearchCursorLength {
				return req, "cursor must be at most 4096 bytes"
			}
			req.Cursor = &cursor
		}
	}

	return req, ""
}

// writeActorSearchResponse encodes response before writing the status, so an
// encoding failure can still be answered as an error.
func writeActorSearchResponse(w http.ResponseWriter, response any) {
	responseBytes, err := json.Marshal(response)
	if err != nil {
		log.Printf("ERROR: Failed to encode people search response: %v", err)
		writeError(w, http.StatusInternalServerError, "InternalServerError", "Failed to encode response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(responseBytes); err != nil {
		log.Printf("ERROR: Failed to write people search response: %v", err)
	}
}
