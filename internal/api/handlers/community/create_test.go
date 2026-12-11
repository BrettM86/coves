package community

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/communities"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockCommunityService implements communities.Service for testing
type mockCommunityService struct {
	createFunc    func(ctx context.Context, req communities.CreateCommunityRequest) (*communities.Community, error)
	subscribeFunc func(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string, contentVisibility int, favorite *bool) (*communities.Subscription, error)
	allowanceFunc func(ctx context.Context, viewerDID string) (communities.CreationAllowance, error)
}

func (m *mockCommunityService) CreationAllowance(ctx context.Context, viewerDID string) (communities.CreationAllowance, error) {
	if m.allowanceFunc != nil {
		return m.allowanceFunc(ctx, viewerDID)
	}
	return communities.CreationAllowance{}, nil
}

func (m *mockCommunityService) CreateCommunity(ctx context.Context, req communities.CreateCommunityRequest) (*communities.Community, error) {
	if m.createFunc != nil {
		return m.createFunc(ctx, req)
	}
	return &communities.Community{
		DID:         "did:plc:test123",
		Handle:      "c-test.coves.social",
		RecordURI:   "at://did:plc:test123/social.coves.community.profile/self",
		RecordCID:   "bafytest123",
		DisplayName: req.DisplayName,
		Description: req.Description,
		Visibility:  req.Visibility,
		CreatedAt:   time.Now(),
	}, nil
}

func (m *mockCommunityService) GetCommunity(ctx context.Context, identifier string) (*communities.Community, error) {
	return nil, nil
}

func (m *mockCommunityService) UpdateCommunity(ctx context.Context, req communities.UpdateCommunityRequest) (*communities.Community, error) {
	return nil, nil
}

func (m *mockCommunityService) ListCommunities(ctx context.Context, req communities.ListCommunitiesRequest) ([]*communities.Community, error) {
	return nil, nil
}

func (m *mockCommunityService) SearchCommunities(ctx context.Context, req communities.SearchCommunitiesRequest) ([]*communities.Community, int, error) {
	return nil, 0, nil
}

func (m *mockCommunityService) SubscribeToCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string, contentVisibility int, favorite *bool) (*communities.Subscription, error) {
	if m.subscribeFunc != nil {
		return m.subscribeFunc(ctx, session, communityIdentifier, contentVisibility, favorite)
	}
	return nil, nil
}

func (m *mockCommunityService) UnsubscribeFromCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string) error {
	return nil
}

func (m *mockCommunityService) GetUserSubscriptions(ctx context.Context, userDID string, limit, offset int) ([]*communities.Subscription, error) {
	return nil, nil
}

func (m *mockCommunityService) GetCommunitySubscribers(ctx context.Context, communityIdentifier string, limit, offset int) ([]*communities.Subscription, error) {
	return nil, nil
}

func (m *mockCommunityService) BlockCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string) (*communities.CommunityBlock, error) {
	return nil, nil
}

func (m *mockCommunityService) UnblockCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string) error {
	return nil
}

func (m *mockCommunityService) GetBlockedCommunities(ctx context.Context, userDID string, limit, offset int) ([]*communities.CommunityBlock, error) {
	return nil, nil
}

func (m *mockCommunityService) IsBlocked(ctx context.Context, userDID, communityIdentifier string) (bool, error) {
	return false, nil
}

func (m *mockCommunityService) GetMembership(ctx context.Context, userDID, communityIdentifier string) (*communities.Membership, error) {
	return nil, nil
}

func (m *mockCommunityService) ListCommunityMembers(ctx context.Context, communityIdentifier string, limit, offset int) ([]*communities.Membership, error) {
	return nil, nil
}

func (m *mockCommunityService) ValidateHandle(handle string) error {
	return nil
}

func (m *mockCommunityService) ResolveCommunityIdentifier(ctx context.Context, identifier string) (string, error) {
	return identifier, nil
}

func (m *mockCommunityService) EnsureFreshToken(ctx context.Context, community *communities.Community) (*communities.Community, error) {
	return community, nil
}

func (m *mockCommunityService) GetByDID(ctx context.Context, did string) (*communities.Community, error) {
	return nil, nil
}

