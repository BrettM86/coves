package oauth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"
)

const (
	savesOwnerDID     = completionDID
	savesOwnerHandle  = "alice.example.invalid"
	savesModeratorDID = "did:plc:moderatormoderatormodera"
	savesOrigin       = "https://coves.example"
	savesVersion      = "saves-consent-test-1"
	savesSubject      = "at://did:plc:bbbbbbbbbbbbbbbbbbbbbbbb/social.coves.community.postv2/3l4qgjr2ojs2y"
	savesScope        = "space:social.coves.feed.saves?authority=self&skey=self&action=read&action=create&action=delete&collection=social.coves.feed.bookmark&manage=create"
	// What the issuer returns for savesScope: owner expanded, parameters reordered.
	savesNormalizedScope = "space:social.coves.feed.saves?action=create&action=delete&action=read&authority=" + savesOwnerDID + "&collection=social.coves.feed.bookmark&manage=create&skey=self"
	savesMobileVerifier  = "saves-mobile-verifier-0123456789-abcdefghijklmnopqrstuvwxyz"
)

// Coves' ordinary scopes, written out independently of cmd/server's oauthScopes().
var covesOrdinaryScopes = []string{
	"atproto",
	"blob:*/*",
	"repo:social.coves.community.postv2?action=create&action=update&action=delete",
	"repo:social.coves.community.post?action=create&action=update&action=delete",
	"repo:social.coves.community.comment?action=create&action=update&action=delete",
	"repo:social.coves.community.profile?action=create&action=update&action=delete",
	"repo:social.coves.community.subscription?action=create&action=update&action=delete",
	"repo:social.coves.actor.profile?action=create&action=update&action=delete",
	"repo:social.coves.feed.vote?action=create&action=delete",
	"repo:social.coves.actor.block?action=create&action=delete",
	"repo:social.coves.community.block?action=create&action=delete",
}

// fakeSavesStore stands in for the private store, with its fences and
// transitions applied under one lock; PostgreSQL behavior is T1's.
type fakeSavesStore struct {
	indigooauth.ClientAuthStore
	ordinary     indigooauth.ClientAuthStore
	mu           sync.Mutex
	marker       int64
	records      map[string]SavesAuthorization
	authRequests []string
	sessions     map[string]bool  // did|session -> live
	generations  map[string]int64 // owner|origin
	epochs       map[string]int64 // owner|origin|session
}

func newFakeSavesStore() *fakeSavesStore {
	return &fakeSavesStore{
		ClientAuthStore: indigooauth.NewMemStore(), records: map[string]SavesAuthorization{}, sessions: map[string]bool{},
		generations: map[string]int64{}, epochs: map[string]int64{},
	}
}

func (s *fakeSavesStore) fenceLocked(owner syntax.DID, origin, sessionID string) SavesFence {
	ownerKey, sessionKey := owner.String()+"|"+origin, owner.String()+"|"+origin+"|"+sessionID
	if s.generations[ownerKey] == 0 {
		s.generations[ownerKey] = 1
	}
	if s.epochs[sessionKey] == 0 {
		s.epochs[sessionKey] = 1
	}
	return SavesFence{Generation: s.generations[ownerKey], SessionEpoch: s.epochs[sessionKey], incarnation: "test"}
}

func (s *fakeSavesStore) verificationMarker(context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marker++
	return s.marker, nil
}

func (s *fakeSavesStore) lockDispatch(_ context.Context, did syntax.DID, session string) (SavesAuthorization, func(), error) {
	s.mu.Lock()
	if !s.sessions[did.String()+"|"+session] {
		s.mu.Unlock()
		return SavesAuthorization{}, nil, errSavesGrantGone
	}
	for _, a := range s.records {
		if a.OwnerDID == did && a.GrantSessionID == session && a.Phase == SavesPhaseActive {
			return a, s.mu.Unlock, nil
		}
	}
	s.mu.Unlock()
	return SavesAuthorization{}, nil, ErrSavesNotAuthorized
}

func (s *fakeSavesStore) SavesFence(_ context.Context, owner syntax.DID, origin, sessionID string) (SavesFence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fenceLocked(owner, origin, sessionID), nil
}

func (s *fakeSavesStore) fencedLocked(a SavesAuthorization) error {
	if fence := s.fenceLocked(a.OwnerDID, a.Origin, a.SessionID); fence.Generation != a.Generation || fence.SessionEpoch != a.SessionEpoch {
		return ErrSavesAuthorizationConflict
	}
	return nil
}

