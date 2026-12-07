package community

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/core/communities"
)

// getCreationAllowance tells a signed-in viewer whether they may create a
// community and, when the per-account limit applies to them, how many creates
// they have left and when the next one frees up. The instance-wide hourly
// limit is never exposed.

const (
	allowanceHandlerViewer = "did:plc:allowancehandlerviewer"
	allowanceHandlerAdmin  = "did:plc:allowancehandleradmin0"
)

func allowanceHandlerTime(value time.Time) *time.Time { return &value }

func TestGetCreationAllowanceHandler_Response(t *testing.T) {
	t.Parallel()

	limitedOneLeft := communities.CreationAllowance{
		Limited: true, Limit: 4, Remaining: 3,
		NextAvailableAt: allowanceHandlerTime(time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)),
	}

	for _, test := range []struct {
		name          string
		creation      communities.CreationPolicy
		viewer        string
		allowance     communities.CreationAllowance
		wantBody      map[string]any
		wantServiceBy string
	}{
		{
			name:          "limited viewer under anyone",
			creation:      communities.CreationAnyone,
			viewer:        allowanceHandlerViewer,
			allowance:     limitedOneLeft,
			wantBody:      map[string]any{"canCreate": true, "limit": float64(4), "remaining": float64(3), "nextAvailableAt": "2026-11-27T10:00:00Z"},
			wantServiceBy: allowanceHandlerViewer,
		},
		{
			name:     "limited viewer with none left still sends remaining zero",
			creation: communities.CreationAnyone,
			viewer:   allowanceHandlerViewer,
			allowance: communities.CreationAllowance{
				Limited: true, Limit: 4, Remaining: 0,
				NextAvailableAt: allowanceHandlerTime(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)),
			},
			wantBody:      map[string]any{"canCreate": true, "limit": float64(4), "remaining": float64(0), "nextAvailableAt": "2026-11-29T12:00:00Z"},
			wantServiceBy: allowanceHandlerViewer,
		},
		{
			name:          "limited viewer with no creates omits nextAvailableAt",
			creation:      communities.CreationAnyone,
			viewer:        allowanceHandlerViewer,
			allowance:     communities.CreationAllowance{Limited: true, Limit: 4, Remaining: 4},
			wantBody:      map[string]any{"canCreate": true, "limit": float64(4), "remaining": float64(4)},
			wantServiceBy: allowanceHandlerViewer,
		},
		{
			name:          "unlimited viewer under anyone omits the limit fields",
			creation:      communities.CreationAnyone,
			viewer:        allowanceHandlerViewer,
			allowance:     communities.CreationAllowance{Limited: false},
			wantBody:      map[string]any{"canCreate": true},
			wantServiceBy: allowanceHandlerViewer,
		},
		{
			name:     "nextAvailableAt keeps sub-second precision and is sent in UTC",
			creation: communities.CreationAnyone,
			viewer:   allowanceHandlerViewer,
			allowance: communities.CreationAllowance{
				Limited: true, Limit: 4, Remaining: 2,
				NextAvailableAt: allowanceHandlerTime(time.Date(2026, 11, 27, 11, 0, 0, 123456000, time.FixedZone("UTC+1", 3600))),
			},
			wantBody:      map[string]any{"canCreate": true, "limit": float64(4), "remaining": float64(2), "nextAvailableAt": "2026-11-27T10:00:00.123456Z"},
			wantServiceBy: allowanceHandlerViewer,
		},
		{
			name:      "non-admin under instance-admins cannot create and gets no limit fields",
			creation:  communities.CreationInstanceAdmins,
			viewer:    allowanceHandlerViewer,
			allowance: limitedOneLeft,
			wantBody:  map[string]any{"canCreate": false},
		},
		{
			name:          "admin under instance-admins can create",
			creation:      communities.CreationInstanceAdmins,
			viewer:        allowanceHandlerAdmin,
			allowance:     communities.CreationAllowance{Limited: false},
			wantBody:      map[string]any{"canCreate": true},
			wantServiceBy: allowanceHandlerAdmin,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var serviceViewers []string
			handler := NewGetCreationAllowanceHandler(&mockCommunityService{
				allowanceFunc: func(_ context.Context, viewerDID string) (communities.CreationAllowance, error) {
					serviceViewers = append(serviceViewers, viewerDID)
					return test.allowance, nil
				},
			}, test.creation, adminSet{allowanceHandlerAdmin: true})

			w := serveGetCreationAllowance(handler, test.viewer)

			if w.Code != http.StatusOK {
				t.Fatalf("expected status 200, got %d: %s", w.Code, w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decoding the response: %v (body %q)", err, w.Body.String())
			}
			if len(body) != len(test.wantBody) {
				t.Errorf("expected exactly the keys of %v, got %v", test.wantBody, body)
			}
			for key, want := range test.wantBody {
				got, present := body[key]
				if !present {
					t.Errorf("expected key %q in %v", key, body)
					continue
				}
				if got != want {
					t.Errorf("%s: expected %v, got %v", key, want, got)
				}
			}
			if test.wantServiceBy == "" && len(serviceViewers) != 0 {
				t.Errorf("a viewer who cannot create must not reach the service, got %v", serviceViewers)
			}
			if test.wantServiceBy != "" && (len(serviceViewers) != 1 || serviceViewers[0] != test.wantServiceBy) {
				t.Errorf("expected the service asked once for %q, got %v", test.wantServiceBy, serviceViewers)
			}
		})
	}
}

func TestGetCreationAllowanceHandler_ServiceErrorIsInternal(t *testing.T) {
	t.Parallel()

	handler := NewGetCreationAllowanceHandler(&mockCommunityService{
		allowanceFunc: func(context.Context, string) (communities.CreationAllowance, error) {
			return communities.CreationAllowance{}, errors.New("pq: relation community_provisioning_accounts is locked")
		},
	}, communities.CreationAnyone, adminSet{})

	w := serveGetCreationAllowance(handler, allowanceHandlerViewer)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "community_provisioning_accounts") {
		t.Errorf("the response must not leak the internal error, got %q", w.Body.String())
	}
}

// A request that ends before the allowance is read is reported the way every
// community handler reports request lifecycle errors, not as a server failure.
func TestGetCreationAllowanceHandler_RequestLifecycleErrors(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "canceled request", err: fmt.Errorf("listing recent community creates: %w", context.Canceled), wantStatus: http.StatusBadRequest, wantCode: "RequestCanceled"},
		{name: "deadline exceeded", err: fmt.Errorf("listing recent community creates: %w", context.DeadlineExceeded), wantStatus: http.StatusGatewayTimeout, wantCode: "Timeout"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			handler := NewGetCreationAllowanceHandler(&mockCommunityService{
				allowanceFunc: func(context.Context, string) (communities.CreationAllowance, error) {
					return communities.CreationAllowance{}, test.err
				},
			}, communities.CreationAnyone, adminSet{})

			w := serveGetCreationAllowance(handler, allowanceHandlerViewer)

			if w.Code != test.wantStatus {
				t.Fatalf("expected status %d, got %d: %s", test.wantStatus, w.Code, w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decoding the response: %v (body %q)", err, w.Body.String())
			}
			if body["error"] != test.wantCode {
				t.Errorf("expected error %q, got %v", test.wantCode, body["error"])
			}
		})
	}
}

func serveGetCreationAllowance(handler *GetCreationAllowanceHandler, viewer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.community.getCreationAllowance", nil)
	req = req.WithContext(context.WithValue(req.Context(), middleware.UserDIDKey, viewer))
	w := httptest.NewRecorder()
	handler.HandleGetCreationAllowance(w, req)
	return w
}