// adminSet is an InstanceAdminChecker that recognizes exactly the DIDs it holds.
type adminSet map[string]bool

func (a adminSet) IsInstanceAdmin(did string) bool { return a[did] }

// TestCreateHandler_CreationPolicy pins who the COMMUNITY_CREATION policy lets
// through: anyone lets an ordinary account create, instance-admins refuses it
// with CommunityCreationRestricted before the service is reached, and a zero
// policy (nothing configured) fails closed rather than open.
func TestCreateHandler_CreationPolicy(t *testing.T) {
	t.Parallel()

	const (
		adminDID  = "did:plc:creationadmin"
		memberDID = "did:plc:creationmember"
	)

	tests := []struct {
		name               string
		policy             communities.CreationPolicy
		callerDID          string
		wantStatus         int
		wantError          string
		wantServiceReached bool
	}{
		{name: "anyone lets a non-admin create", policy: communities.CreationAnyone, callerDID: memberDID, wantStatus: http.StatusOK, wantServiceReached: true},
		{name: "instance-admins refuses a non-admin", policy: communities.CreationInstanceAdmins, callerDID: memberDID, wantStatus: http.StatusForbidden, wantError: "CommunityCreationRestricted", wantServiceReached: false},
		{name: "instance-admins lets an admin create", policy: communities.CreationInstanceAdmins, callerDID: adminDID, wantStatus: http.StatusOK, wantServiceReached: true},
		{name: "unset policy fails closed for a non-admin", policy: "", callerDID: memberDID, wantStatus: http.StatusForbidden, wantError: "CommunityCreationRestricted", wantServiceReached: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reached := false
			handler := NewCreateHandler(&mockCommunityService{
				createFunc: func(context.Context, communities.CreateCommunityRequest) (*communities.Community, error) {
					reached = true
					return &communities.Community{DID: "did:plc:created", Handle: "c-gardening.coves.social"}, nil
				},
			}, tc.policy, adminSet{adminDID: true})

			bodyBytes, err := json.Marshal(map[string]any{"name": "gardening", "visibility": "public"})
			if err != nil {
				t.Fatalf("encoding the request body: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.community.create", bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(context.WithValue(req.Context(), middleware.UserDIDKey, tc.callerDID))

			w := httptest.NewRecorder()
			handler.HandleCreate(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("expected status %d, got %d: %s", tc.wantStatus, w.Code, w.Body.String())
			}
			if reached != tc.wantServiceReached {
				t.Fatalf("service reached = %v, want %v", reached, tc.wantServiceReached)
			}
			if tc.wantError != "" {
				var errResp struct {
					Error string `json:"error"`
				}
				if err := json.NewDecoder(w.Body).Decode(&errResp); err != nil {
					t.Fatalf("decoding the error response: %v", err)
				}
				if errResp.Error != tc.wantError {
					t.Fatalf("expected error %q, got %q", tc.wantError, errResp.Error)
				}
			}
		})
	}
}

func TestCreateHandler_RequiresAuth(t *testing.T) {
	mockService := &mockCommunityService{}
	handler := NewCreateHandler(mockService, communities.CreationAnyone, adminSet{})

	// Create request without auth context
	reqBody := map[string]interface{}{
		"name":        "testcommunity",
		"displayName": "Test Community",
		"description": "Test description",
		"visibility":  "public",
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("Failed to marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.community.create", bytes.NewBuffer(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	// No user DID in context

	w := httptest.NewRecorder()
	handler.HandleCreate(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("Expected status 401, got %d. Body: %s", w.Code, w.Body.String())
	}

	var errResp struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(w.Body).Decode(&errResp); err != nil {
		t.Fatalf("Failed to decode error response: %v", err)
	}
	if errResp.Error != "AuthRequired" {
		t.Errorf("Expected error AuthRequired, got %s", errResp.Error)
	}
}

// The create handler's contract with a client: which fields it refuses to take
// from the request, and what a success answers.
//
// The refusals came down a tier from tests/integration/community_e2e_test.go's
// "Create via XRPC endpoint" subtest, which stated them only as a comment
// ("NOTE: Both createdByDid and hostedByDid are derived server-side") while
// asserting neither. They are the community domain's authorship boundary — a
// client that could set createdByDid would create communities in someone else's
// name, and one that could set hostedByDid would claim this instance hosts a
// community for a domain it does not own — so they are worth an actual test.

// createdBy runs one create request as userDID and returns the service request
// it produced alongside the recorder.
func createdBy(t *testing.T, userDID string, body map[string]any) (communities.CreateCommunityRequest, *httptest.ResponseRecorder) {
	t.Helper()

	var forwarded communities.CreateCommunityRequest
	service := &mockCommunityService{
		createFunc: func(_ context.Context, req communities.CreateCommunityRequest) (*communities.Community, error) {
			forwarded = req
			return createdCommunity(req), nil
		},
	}

	ctx := context.Background()
	if userDID != "" {
		ctx = context.WithValue(ctx, middleware.UserDIDKey, userDID)
	}
	// Serve first: Go leaves the order of a return list's operand reads and
	// calls unspecified, so forwarded must be read after the call.
	rec := serveCreate(t, ctx, service, body)
	return forwarded, rec
}

// createdCommunity is the community the fake service answers a create with.
func createdCommunity(req communities.CreateCommunityRequest) *communities.Community {
	return &communities.Community{
		DID:       "did:plc:created",
		Handle:    "c-" + req.Name + ".coves.social",
		RecordURI: "at://did:plc:created/social.coves.community.profile/self",
		RecordCID: "bafycreated",
		// Seeded so the response assertion can prove the handler serves
		// a hand-built envelope rather than the entity — see
		// assertRecordWriteEnvelope in update_test.go. A community
		// created through the service really does carry these.
		PDSPassword:     "hunter2",
		PDSAccessToken:  "access-jwt",
		PDSRefreshToken: "refresh-jwt",
	}
}

// serveCreate sends one create request carrying body on ctx through a handler
// over service, under the anyone creation policy, and returns the recorder.
func serveCreate(t *testing.T, ctx context.Context, service *mockCommunityService, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()

	handler := NewCreateHandler(service, communities.CreationAnyone, adminSet{})

	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encoding the request body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.community.create", bytes.NewReader(encoded))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(ctx)

	w := httptest.NewRecorder()
	handler.HandleCreate(w, req)
	return w
}

func TestCreateHandler_DerivesTheCreatorFromTheSession(t *testing.T) {
	t.Parallel()

	forwarded, w := createdBy(t, "did:plc:author", map[string]any{
		"name":        "gaming",
		"displayName": "Gaming",
		"visibility":  "public",
	})

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if forwarded.CreatedByDID != "did:plc:author" {
		t.Errorf("expected the authenticated DID as the creator, service saw %q", forwarded.CreatedByDID)
	}
	if forwarded.HostedByDID != "" {
		t.Errorf("the handler must leave hostedByDid empty for the service to stamp, forwarded %q", forwarded.HostedByDID)
	}
}

func TestCreateHandler_RefusesClientSuppliedAuthorship(t *testing.T) {
	t.Parallel()

	// Refused outright rather than overwritten: silently replacing a supplied
	// createdByDid would let a client believe it had created a community on
	// another user's behalf, and the 400 is what tells it otherwise.
	for _, field := range []string{"createdByDid", "hostedByDid"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()

			forwarded, w := createdBy(t, "did:plc:author", map[string]any{
				"name":       "gaming",
				"visibility": "public",
				field:        "did:plc:someoneelse",
			})

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 when a client supplies %s, got %d: %s", field, w.Code, w.Body.String())
			}
			if forwarded.Name != "" {
				t.Errorf("the handler forwarded the request to the service instead of rejecting it")
			}

			var errResp struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("decoding the error response: %v (body %q)", err, w.Body.String())
			}
			if errResp.Error != "InvalidRequest" {
				t.Errorf("expected error InvalidRequest, got %q", errResp.Error)
			}
			if !strings.Contains(errResp.Message, field) {
				t.Errorf("the message should name the offending field %q, got %q", field, errResp.Message)
			}
		})
	}
}