// retireLocked retires a record by metadata, clearing its private action
// data and removing its pending request and grant session.
func (s *fakeSavesStore) retireLocked(a SavesAuthorization) {
	a.currentLoss = a.Phase == SavesPhaseActive
	a.Action = ""
	a.Phase, a.Subject, a.ClientBinding, a.RedemptionHash = SavesPhaseRetired, "", "", ""
	s.records[a.State] = a
	ctx := context.Background()
	_ = s.DeleteAuthRequestInfo(ctx, a.State)
	for _, sessionID := range []string{a.State, a.GrantSessionID} {
		delete(s.sessions, a.OwnerDID.String()+"|"+sessionID)
		_ = s.ClientAuthStore.DeleteSession(ctx, a.OwnerDID, sessionID)
	}
}

func (s *fakeSavesStore) retireWhere(match func(SavesAuthorization) bool) {
	for _, a := range s.records {
		if a.Phase != SavesPhaseRetired && match(a) {
			s.retireLocked(a)
		}
	}
}

func (s *fakeSavesStore) revoke(owner syntax.DID, origin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fenceLocked(owner, origin, "")
	s.generations[owner.String()+"|"+origin]++
	s.retireWhere(func(a SavesAuthorization) bool { return a.OwnerDID == owner && a.Origin == origin })
}

func (s *fakeSavesStore) LogoutSession(ctx context.Context, owner syntax.DID, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ordinary.DeleteSession(ctx, owner, sessionID); err != nil {
		return err
	}
	for key := range s.epochs {
		if strings.HasPrefix(key, owner.String()+"|") && strings.HasSuffix(key, "|"+sessionID) {
			s.epochs[key]++
		}
	}
	s.retireWhere(func(a SavesAuthorization) bool { return a.OwnerDID == owner && a.SessionID == sessionID })
	return nil
}

func (s *fakeSavesStore) StageSavesCandidate(ctx context.Context, candidate SavesAuthorization, grant indigooauth.ClientSessionData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.records[candidate.State]
	if !ok {
		return ErrSavesAuthorizationNotFound
	}
	if current.Phase != SavesPhaseExchanging || !time.Now().Before(current.ExpiresAt) || s.fencedLocked(current) != nil ||
		grant.SessionID != candidate.GrantSessionID || s.sessions[grant.AccountDID.String()+"|"+grant.SessionID] {
		return ErrSavesAuthorizationConflict
	}
	s.sessions[grant.AccountDID.String()+"|"+grant.SessionID] = true
	if err := s.ClientAuthStore.SaveSession(ctx, grant); err != nil {
		return err
	}
	_ = s.DeleteAuthRequestInfo(ctx, candidate.State)
	candidate.CheckedAt = time.Now()
	s.records[candidate.State] = candidate
	return nil
}

func (s *fakeSavesStore) SaveAuthRequestInfo(ctx context.Context, info indigooauth.AuthRequestData) error {
	s.mu.Lock()
	s.authRequests = append(s.authRequests, info.State)
	s.mu.Unlock()
	return s.ClientAuthStore.SaveAuthRequestInfo(ctx, info)
}

// SaveSession only replaces a grant still held, as on refresh.
func (s *fakeSavesStore) SaveSession(ctx context.Context, data indigooauth.ClientSessionData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sessions[data.AccountDID.String()+"|"+data.SessionID] {
		return ErrSavesNotAuthorized
	}
	return s.ClientAuthStore.SaveSession(ctx, data)
}

func (s *fakeSavesStore) DeleteSession(ctx context.Context, did syntax.DID, sessionID string) error {
	s.mu.Lock()
	delete(s.sessions, did.String()+"|"+sessionID)
	s.mu.Unlock()
	return s.ClientAuthStore.DeleteSession(ctx, did, sessionID)
}

func (s *fakeSavesStore) SaveSavesStart(ctx context.Context, a SavesAuthorization, request indigooauth.AuthRequestData) error {
	if err := s.SaveAuthRequestInfo(ctx, request); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.records[a.State]; exists || s.fencedLocked(a) != nil {
		_ = s.DeleteAuthRequestInfo(ctx, a.State)
		return ErrSavesAuthorizationConflict
	}
	s.records[a.State] = a
	return nil
}

