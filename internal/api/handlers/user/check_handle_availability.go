package user

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"Coves/internal/core/handleavailability"
)

// CheckHandleAvailabilityHandler serves social.coves.actor.checkHandleAvailability.
type CheckHandleAvailabilityHandler struct {
	checker *handleavailability.Checker
}

// NewCheckHandleAvailabilityHandler constructs a CheckHandleAvailabilityHandler.
func NewCheckHandleAvailabilityHandler(checker *handleavailability.Checker) *CheckHandleAvailabilityHandler {
	return &CheckHandleAvailabilityHandler{checker: checker}
}

type checkHandleAvailabilityResponse struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	Message   string `json:"message,omitempty"`
}

// HandleCheckHandleAvailability serves GET
// social.coves.actor.checkHandleAvailability. The answer is advisory; the
// create call stays authoritative. A PDS failure is 502, never "available".
func (h *CheckHandleAvailabilityHandler) HandleCheckHandleAvailability(w http.ResponseWriter, r *http.Request) {
	handle := r.URL.Query().Get("handle")
	if handle == "" {
		writeJSONError(w, http.StatusBadRequest, "InvalidRequest", "handle parameter is required")
		return
	}

	result, err := h.checker.Check(r.Context(), handle)
	if err != nil {
		slog.Warn("checkHandleAvailability: PDS lookup failed", slog.String("error", err.Error()))
		writeJSONError(w, http.StatusBadGateway, "UpstreamFailure", "Could not check the handle, please try again")
		return
	}

	response := checkHandleAvailabilityResponse{Available: result.Available}
	if !result.Available {
		response.Reason = string(result.Reason)
		response.Message = result.Message
	}
	responseBytes, err := json.Marshal(response)
	if err != nil {
		slog.Error("checkHandleAvailability: encoding the response failed", slog.String("error", err.Error()))
		writeJSONError(w, http.StatusInternalServerError, "InternalServerError", "Failed to encode response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(responseBytes); err != nil {
		slog.Warn("checkHandleAvailability: writing the response failed", slog.String("error", err.Error()))
	}
}