func TestCreateHandler_SuccessResponse(t *testing.T) {
	t.Parallel()

	// The four fields social.coves.community.create's lexicon promises, and only
	// those four. A client writes the community's first post against this uri
	// and addresses it by this did, so a renamed key is a broken client rather
	// than a cosmetic change — and an EXTRA key is a credential leak, which is
	// why the assertion is on the exact key set.
	_, w := createdBy(t, "did:plc:author", map[string]any{
		"name":       "gaming",
		"visibility": "public",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	assertRecordWriteEnvelope(t, w, map[string]string{
		"uri":    "at://did:plc:created/social.coves.community.profile/self",
		"cid":    "bafycreated",
		"did":    "did:plc:created",
		"handle": "c-gaming.coves.social",
	})
}

// subscribeCall is one SubscribeToCommunity call the fake service saw.
type subscribeCall struct {
	ctxErr            error
	hasDeadline       bool
	session           *oauth.ClientSessionData
	community         string
	contentVisibility int
	favorite          *bool
}

// TestCreateHandler_SubscribesTheCreator pins the creator auto-subscribe: a
// successful create subscribes the creator to the new community with their own
// OAuth session, default content visibility and no favorite. The subscribe is
// best effort — when it fails, or there is no OAuth session to write it with,
// the community still exists, so the create still answers its exact 200
// envelope.
func TestCreateHandler_SubscribesTheCreator(t *testing.T) {
	t.Parallel()

	const creatorDID = "did:plc:author"
	session := createTestOAuthSession(creatorDID)

	tests := []struct {
		name               string
		session            *oauth.ClientSessionData
		visibility         string
		subscribeErr       error
		wantSubscribeCalls int
	}{
		{name: "subscribes the creator with their session", session: session, wantSubscribeCalls: 1},
		// The service refuses every subscribe to a private community, so the
		// handler must not attempt one.
		{name: "a private community does not subscribe the creator", session: session, visibility: "private", wantSubscribeCalls: 0},
		{name: "a failed subscribe still answers the create", session: session, subscribeErr: errors.New("PDS refused the subscription record"), wantSubscribeCalls: 1},
		{name: "no OAuth session still answers the create", session: nil, wantSubscribeCalls: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu    sync.Mutex
				calls []subscribeCall
			)
			service := &mockCommunityService{
				createFunc: func(_ context.Context, req communities.CreateCommunityRequest) (*communities.Community, error) {
					created := createdCommunity(req)
					created.Visibility = tc.visibility
					return created, nil
				},
				subscribeFunc: func(ctx context.Context, s *oauth.ClientSessionData, community string, contentVisibility int, favorite *bool) (*communities.Subscription, error) {
					mu.Lock()
					defer mu.Unlock()
					calls = append(calls, subscribeCall{session: s, community: community, contentVisibility: contentVisibility, favorite: favorite})
					if tc.subscribeErr != nil {
						return nil, tc.subscribeErr
					}
					return &communities.Subscription{UserDID: creatorDID, CommunityDID: community}, nil
				},
			}

			ctx := middleware.SetTestUserDID(context.Background(), creatorDID)
			if tc.session != nil {
				ctx = middleware.SetTestOAuthSession(ctx, tc.session)
			}
			requestVisibility := tc.visibility
			if requestVisibility == "" {
				requestVisibility = "public"
			}
			w := serveCreate(t, ctx, service, map[string]any{"name": "gaming", "visibility": requestVisibility})

			require.Equalf(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			assertRecordWriteEnvelope(t, w, map[string]string{
				"uri":    "at://did:plc:created/social.coves.community.profile/self",
				"cid":    "bafycreated",
				"did":    "did:plc:created",
				"handle": "c-gaming.coves.social",
			})

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, calls, tc.wantSubscribeCalls, "SubscribeToCommunity calls")
			for _, call := range calls {
				assert.Same(t, tc.session, call.session, "the creator's own OAuth session writes the subscription")
				assert.Equal(t, "did:plc:created", call.community, "the subscription targets the created community's DID")
				assert.Equal(t, 0, call.contentVisibility, "contentVisibility")
				assert.Nil(t, call.favorite, "favorite")
			}
		})
	}
}