func (s *fakeSavesStore) GetSavesAuthorization(_ context.Context, state string) (*SavesAuthorization, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.records[state]
	if !ok {
		return nil, ErrSavesAuthorizationNotFound
	}
	return &a, nil
}

func (s *fakeSavesStore) UpdateSavesAuthorization(_ context.Context, from SavesPhase, a SavesAuthorization, allowActivation func() bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.records[a.State]
	if !ok {
		return ErrSavesAuthorizationNotFound
	}
	if current.Phase != from {
		return ErrSavesAuthorizationConflict
	}
	switch a.Phase {
	case SavesPhaseRetired:
		s.retireLocked(current)
		return nil
	case SavesPhaseExchanging, SavesPhaseActive:
		if !time.Now().Before(current.ExpiresAt) || s.fencedLocked(current) != nil {
			return ErrSavesAuthorizationConflict
		}
	}
	if a.Phase == SavesPhaseActive {
		if allowActivation == nil || !allowActivation() || !s.sessions[current.OwnerDID.String()+"|"+a.GrantSessionID] {
			return ErrSavesAuthorizationConflict
		}
		s.retireWhere(func(other SavesAuthorization) bool {
			return other.State != a.State && other.Phase == SavesPhaseActive && other.OwnerDID == current.OwnerDID &&
				other.Origin == current.Origin && other.SessionID == current.SessionID
		})
		a.Action = ""
		a.ClientBinding = ""
		a.CheckedAt = current.CheckedAt
	}
	s.records[a.State] = a
	return nil
}

func (s *fakeSavesStore) ListSavesAuthorizations(_ context.Context, owner syntax.DID) ([]SavesAuthorization, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []SavesAuthorization
	for _, a := range s.records {
		if a.OwnerDID == owner {
			a.currentLoss = a.currentLoss && s.fenceLocked(owner, a.Origin, a.SessionID).Generation == a.Generation
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *fakeSavesStore) SavesGrantChecks(ctx context.Context, origin string) ([]SavesAuthorization, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var checks []SavesAuthorization
	held := make(map[string]bool)
	for _, a := range s.records {
		if a.Phase == SavesPhaseActive || a.Phase == SavesPhaseCandidate {
			held[a.OwnerDID.String()+"|"+a.GrantSessionID] = true
		}
		if a.Phase == SavesPhaseActive && a.Origin == origin {
			checks = append(checks, a)
		}
	}
	for key := range s.sessions {
		if !held[key] {
			did, session, _ := strings.Cut(key, "|")
			delete(s.sessions, key)
			if err := s.ClientAuthStore.DeleteSession(ctx, syntax.DID(did), session); err != nil {
				return nil, err
			}
		}
	}
	return checks, nil
}

func (s *fakeSavesStore) beginSavesCheck(ctx context.Context, _ SavesAuthorization) (int64, error) {
	return s.verificationMarker(ctx)
}

func (s *fakeSavesStore) RecordSavesCheck(_ context.Context, state string, marker int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.records[state]
	if a.Phase != SavesPhaseActive {
		return ErrSavesNotAuthorized
	}
	a.CheckedAt = time.Now()
	a.FailedChecks++
	if marker > 0 {
		a.verification = marker
		a.FailedChecks = 0
	}
	s.records[state] = a
	return nil
}

func (s *fakeSavesStore) liveSessions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for key, live := range s.sessions {
		if live {
			out = append(out, key)
		}
	}
	return out
}

func (s *fakeSavesStore) phases() []SavesPhase {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []SavesPhase
	for _, a := range s.records {
		out = append(out, a.Phase)
	}
	return out
}

func (s *fakeSavesStore) lastState(t *testing.T) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotEmpty(t, s.authRequests, "the saves PAR must persist its pending request in the private store")
	return s.authRequests[len(s.authRequests)-1]
}

// savesOrdinaryStore records what reaches the ordinary OAuth store.
type savesOrdinaryStore struct {
	*webFlowRecordingStore
	sessionSaves int
	// pending serializes the recording store's unlocked state list, so
	// ordinary PARs may overlap.
	pending sync.Mutex
}

func (s *savesOrdinaryStore) SaveAuthRequestInfo(ctx context.Context, data indigooauth.AuthRequestData) error {
	s.pending.Lock()
	defer s.pending.Unlock()
	return s.webFlowRecordingStore.SaveAuthRequestInfo(ctx, data)
}

