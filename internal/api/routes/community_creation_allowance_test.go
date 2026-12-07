package routes_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/api/routes"
	"Coves/internal/core/communities"
	"Coves/internal/core/moderation"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// allowanceRecordingService is a communities.Service that records the viewers
// CreationAllowance was asked about. Every other method is the nil embedded
// interface and panics if called.
type allowanceRecordingService struct {
	communities.Service
	mu      sync.Mutex
	viewers []string
}

func (s *allowanceRecordingService) CreationAllowance(_ context.Context, viewerDID string) (communities.CreationAllowance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.viewers = append(s.viewers, viewerDID)
	next := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	return communities.CreationAllowance{Limited: true, Limit: 4, Remaining: 3, NextAvailableAt: &next}, nil
}

// TestCommunityCreationAllowanceRoute drives
// social.coves.community.getCreationAllowance through RegisterCommunityRoutes:
// an anonymous caller is refused before the service, and a signed-in caller's
// own DID reaches it.
func TestCommunityCreationAllowanceRoute(t *testing.T) {
	const viewerDID = "did:plc:allowancerouteviewer"

	for _, test := range []struct {
		name        string
		caller      string
		wantStatus  int
		wantError   string
		wantViewers []string
	}{
		{name: "anonymous caller is refused", caller: "", wantStatus: http.StatusUnauthorized, wantError: "AuthenticationRequired", wantViewers: nil},
		{name: "signed-in caller reaches the service as themselves", caller: viewerDID, wantStatus: http.StatusOK, wantViewers: []string{viewerDID}},
	} {
		t.Run(test.name, func(t *testing.T) {
			sessions := newViewerAuthoritySessions()
			service := &allowanceRecordingService{}
			mux := chi.NewRouter()
			routes.RegisterCommunityRoutes(mux, service, nil,
				middleware.NewOAuthAuthMiddleware(sessions, sessions),
				communities.CreationAnyone, moderation.NewAllowlistAuthority(nil))
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
				server.URL+"/xrpc/social.coves.community.getCreationAllowance", nil)
			require.NoError(t, err)
			if test.caller != "" {
				request.Header.Set("Authorization", "Bearer "+sessions.add(test.caller))
			}
			response, err := server.Client().Do(request)
			require.NoError(t, err)
			defer func() { _ = response.Body.Close() }()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)

			require.Equal(t, test.wantStatus, response.StatusCode, "body: %s", body)
			service.mu.Lock()
			assert.Equal(t, test.wantViewers, service.viewers, "CreationAllowance viewers")
			service.mu.Unlock()
			if test.wantError != "" {
				var failure map[string]any
				require.NoError(t, json.Unmarshal(body, &failure), "body: %s", body)
				assert.Equal(t, test.wantError, failure["error"])
			}
			if test.wantStatus == http.StatusOK {
				var allowance map[string]any
				require.NoError(t, json.Unmarshal(body, &allowance), "body: %s", body)
				assert.Equal(t, true, allowance["canCreate"])
			}
		})
	}
}