// TestCreateHandler_SubscribeFailureLogRedactsTheSessionID pins that a failed
// creator subscribe is logged with the operator-useful detail of the error but
// never with the OAuth session ID the error text can embed. It swaps the
// standard logger's output, so it is not parallel.
func TestCreateHandler_SubscribeFailureLogRedactsTheSessionID(t *testing.T) {
	const (
		creatorDID = "did:plc:author"
		sessionID  = "sess-7f3a9c2e-redact-me-41b8"
	)
	session := createTestOAuthSession(creatorDID)
	session.SessionID = sessionID

	var logged bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previousOutput) })

	service := &mockCommunityService{
		createFunc: func(_ context.Context, req communities.CreateCommunityRequest) (*communities.Community, error) {
			return createdCommunity(req), nil
		},
		subscribeFunc: func(context.Context, *oauth.ClientSessionData, string, int, *bool) (*communities.Subscription, error) {
			return nil, fmt.Errorf("failed to create PDS client: failed to resume OAuth session for DID=%s, sessionID=%s: %w",
				creatorDID, sessionID, pds.ErrSessionExpired)
		},
	}

	ctx := middleware.SetTestOAuthSession(middleware.SetTestUserDID(context.Background(), creatorDID), session)
	w := serveCreate(t, ctx, service, map[string]any{"name": "gaming", "visibility": "public"})
	require.Equalf(t, http.StatusOK, w.Code, "body: %s", w.Body.String())

	output := logged.String()
	assert.NotContains(t, output, sessionID, "the log leaked the OAuth session ID")
	assert.Contains(t, output, "did:plc:created", "the log names the created community")
	assert.Contains(t, output, "failed to resume OAuth session", "the log keeps the non-secret detail of the error")
}