// Indigo's memory store returns an untyped error only for missing sessions.
func (s *savesOrdinaryStore) GetSession(ctx context.Context, did syntax.DID, id string) (*indigooauth.ClientSessionData, error) {
	data, err := s.webFlowRecordingStore.GetSession(ctx, did, id)
	if err != nil {
		return nil, ErrSessionNotFound
	}
	return data, nil
}

func (s *savesOrdinaryStore) SaveSession(ctx context.Context, data indigooauth.ClientSessionData) error {
	s.mu.Lock()
	s.sessionSaves++
	s.mu.Unlock()
	return s.webFlowRecordingStore.SaveSession(ctx, data)
}

type savesSideEffects struct {
	mu               sync.Mutex
	indexed, profile int
}

func (e *savesSideEffects) IndexAuthenticatedUser(context.Context, string, string, string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.indexed++
	return nil
}

// savesFixture is one TLS provider, a named HTTPS client (no localhost client
// ID), an ordinary store and a private saves store.
type savesFixture struct {
	t             *testing.T
	server        *httptest.Server
	Directory     *identity.MockDirectory
	Ordinary      *savesOrdinaryStore
	Private       *fakeSavesStore
	Effects       *savesSideEffects
	Client        *OAuthClient
	Handler       *OAuthHandler
	mu            sync.Mutex
	parScopes     [][]string
	parHints      []string
	parState      string
	rejectScope   string
	verifier      string
	tokenRequests int
	TokenScope    string
	TokenSub      string
	tokenFields   string
}

type savesHandlerOptions struct {
	publicURL string
	version   string
	disabled  bool
	nilStore  bool
}

func newSavesFixture(t *testing.T, opts ...func(*savesHandlerOptions)) *savesFixture {
	t.Helper()
	f := &savesFixture{
		t: t, Directory: identity.NewMockDirectory(), Private: newFakeSavesStore(), Effects: &savesSideEffects{},
		TokenScope: "atproto " + savesNormalizedScope, TokenSub: savesOwnerDID,
		tokenFields: `"access_token":"saves-fixture-access","refresh_token":"saves-fixture-refresh",`,
	}
	f.Ordinary = &savesOrdinaryStore{webFlowRecordingStore: &webFlowRecordingStore{fakeMobileAuthStore: newFakeMobileAuthStore(), bindings: make(map[string]WebOAuthData)}}
	f.Private.ordinary = f.Ordinary
	for _, did := range []struct{ did, handle string }{{savesOwnerDID, savesOwnerHandle}, {savesModeratorDID, "moderator.example.invalid"}} {
		f.Directory.Insert(identity.Identity{
			DID: syntax.DID(did.did), Handle: syntax.Handle(did.handle),
			Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: "https://example.com"}},
		})
	}
	server, _ := newOAuthFlowServer(t)
	original := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"https://example.com","authorization_servers":["https://example.com"]}`))
		case "/par":
			require.NoError(t, r.ParseForm())
			f.mu.Lock()
			f.parScopes = append(f.parScopes, strings.Fields(r.Form.Get("scope")))
			f.parHints = append(f.parHints, r.Form.Get("login_hint"))
			f.parState = r.Form.Get("state")
			// Let an erroneous third attempt return rather than hanging a
			// fallback test; the observed PAR sequence will fail the contract.
			reject := len(f.parScopes) <= 2 && f.rejectScope != "" && strings.Contains(r.Form.Get("scope"), f.rejectScope)
			f.mu.Unlock()
			if reject {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
				return
			}
			original.ServeHTTP(w, r)
		case "/token":
			f.mu.Lock()
			if verifier := r.FormValue("code_verifier"); verifier != "" {
				f.verifier = verifier
			}
			f.tokenRequests++
			scope, sub, fields := f.TokenScope, f.TokenSub, f.tokenFields
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{%s"token_type":"DPoP","expires_in":3600,"scope":%q,"sub":%q}`, fields, scope, sub)
		default:
			original.ServeHTTP(w, r)
		}
	})
	f.server = server
	f.Client, f.Handler = f.newHandler(opts...)
	return f
}

