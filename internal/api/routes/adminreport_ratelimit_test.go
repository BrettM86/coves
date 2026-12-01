package routes_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"Coves/internal/api/middleware"
	"Coves/internal/api/routes"
	"Coves/internal/core/moderation"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateReportRouteRateLimitsPerDID drives com.atproto.moderation.createReport
// through its route registration. Every request comes from one address, as
// appeals proxied by one PDS do, so the per-caller budget must be keyed by the
// authenticated DID: one author over the limit gets a 429 XRPC error and
// another author on the same address is unaffected.
func TestCreateReportRouteRateLimitsPerDID(t *testing.T) {
	const (
		floodingAuthorDID = "did:plc:createreportflood"
		otherAuthorDID    = "did:plc:createreportother"
		perDIDLimit       = 10
	)
	sessions := newViewerAuthoritySessions()
	floodingToken := sessions.add(floodingAuthorDID)
	otherToken := sessions.add(otherAuthorDID)
	mux := chi.NewRouter()
	// The service is never reached: every request below is refused by the
	// handler's reasonType check, after the rate limiters have counted it.
	routes.RegisterCreateReportRoute(mux,
		middleware.NewInstanceAdminMiddleware(sessions, sessions, nil, moderation.NewAllowlistAuthority(nil)), nil)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	post := func(t *testing.T, token string) (int, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			server.URL+"/xrpc/com.atproto.moderation.createReport",
			strings.NewReader(`{"reasonType":"com.atproto.moderation.defs#reasonSpam"}`))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, string(body)
	}

	for attempt := 1; attempt <= perDIDLimit; attempt++ {
		status, body := post(t, floodingToken)
		require.Equal(t, http.StatusBadRequest, status, "attempt %d within the budget: %s", attempt, body)
	}

	status, body := post(t, floodingToken)
	require.Equal(t, http.StatusTooManyRequests, status, body)
	var refusal struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &refusal), "429 body must be an XRPC JSON error: %q", body)
	assert.Equal(t, "RateLimitExceeded", refusal.Error)
	assert.NotEmpty(t, refusal.Message)

	status, body = post(t, otherToken)
	assert.Equal(t, http.StatusBadRequest, status,
		"another author on the same address must keep its own budget: %s", body)
}