// TestCreateHandler_SubscribeOutlivesTheClientDisconnect pins that once the
// community exists, a client that drops the connection does not lose the
// creator's subscription: the subscribe runs on a context the request's
// cancellation does not reach, but one that still has a deadline.
func TestCreateHandler_SubscribeOutlivesTheClientDisconnect(t *testing.T) {
	t.Parallel()

	const creatorDID = "did:plc:author"

	requestCtx, disconnect := context.WithCancel(context.Background())
	t.Cleanup(disconnect)

	var (
		mu    sync.Mutex
		calls []subscribeCall
	)
	service := &mockCommunityService{
		createFunc: func(_ context.Context, req communities.CreateCommunityRequest) (*communities.Community, error) {
			// The client goes away after the community was written.
			disconnect()
			return createdCommunity(req), nil
		},
		subscribeFunc: func(ctx context.Context, s *oauth.ClientSessionData, community string, contentVisibility int, favorite *bool) (*communities.Subscription, error) {
			_, hasDeadline := ctx.Deadline()
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, subscribeCall{ctxErr: ctx.Err(), hasDeadline: hasDeadline, session: s, community: community})
			return &communities.Subscription{UserDID: creatorDID, CommunityDID: community}, nil
		},
	}

	ctx := middleware.SetTestOAuthSession(middleware.SetTestUserDID(requestCtx, creatorDID), createTestOAuthSession(creatorDID))
	serveCreate(t, ctx, service, map[string]any{"name": "gaming", "visibility": "public"})

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, calls, 1, "SubscribeToCommunity calls")
	assert.NoError(t, calls[0].ctxErr, "the subscribe context was canceled with the client's request")
	assert.True(t, calls[0].hasDeadline, "the subscribe context must carry a bounded deadline")
}

func TestCreateHandler_MalformedBody(t *testing.T) {
	t.Parallel()

	handler := NewCreateHandler(&mockCommunityService{
		createFunc: func(context.Context, communities.CreateCommunityRequest) (*communities.Community, error) {
			t.Error("the service was called with an undecodable request body")
			return nil, nil
		},
	}, communities.CreationAnyone, adminSet{})

	req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.community.create",
		bytes.NewReader([]byte("{not json")))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), middleware.UserDIDKey, "did:plc:author"))

	w := httptest.NewRecorder()
	handler.HandleCreate(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a malformed body, got %d: %s", w.Code, w.Body.String())
	}
}