// newHandler builds another client and handler over the same provider and
// stores (a restart, another instance or a different consent version).
func (f *savesFixture) newHandler(opts ...func(*savesHandlerOptions)) (*OAuthClient, *OAuthHandler) {
	t := f.t
	t.Helper()
	options := savesHandlerOptions{publicURL: savesOrigin, version: savesVersion}
	for _, opt := range opts {
		opt(&options)
	}
	config := guardTestConfig("https://plc.example.invalid", true)
	config.PublicURL = options.publicURL
	config.Scopes = append([]string(nil), covesOrdinaryScopes...)
	wrapped := NewMobileAwareStoreWrapper(f.Ordinary)
	client, err := NewOAuthClient(config, wrapped, resolvesTo(t, "127.0.0.1")) // coves:allow-host-literal: in-process TLS fixture
	require.NoError(t, err)
	routeGuardedClientToTLSServer(t, client.ClientApp.Resolver.Client, f.server)
	routeGuardedClientToTLSServer(t, client.ClientApp.Client, f.server)
	client.ClientApp.Dir = f.Directory
	handlerOptions := []OAuthHandlerOption{WithUserIndexer(f.Effects), WithProfileRecordEnsurer(func(context.Context, string, string) {
		f.Effects.mu.Lock()
		f.Effects.profile++
		f.Effects.mu.Unlock()
	})}
	if !options.disabled {
		saves := SavesAuthorizationConfig{Scopes: []string{"atproto", savesScope}, ConsentVersion: options.version, Store: f.Private}
		if options.nilStore {
			saves.Store = nil
		}
		handlerOptions = append(handlerOptions, WithSavesAuthorization(saves))
	}
	return client, NewOAuthHandler(client, wrapped, handlerOptions...)
}

func withPublicURL(u string) func(*savesHandlerOptions) {
	return func(o *savesHandlerOptions) { o.publicURL = u }
}

func (f *savesFixture) PARs() ([][]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.parScopes...), append([]string(nil), f.parHints...)
}

func (f *savesFixture) TokenRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenRequests
}

// savesCaller is one authenticated client of the ordinary session.
type savesCaller struct {
	DID       syntax.DID
	SessionID string
	Token     string
	Cookie    bool   // web: cookie session, Origin
	Origin    string // web only; defaults to savesOrigin
}

// Session seeds an ordinary signed-in session and returns its caller.
func (f *savesFixture) Session(did, sessionID string, web bool) *savesCaller {
	f.t.Helper()
	require.NoError(f.t, f.Ordinary.ClientAuthStore.SaveSession(context.Background(), indigooauth.ClientSessionData{
		AccountDID: syntax.DID(did), SessionID: sessionID, HostURL: "https://example.com", AuthServerURL: "https://example.com",
		AuthServerTokenEndpoint: "https://example.com/token", Scopes: append([]string(nil), covesOrdinaryScopes...),
	}))
	token, err := f.Client.SealSession(did, sessionID, time.Hour)
	require.NoError(f.t, err)
	return &savesCaller{DID: syntax.DID(did), SessionID: sessionID, Token: token, Cookie: web, Origin: savesOrigin}
}

func (c *savesCaller) apply(r *http.Request) {
	if !c.Cookie {
		r.Header.Set("Authorization", "Bearer "+c.Token)
		return
	}
	r.AddCookie(&http.Cookie{Name: "coves_session", Value: c.Token})
	if c.Origin != "" {
		r.Header.Set("Origin", c.Origin)
	}
}

type historicalStore interface {
	SavesAuthorizationStore
	SavesFence(ctx context.Context, owner syntax.DID, origin, sessionID string) (SavesFence, error)
}

// Legacy grants have independently encrypted credentials and stable caller IDs.
// Exercise their lifecycle at the store boundary, never via a second OAuth flow.
// Ordinary login tests use beginLogin and the provider instead.
func historicalPending(t *testing.T, store historicalStore, caller *savesCaller) SavesAuthorization {
	t.Helper()
	fence, err := store.SavesFence(t.Context(), caller.DID, savesOrigin, caller.SessionID)
	require.NoError(t, err)
	a := SavesAuthorization{
		State: rand.Text(), Phase: SavesPhasePending, OwnerDID: caller.DID, SessionID: caller.SessionID,
		Origin: savesOrigin, Purpose: SavesPurpose, ConsentVersion: savesVersion,
		Generation: fence.Generation, SessionEpoch: fence.SessionEpoch, incarnation: fence.incarnation,
		Action: SavesActionSave, Subject: savesSubject, ClientBinding: "historical",
		// Match the ordinary fixture session so active peers outlive broker cooldown.
		ConsentedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, store.SaveSavesStart(t.Context(), a, indigooauth.AuthRequestData{State: a.State, AccountDID: &a.OwnerDID}))
	return a
}

