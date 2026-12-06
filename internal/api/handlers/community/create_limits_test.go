package community

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"Coves/internal/api/middleware"
	"Coves/internal/core/communities"
)

// A create refused by a community creation limit answers 429 with an error name
// that says which limit was reached, even when the service wraps the refusal.
func TestCreateHandler_CreationLimitRefusals(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name            string
		refusal         *communities.CreationLimitError
		wantError       string
		wantMessageHave []string
	}{
		{
			name:            "per-account weekly limit",
			refusal:         &communities.CreationLimitError{Code: communities.CreationLimitAccountWeekly, Limit: 3},
			wantError:       "TooManyCommunities",
			wantMessageHave: []string{"7 days", "per account", "3 community creations", "retry it with the same name"},
		},
		{
			name:            "instance hourly limit",
			refusal:         &communities.CreationLimitError{Code: communities.CreationLimitInstanceHourly, Limit: 20},
			wantError:       "RateLimitExceeded",
			wantMessageHave: []string{"per hour", "instance"},
		},
		{
			name:            "unrecognised limit code is not the per-account limit",
			refusal:         &communities.CreationLimitError{Code: "something-else", Limit: 5},
			wantError:       "RateLimitExceeded",
			wantMessageHave: []string{"community creation limit"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			handler := NewCreateHandler(&mockCommunityService{
				createFunc: func(context.Context, communities.CreateCommunityRequest) (*communities.Community, error) {
					return nil, fmt.Errorf("failed to reserve community provisioning account: %w", test.refusal)
				},
			}, communities.CreationAnyone, adminSet{})

			body, err := json.Marshal(map[string]any{"name": "gardening", "visibility": "public"})
			if err != nil {
				t.Fatalf("encoding the request body: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.community.create", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(context.WithValue(req.Context(), middleware.UserDIDKey, "did:plc:creationlimited"))

			w := httptest.NewRecorder()
			handler.HandleCreate(w, req)

			if w.Code != http.StatusTooManyRequests {
				t.Fatalf("expected status 429, got %d: %s", w.Code, w.Body.String())
			}
			var errResp struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("decoding the error response: %v (body %q)", err, w.Body.String())
			}
			if errResp.Error != test.wantError {
				t.Errorf("expected error %q, got %q", test.wantError, errResp.Error)
			}
			for _, phrase := range test.wantMessageHave {
				if !strings.Contains(errResp.Message, phrase) {
					t.Errorf("the message should mention %q, got %q", phrase, errResp.Message)
				}
			}
		})
	}
}