// A visibility the lexicon does not define is the client's mistake, so it must
// answer 400. The handler is driven with the REAL service, so this fails for
// the real reason if the service's error is one the mapper does not recognise.
// The service's PDS and provisioner are aimed at "://", which net/url refuses
// before any socket is opened: a request that got past validation fails there,
// and validation is never what answers. The repository is nil because
// validation runs before any lookup.
func TestCreateHandler_InvalidVisibilityIsABadRequest(t *testing.T) {
	t.Parallel()

	const unparseablePDSURL = "://"
	service := communities.NewCommunityServiceWithPDSFactory(
		nil, unparseablePDSURL, "did:web:coves.example", "coves.example",
		communities.NewPDSAccountProvisioner("coves.example", unparseablePDSURL, communities.PrivateHostOptions(true)...),
		nil, nil, nil, append(communities.PrivateHostOptions(true),
			communities.WithRoleAuthorization(unusedRoleIndex{}, viewerRoles{}))...)
	handler := NewCreateHandler(service, communities.CreationAnyone, adminSet{})

	encoded, err := json.Marshal(map[string]any{
		"name":        "gardening",
		"displayName": "Gardening",
		"visibility":  "secret",
	})
	if err != nil {
		t.Fatalf("encoding the request body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.community.create", bytes.NewReader(encoded))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), middleware.UserDIDKey, "did:plc:author"))

	w := httptest.NewRecorder()
	handler.HandleCreate(w, req)

	if w.Code != 400 {
		t.Errorf("expected 400 for visibility \"secret\", got %d: %s", w.Code, w.Body.String())
	}
}

// unusedRoleIndex is a role index for a create that validation refuses before
// any role is written.
type unusedRoleIndex struct{}

func (unusedRoleIndex) ListCommunityRoles(context.Context, string) ([]communities.CommunityRole, error) {
	return nil, nil
}

func (unusedRoleIndex) ListRolesBySubject(context.Context, string) ([]communities.CommunityRole, error) {
	return nil, nil
}

func (unusedRoleIndex) UpsertCommunityRole(context.Context, communities.CommunityRole) error {
	return nil
}

func (unusedRoleIndex) DeleteCommunityRole(context.Context, string, string) error { return nil }

func (unusedRoleIndex) UpsertCommunityRoleAtRev(context.Context, communities.CommunityRole, string) (bool, error) {
	return false, nil
}

func (unusedRoleIndex) ApplyRoleRecordEvent(context.Context, communities.RoleRecordEvent) (bool, error) {
	return false, nil
}

// pdsRefusalRepo is the repository for a create that the PDS refuses: no
// community or provisioning account holds the handle yet.
type pdsRefusalRepo struct{ listTestRepo }

func (*pdsRefusalRepo) GetByHandle(context.Context, string) (*communities.Community, error) {
	return nil, communities.ErrCommunityNotFound
}

// When the PDS refuses a handle as too long, the client sent a name we should
// have refused, so the answer is a 400 the client can act on, not a 500 that
// carries our internal provisioning wrap text.
func TestCreateHandler_PDSHandleTooLongIsABadRequest(t *testing.T) {
	t.Parallel()

	assertPDSHandleRefusalIsABadRequest(t, func(w http.ResponseWriter) {
		// What the reference PDS answers for credentials of an account it
		// never created.
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"AuthenticationRequired","message":"Invalid identifier or password"}`))
	})
}

// An InvalidHandle refusal means no create with that handle can succeed, so
// the answer is a 400 without checking for an account behind the saved
// credentials: a createSession that is rate limited (or never answers) must
// not turn the refusal into a 500.
func TestCreateHandler_PDSHandleTooLongIsABadRequestWithoutASessionCheck(t *testing.T) {
	t.Parallel()

	assertPDSHandleRefusalIsABadRequest(t, func(w http.ResponseWriter) {
		t.Error("an InvalidHandle refusal must not be followed by a createSession")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"RateLimitExceeded","message":"Rate Limit Exceeded"}`))
	})
}