func historicalCandidate(t *testing.T, store historicalStore, caller *savesCaller, access string) SavesAuthorization {
	t.Helper()
	ctx := t.Context()
	a := historicalPending(t, store, caller)
	a.Phase = SavesPhaseExchanging
	require.NoError(t, store.UpdateSavesAuthorization(ctx, SavesPhasePending, a, nil))
	key, err := atcrypto.GeneratePrivateKeyP256()
	require.NoError(t, err)
	a.Phase, a.GrantSessionID, a.RedemptionHash = SavesPhaseCandidate, a.State, rand.Text()
	a.verification, err = store.verificationMarker(ctx)
	require.NoError(t, err)
	require.NoError(t, store.StageSavesCandidate(ctx, a, indigooauth.ClientSessionData{
		AccountDID: caller.DID, SessionID: a.State, HostURL: "https://example.com", AuthServerURL: "https://example.com",
		AuthServerTokenEndpoint: "https://example.com/token", DPoPPrivateKeyMultibase: key.Multibase(),
		AccessToken: access, RefreshToken: "saves-fixture-refresh",
		Scopes: []string{"atproto", strings.ReplaceAll(savesNormalizedScope, savesOwnerDID, caller.DID.String())},
	}))
	return a
}

func activateHistorical(ctx context.Context, h *OAuthHandler, a SavesAuthorization) error {
	a.Phase, a.RedemptionHash, a.Subject, a.ClientBinding = SavesPhaseActive, "", "", ""
	return h.saves.store.UpdateSavesAuthorization(ctx, SavesPhaseCandidate, a, func() bool {
		_, eligible := h.loginOffer(ctx, a.OwnerDID.String())
		return eligible
	})
}

type savesDisclosure struct {
	Purpose        string `json:"purpose"`
	ConsentVersion string `json:"consent_version"`
	Instance       string `json:"instance"`
	Account        string `json:"account"`
	RetentionURL   string `json:"retention_url"`
}

func (f *savesFixture) serve(h *OAuthHandler, handle func(*OAuthHandler, http.ResponseWriter, *http.Request), method, target string, caller *savesCaller, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var request *http.Request
	if body == nil {
		request = httptest.NewRequest(method, target, nil)
	} else {
		encoded, err := json.Marshal(body)
		require.NoError(f.t, err)
		request = httptest.NewRequest(method, target, strings.NewReader(string(encoded)))
		request.Header.Set("Content-Type", "application/json")
	}
	if caller != nil {
		caller.apply(request)
	}
	response := httptest.NewRecorder()
	handle(h, response, request)
	return response
}

func (f *savesFixture) Disclosure(caller *savesCaller) (*httptest.ResponseRecorder, savesDisclosure) {
	f.t.Helper()
	response := f.serve(f.Handler, (*OAuthHandler).HandleAuthorizationDisclosure, http.MethodGet, "/oauth/authorize?purpose=saves", caller, nil)
	var disclosure savesDisclosure
	if response.Code == http.StatusOK && response.Body.Len() > 0 {
		require.NoError(f.t, json.Unmarshal(response.Body.Bytes(), &disclosure), response.Body.String())
	}
	return response, disclosure
}

func (f *savesFixture) Callback(h *OAuthHandler, state string, query url.Values, cookies []*http.Cookie) *httptest.ResponseRecorder {
	f.t.Helper()
	if query == nil {
		query = url.Values{"code": {"fixture-code"}, "iss": {"https://example.com"}}
	}
	query.Set("state", state)
	request := httptest.NewRequest(http.MethodGet, "/oauth/callback?"+query.Encode(), nil)
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	h.HandleCallback(response, request)
	return response
}

// signInUsable reports whether the caller's ordinary session still authenticates.
func (f *savesFixture) signInUsable(caller *savesCaller) bool {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Authorization", "Bearer "+caller.Token)
	session, err := f.Handler.GetSessionFromRequest(request)
	return err == nil && session != nil && session.SessionID == caller.SessionID
}
