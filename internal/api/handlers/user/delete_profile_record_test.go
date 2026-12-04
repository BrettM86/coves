package user

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	oauthlib "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"Coves/internal/api/middleware"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/users"
)

const (
	deleteProfileDID       = "did:plc:deleteprofile7q"
	deleteProfileSessionID = "session-delete-profile-1"
	deleteProfileToken     = "delete-profile-access-token"
	deleteProfileCID       = "bafyreideleteprofileself"

	profileGetRecordPath    = "/xrpc/com.atproto.repo.getRecord"
	profileDeleteRecordPath = "/xrpc/com.atproto.repo.deleteRecord"
)

// deleteProfilePDSRequest is one request the fake PDS received.
type deleteProfilePDSRequest struct {
	path       string
	repo       string
	collection string
	rkey       string
	swapRecord string
}

// deleteProfilePDS is a fake PDS holding one profile record answer for
// getRecord; deleteRecord always succeeds.
type deleteProfilePDS struct {
	mu        sync.Mutex
	getStatus int
	getBody   string
	requests  []deleteProfilePDSRequest
	server    *httptest.Server
}

func startDeleteProfilePDS(t *testing.T, getStatus int, getBody string) *deleteProfilePDS {
	t.Helper()
	p := &deleteProfilePDS{getStatus: getStatus, getBody: getBody}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		request := deleteProfilePDSRequest{path: r.URL.Path}
		switch r.URL.Path {
		case profileGetRecordPath:
			query := r.URL.Query()
			request.repo, request.collection, request.rkey = query.Get("repo"), query.Get("collection"), query.Get("rkey")
		default:
			request.repo, request.collection, request.rkey, request.swapRecord = body["repo"], body["collection"], body["rkey"], body["swapRecord"]
		}
		p.mu.Lock()
		p.requests = append(p.requests, request)
		p.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case profileGetRecordPath:
			w.WriteHeader(p.getStatus)
			_, _ = w.Write([]byte(p.getBody))
		case profileDeleteRecordPath:
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected PDS request %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"InternalServerError","message":"unexpected"}`))
		}
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *deleteProfilePDS) received() []deleteProfilePDSRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]deleteProfilePDSRequest(nil), p.requests...)
}

func (p *deleteProfilePDS) receivedOn(path string) []deleteProfilePDSRequest {
	var out []deleteProfilePDSRequest
	for _, request := range p.received() {
		if request.path == path {
			out = append(out, request)
		}
	}
	return out
}

// deleteProfileRecordRepo is the profile record repository RemoveIfBare
// clears the seen mark through; the delete handler path never reads or marks.
type deleteProfileRecordRepo struct {
	users.CovesProfileRecordRepository
}

func (deleteProfileRecordRepo) ClearCovesProfileRecordSeen(context.Context, string) error {
	return nil
}

// newProfileRecordRemover wires the real CovesProfileRecords over the fake PDS
// and returns the remover the delete handler takes, plus the session IDs its
// client factory was asked for.
func newProfileRecordRemover(t *testing.T, fake *deleteProfilePDS) (func(ctx context.Context, did, sessionID string), *[]string) {
	t.Helper()
	var factorySessions []string
	factory := func(ctx context.Context, did, sessionID string) (users.CovesProfileRecordSessionClient, error) {
		factorySessions = append(factorySessions, sessionID)
		client, err := pds.NewFromAccessToken(fake.server.URL, did, deleteProfileToken, pds.WithPrivateHostsAllowed())
		if err != nil {
			return nil, err
		}
		sessionClient, ok := client.(users.CovesProfileRecordSessionClient)
		if !ok {
			return nil, fmt.Errorf("pds client %T cannot delete with a swap guard", client)
		}
		return sessionClient, nil
	}
	records := users.NewCovesProfileRecords(deleteProfileRecordRepo{}, factory)
	return func(ctx context.Context, did, sessionID string) {
		records.RemoveIfBare(ctx, did, sessionID)
	}, &factorySessions
}

func oauthAuthenticatedDeleteRequest() *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.actor.deleteAccount", nil)
	session := &oauthlib.ClientSessionData{
		AccountDID:  syntax.DID(deleteProfileDID),
		SessionID:   deleteProfileSessionID,
		AccessToken: deleteProfileToken,
	}
	ctx := middleware.SetTestUserDID(request.Context(), deleteProfileDID)
	ctx = middleware.SetTestOAuthSession(ctx, session)
	return request.WithContext(ctx)
}

func storedSelfProfile(valueJSON string) string {
	return fmt.Sprintf(`{"uri":"at://%s/social.coves.actor.profile/self","cid":%q,"value":%s}`, deleteProfileDID, deleteProfileCID, valueJSON)
}

func TestDeleteAccountHandler_RemovesTheBareProfileRecordFirst(t *testing.T) {
	tests := []struct {
		name       string
		oauth      bool
		getStatus  int
		getBody    string
		wantDelete bool
	}{
		{
			name:       "bare self record is deleted under its read CID",
			oauth:      true,
			getStatus:  http.StatusOK,
			getBody:    storedSelfProfile(`{"$type":"social.coves.actor.profile","createdAt":"2025-03-04T12:06:07Z"}`),
			wantDelete: true,
		},
		{
			name:      "self record with a display name is kept",
			oauth:     true,
			getStatus: http.StatusOK,
			getBody:   storedSelfProfile(`{"$type":"social.coves.actor.profile","createdAt":"2025-03-04T12:06:07Z","displayName":"Alice"}`),
		},
		{
			name:      "a PDS read failure does not block erasure",
			oauth:     true,
			getStatus: http.StatusInternalServerError,
			getBody:   `{"error":"InternalServerError","message":"pds is down"}`,
		},
		{
			name:      "no OAuth session sends nothing to the PDS",
			oauth:     false,
			getStatus: http.StatusOK,
			getBody:   storedSelfProfile(`{"$type":"social.coves.actor.profile","createdAt":"2025-03-04T12:06:07Z"}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := startDeleteProfilePDS(t, tt.getStatus, tt.getBody)
			remover, factorySessions := newProfileRecordRemover(t, fake)
			mockService := new(MockUserService)
			var requestsBeforeDeletion []deleteProfilePDSRequest
			mockService.On("DeleteAccount", mock.Anything, deleteProfileDID).Run(func(mock.Arguments) {
				requestsBeforeDeletion = fake.received()
			}).Return(nil)
			handler := NewDeleteHandler(mockService, WithProfileRecordRemover(remover))

			request := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.actor.deleteAccount", nil)
			request = request.WithContext(middleware.SetTestUserDID(request.Context(), deleteProfileDID))
			if tt.oauth {
				request = oauthAuthenticatedDeleteRequest()
			}
			response := httptest.NewRecorder()
			handler.HandleDeleteAccount(response, request)

			assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
			mockService.AssertCalled(t, "DeleteAccount", mock.Anything, deleteProfileDID)

			if !tt.oauth {
				assert.Empty(t, fake.received(), "a request without an OAuth session has no session to act through")
				assert.Empty(t, *factorySessions)
				return
			}

			reads := fake.receivedOn(profileGetRecordPath)
			require.Len(t, reads, 1, "the profile record must be read through the user's session before erasure")
			assert.Equal(t, deleteProfilePDSRequest{path: profileGetRecordPath, repo: deleteProfileDID, collection: "social.coves.actor.profile", rkey: "self"}, reads[0])
			assert.Equal(t, []string{deleteProfileSessionID}, *factorySessions)

			deletes := fake.receivedOn(profileDeleteRecordPath)
			if !tt.wantDelete {
				assert.Empty(t, deletes, "a profile record that is not bare must stay")
				assert.Len(t, requestsBeforeDeletion, 1, "the read must happen before the account is erased")
				return
			}
			require.Len(t, deletes, 1)
			assert.Equal(t, deleteProfilePDSRequest{path: profileDeleteRecordPath, repo: deleteProfileDID, collection: "social.coves.actor.profile", rkey: "self", swapRecord: deleteProfileCID}, deletes[0])
			assert.Len(t, requestsBeforeDeletion, 2, "the bare record must be deleted before the account is erased")
		})
	}
}