// assertPDSHandleRefusalIsABadRequest creates a community against a fake PDS
// that refuses createAccount with InvalidHandle and answers createSession with
// answerCreateSession, and asserts the handler answers 400.
func assertPDSHandleRefusalIsABadRequest(t *testing.T, answerCreateSession func(http.ResponseWriter)) {
	t.Helper()

	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/xrpc/com.atproto.server.createAccount":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"InvalidHandle","message":"Handle too long"}`))
		case "/xrpc/com.atproto.server.createSession":
			answerCreateSession(w)
		default:
			t.Errorf("unexpected PDS request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = w.Write([]byte(`{"error":"MethodNotImplemented","message":"Method Not Implemented"}`))
		}
	}))
	t.Cleanup(pds.Close)

	service := communities.NewCommunityServiceWithPDSFactory(
		&pdsRefusalRepo{}, pds.URL, "did:web:coves.example", "coves.example",
		communities.NewPDSAccountProvisioner("coves.example", pds.URL, communities.PrivateHostOptions(true)...),
		nil, nil, nil, append(communities.PrivateHostOptions(true),
			communities.WithRoleAuthorization(unusedRoleIndex{}, viewerRoles{}))...)
	handler := NewCreateHandler(service, communities.CreationAnyone, adminSet{})

	encoded, err := json.Marshal(map[string]any{
		"name":        "gardening",
		"displayName": "Gardening",
		"visibility":  "public",
	})
	if err != nil {
		t.Fatalf("encoding the request body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.community.create", bytes.NewReader(encoded))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), middleware.UserDIDKey, "did:plc:author"))

	w := httptest.NewRecorder()
	handler.HandleCreate(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when the PDS refuses the handle as too long, got %d: %s", w.Code, w.Body.String())
	}
	var errResp struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decoding the error response: %v (body %q)", err, w.Body.String())
	}
	if errResp.Error != "InvalidRequest" {
		t.Errorf("expected error InvalidRequest, got %q", errResp.Error)
	}
	if errResp.Message == "" {
		t.Error("the 400 must carry a message telling the client what to change")
	}
	for _, internal := range []string{"PDS account creation failed", "failed to provision"} {
		if strings.Contains(errResp.Message, internal) {
			t.Errorf("the message leaks internal wrap text %q: %q", internal, errResp.Message)
		}
	}
}

// A create that could not write its hosting record is retryable: 503
// PDSUnavailable, even when the cause underneath is the server account's
// refused login rather than anything the caller's credentials did.
func TestCreateHandler_HostingRecordUnavailableIsRetryable(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		err  error
	}{
		{
			name: "hosting record unavailable",
			err:  fmt.Errorf("community create: %w", communities.ErrHostingRecordUnavailable),
		},
		{
			name: "hosting record unavailable because the server login was refused",
			err: fmt.Errorf("%w: %w", communities.ErrHostingRecordUnavailable,
				fmt.Errorf("createSession: %w", pds.ErrUnauthorized)),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			service := &mockCommunityService{
				createFunc: func(context.Context, communities.CreateCommunityRequest) (*communities.Community, error) {
					return nil, test.err
				},
			}
			ctx := context.WithValue(context.Background(), middleware.UserDIDKey, "did:plc:author")

			rec := serveCreate(t, ctx, service, map[string]any{"name": "gardening", "visibility": "public"})

			assertXRPCError(t, rec, http.StatusServiceUnavailable, "PDSUnavailable")
		})
	}
}

// A create that fails at the hosting-record step logs the cause at ERROR: the
// 503 answer carries no detail, so the log is the only place an operator can
// see why. Not parallel: it replaces slog.Default.
func TestCreateHandler_HostingRecordUnavailableLogsTheCause(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	service := &mockCommunityService{
		createFunc: func(context.Context, communities.CreateCommunityRequest) (*communities.Community, error) {
			return nil, fmt.Errorf("%w: server account login: %w", communities.ErrHostingRecordUnavailable,
				fmt.Errorf("createSession: %w", pds.ErrUnauthorized))
		},
	}
	ctx := context.WithValue(context.Background(), middleware.UserDIDKey, "did:plc:author")

	rec := serveCreate(t, ctx, service, map[string]any{"name": "gardening", "visibility": "public"})

	assertXRPCError(t, rec, http.StatusServiceUnavailable, "PDSUnavailable")
	output := logged.String()
	assert.Contains(t, output, "level=ERROR", "the hosting-record failure was not logged at ERROR")
	assert.Contains(t, output, "server account login: createSession", "the log does not carry the cause")
}
