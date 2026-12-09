package community

import (
	"encoding/json"
	"log"
	"net/http"

	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/communities"
)

// SubscribeHandler handles community subscriptions
type SubscribeHandler struct {
	service communities.Service
}

// NewSubscribeHandler creates a new subscribe handler
func NewSubscribeHandler(service communities.Service) *SubscribeHandler {
	return &SubscribeHandler{
		service: service,
	}
}

// HandleSubscribe subscribes a user to a community
// POST /xrpc/social.coves.community.subscribe
//
// Request body: { "community": "<identifier>", "contentVisibility": 3, "favorite": true }
// contentVisibility and favorite are optional; an omitted value keeps the
// existing subscription's setting (or the default on a new subscription).
// Response: { "uri", "cid", "existing", "favorite", "contentVisibility" }, the
// last two being the stored settings after the call. A rewrite that keeps
// losing to concurrent changes of the record, or whose record was removed or
// replaced by a different record during the rewrite, answers 409
// SubscriptionConflict.
// Where <identifier> can be:
//   - DID: did:plc:xxx
//   - Canonical handle: name.coves.social (legacy communities: c-name.coves.social)
//   - Scoped identifier: !name@coves.social
//   - At-identifier: @name.coves.social
func (h *SubscribeHandler) HandleSubscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse request body
	var req struct {
		Community         string `json:"community"`         // DID, handle, or scoped identifier
		ContentVisibility *int   `json:"contentVisibility"` // Optional: 1-5 scale
		Favorite          *bool  `json:"favorite"`          // Optional; a non-boolean fails decoding with 400 InvalidRequest
	}

	if !xrpc.DecodeJSON(w, r, reqbody.LimitSmall, &req) {
		return
	}

	if req.Community == "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest", "community is required")
		return
	}

	// 0 tells the service the value was omitted: an existing subscription
	// keeps its value and a new one gets the default.
	contentVisibility := 0
	if req.ContentVisibility != nil {
		contentVisibility = *req.ContentVisibility
		if contentVisibility < 1 || contentVisibility > 5 {
			writeError(w, http.StatusBadRequest, "InvalidRequest", "contentVisibility must be between 1 and 5")
			return
		}
	}

	// Get OAuth session from context (injected by auth middleware)
	// The session contains the user's DID and credentials needed for DPoP authentication
	session := middleware.GetOAuthSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "AuthRequired", "Authentication required")
		return
	}

	// Subscribe via service (write-forward to PDS with DPoP authentication)
	// Service handles identifier resolution (DIDs, handles, scoped identifiers)
	subscription, err := h.service.SubscribeToCommunity(r.Context(), session, req.Community, contentVisibility, req.Favorite)
	if err != nil {
		handleServiceError(w, err)
		return
	}

	// Return success response. favorite and contentVisibility are the
	// settings the subscription holds after the call, from the service result.
	response := map[string]interface{}{
		"uri":               subscription.RecordURI,
		"cid":               subscription.RecordCID,
		"existing":          subscription.Existing,
		"favorite":          subscription.Favorite,
		"contentVisibility": subscription.ContentVisibility,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}

// HandleUnsubscribe unsubscribes a user from a community
// POST /xrpc/social.coves.community.unsubscribe
//
// Request body: { "community": "<identifier>" }
// Where <identifier> can be:
//   - DID: did:plc:xxx
//   - Canonical handle: name.coves.social (legacy communities: c-name.coves.social)
//   - Scoped identifier: !name@coves.social
//   - At-identifier: @name.coves.social
func (h *SubscribeHandler) HandleUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse request body
	var req struct {
		Community string `json:"community"` // DID, handle, or scoped identifier
	}

	if !xrpc.DecodeJSON(w, r, reqbody.LimitSmall, &req) {
		return
	}

	if req.Community == "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest", "community is required")
		return
	}

	// Get OAuth session from context (injected by auth middleware)
	// The session contains the user's DID and credentials needed for DPoP authentication
	session := middleware.GetOAuthSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "AuthRequired", "Authentication required")
		return
	}

	// Unsubscribe via service (delete record on PDS with DPoP authentication)
	// Service handles identifier resolution (DIDs, handles, scoped identifiers)
	err := h.service.UnsubscribeFromCommunity(r.Context(), session, req.Community)
	if err != nil {
		handleServiceError(w, err)
		return
	}

	// Return success response
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	}); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}
