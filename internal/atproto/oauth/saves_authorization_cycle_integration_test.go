//go:build integration

package oauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiscoveryConsentWake(t *testing.T) {
	require.Nil(t, (&OAuthHandler{}).SavesDiscoveryWake())
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	in := newSavesCycleInstance(t, f, testkit.DB(t))
	wake := in.Handler.SavesDiscoveryWake()
	p := in.beginLogin(t, false)
	require.Empty(t, wake)
	web := in.finishWeb(t, p)
	require.Len(t, wake, 1)
	require.Equal(t, http.StatusOK, in.post(web, (*OAuthHandler).HandleLogout, "/oauth/logout", nil).Code)
	in.noEnrollment(t, web.SessionID)
	require.Zero(t, savesLifecycleCount(t, in.Private.db, `SELECT count(*) FROM saves_login_sessions`))
}

func TestSavesLoginCallbackRejection(t *testing.T) {
	for _, mode := range []string{"unbound", "wrong browser", "expired", "provider denial", "changed owner"} {
		t.Run(mode, func(t *testing.T) {
			f := newSavesFixture(t)
			f.TokenScope = loginBase + " " + savesNormalizedScope
			in := newSavesCycleInstance(t, f, testkit.DB(t))
			old := in.session(t, savesOwnerDID, "ordinary")
			p := in.beginLogin(t, false)
			var query url.Values
			exchanges := 0
			switch mode {
			case "unbound":
				p.cookies = nil
			case "wrong browser":
				p.cookies = in.beginLogin(t, false).cookies
			case "expired":
				_, err := in.Private.db.Exec(`UPDATE oauth_requests SET web_expires_at=now()`)
				require.NoError(t, err)
			case "provider denial":
				query = url.Values{"error": {"access_denied"}, "error_description": {diagnosticPrivateMarker}}
			case "changed owner":
				f.mu.Lock()
				f.TokenSub = savesModeratorDID
				f.mu.Unlock()
				exchanges = 1
			}
			logs := captureOAuthDiagnostics(t, true)
			response := f.Callback(in.Handler, p.state, query, p.cookies)
			require.Equal(t, exchanges, f.TokenRequests())
			require.Contains(t, response.Header().Get("Location"), "/login?error=")
			require.NotContains(t, response.Header().Get("Location")+response.Body.String(), diagnosticPrivateMarker)
			assertNoLoginSideEffects(t, f, response)
			in.ordinaryLogin(t, old)
			in.noEnrollment(t, old.SessionID)
			require.Zero(t, savesLifecycleCount(t, in.Private.db, `SELECT count(*) FROM saves_authorizations`))
			assertNoPrivateDiagnostics(t, logs, p.state, old.Token, "saves-fixture-access", "saves-fixture-refresh")
		})
	}
}

func TestPrivateSavesIncompleteCredentialsCannotReplaceGrant(t *testing.T) {
	for name, fields := range map[string]string{
		"missing both":    "",
		"blank access":    `"access_token":"  ","refresh_token":"renew",`,
		"missing refresh": `"access_token":"access",`,
		"blank refresh":   `"access_token":"access","refresh_token":"  ",`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newSavesFixture(t)
			f.TokenScope = loginBase + " " + savesNormalizedScope
			in := newSavesCycleInstance(t, f, testkit.DB(t))
			web := in.finishWeb(t, in.beginLogin(t, false))
			before := discoveryDue(t, in)
			require.Len(t, before, 1)
			f.mu.Lock()
			f.tokenFields = fields
			f.mu.Unlock()
			p := in.beginLogin(t, false)
			f.Callback(in.Handler, p.state, nil, p.cookies)
			require.Equal(t, 2, f.TokenRequests())
			require.Equal(t, before, discoveryDue(t, in))
			require.Equal(t, map[SavesPhase]int{SavesPhaseActive: 1}, savesCycleLivePhases(t, in, savesOwnerDID, ""))
			require.NoError(t, in.Handler.CheckSavesPermission(t.Context(), web.DID, web.SessionID))
		})
	}
}

func TestSavesAuthorizationCycleCompetingCallbacksAndRedemptionsActivateOnce(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	provider := installSavesCycleProvider(t, f)
	first, second := newSavesCycleInstance(t, f, db), newSavesCycleInstance(t, f, db)
	web := first.beginLogin(t, false)
	release := holdSavesLifecycleRow(t, db, `SELECT 1 FROM oauth_requests WHERE state=$1 FOR UPDATE`, web.state)
	var a, b *httptest.ResponseRecorder
	savesCycleTogether(func(done <-chan struct{}) { awaitSavesLockWaiters(t, db, 2, done); release() },
		func() { a = f.Callback(first.Handler, web.state, nil, web.cookies) },
		func() { b = f.Callback(second.Handler, web.state, nil, web.cookies) })
	require.Equal(t, 1, provider.codeExchanges())
	require.NotEqual(t, a.Header().Get("Location") == "/saved", b.Header().Get("Location") == "/saved")
	require.Equal(t, 1, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_authorizations WHERE phase='active'`))

	logs := captureOAuthDiagnostics(t, true)
	phone := second.beginLogin(t, true)
	code := renderedDeepLink(t, f.Callback(second.Handler, phone.state, nil, phone.cookies)).Query().Get("code")
	require.NotEmpty(t, code)
	release = holdSavesLifecycleRow(t, db, `SELECT 1 FROM oauth_mobile_codes FOR UPDATE`)
	body := tokenBody(code, savesMobileVerifier)
	savesCycleTogether(func(done <-chan struct{}) { awaitSavesLockWaiters(t, db, 2, done); release() },
		func() { a = postMobileToken(first.Handler, "application/json", body) },
		func() { b = postMobileToken(second.Handler, "application/json", body) })
	require.ElementsMatch(t, []int{http.StatusOK, http.StatusBadRequest}, []int{a.Code, b.Code})
	require.Equal(t, map[SavesPhase]int{SavesPhaseActive: 2}, savesCycleLivePhases(t, first, savesOwnerDID, ""))
	assertNoPrivateDiagnostics(t, logs, phone.state, code, savesMobileVerifier, s256(savesMobileVerifier), "saves-fixture-access", "saves-fixture-refresh")
}

func TestSavesAuthorizationCycleDisconnectAgainstActivation(t *testing.T) {
	for _, timing := range []string{"before", "during"} {
		t.Run(timing, func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			first, second := newSavesCycleInstance(t, f, db), newSavesCycleInstance(t, f, db)
			caller := first.session(t, savesOwnerDID, "ordinary-web")
			candidate := historicalCandidate(t, first.Private, caller, "staged")
			var withdrawalErr error
			if timing == "during" {
				release := holdSavesAuthorizationRow(t, db, candidate.State)
				activated := make(chan error, 1)
				go func() { activated <- activateHistorical(t.Context(), first.Handler, candidate) }()
				require.True(t, awaitSavesLockWaiters(t, db, 1, nil))
				savesCycleTogether(func(done <-chan struct{}) {
					require.True(t, awaitSavesLockWaiters(t, db, 2, done))
					release()
				}, func() { withdrawalErr = withdrawalConfirm(t.Context(), second) })
				if err := <-activated; err != nil {
					require.ErrorIs(t, err, ErrSavesAuthorizationConflict)
				}
			} else {
				withdrawalErr = withdrawalConfirm(t.Context(), second)
				require.Error(t, activateHistorical(t.Context(), first.Handler, candidate))
			}
			require.NoError(t, withdrawalErr)
			require.Equal(t, SavesPhaseRetired, savesStoreRead(t, first.Private, candidate.State).Phase)
			require.Empty(t, savesCycleLivePhases(t, first, savesOwnerDID, ""))
			require.False(t, savesCycleGrantStored(t, first, caller.DID, candidate.GrantSessionID))
			first.noEnrollment(t, caller.SessionID)
		})
	}
}

// Logout, alone or as an account switch in the same browser, while a refresh
// of that session's grant is in flight on another instance and a start is
// pending: the logged-out grant and pending action are retired, the late
// refresh and provider completion restore neither, and another same-owner
// session's grant keeps working.
func TestSavesAuthorizationCycleLogoutOrSwitchRetiresOnlyThatSessionGrant(t *testing.T) {
	for _, tc := range []struct {
		name     string
		switchTo string
	}{
		{"logout", ""},
		{"account switch", savesModeratorDID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			db := testkit.DB(t)
			f := newSavesFixture(t)
			provider := installSavesCycleProvider(t, f)
			first, second := newSavesCycleInstance(t, f, db), newSavesCycleInstance(t, f, db)
			owner := syntax.DID(savesOwnerDID)
			web := first.session(t, savesOwnerDID, "ordinary-web")
			peer := first.session(t, savesOwnerDID, "ordinary-laptop")
			webGrant := first.grant(t, web)
			peerGrant := first.grant(t, peer)
			pending := historicalPending(t, first.Private, web)
			stale, err := first.Private.GetSession(ctx, owner, webGrant)
			require.NoError(t, err)

			held := provider.holdNextRefresh()
			refreshed := make(chan error, 1)
			go func() { refreshed <- savesCycleResourceCall(ctx, second, owner, webGrant) }()
			provider.awaitHeldRefresh(t)
			var logout *httptest.ResponseRecorder
			loggedOut := make(chan struct{})
			go func() { logout = first.post(web, (*OAuthHandler).HandleLogout, "/oauth/logout", nil); close(loggedOut) }()
			coordinated := awaitSavesLockWaiters(t, db, 1, loggedOut)
			if coordinated {
				provider.releaseRefresh()
			}
			<-loggedOut
			provider.releaseRefresh()
			refreshErr := <-refreshed
			require.Equal(t, http.StatusOK, logout.Code, logout.Body.String())
			if !coordinated {
				assert.Error(t, refreshErr, "a refresh completing after logout must not authorize its resource call")
				assert.NotContains(t, provider.resourceCalls(), held, "the logged-out grant's refreshed token reaches no resource")
			}

			current := web
			if tc.switchTo != "" {
				current = first.session(t, tc.switchTo, "ordinary-web-switched")
			}
			second.rejectHistoricalCallback(t, pending.State)

			for _, instance := range []*savesCycleInstance{first, second} {
				assert.ErrorIs(t, instance.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesNotAuthorized)
				assert.NoError(t, instance.Handler.CheckSavesPermission(ctx, peer.DID, peer.SessionID), "another same-owner grant stays usable")
			}
			assert.Empty(t, savesCycleLivePhases(t, first, savesOwnerDID, web.SessionID), "logout retires the session's grant and pending action")
			assert.False(t, savesCycleGrantStored(t, first, owner, webGrant), "the logged-out grant session is removed")
			assertSavesCycleStaleGrantGone(t, second, provider, *stale)
			assert.Equal(t, map[SavesPhase]int{SavesPhaseActive: 1}, savesCycleLivePhases(t, first, savesOwnerDID, peer.SessionID))
			assert.NoError(t, savesCycleResourceCall(ctx, first, owner, peerGrant), "the peer grant still refreshes and authorizes its resource call")
			if tc.switchTo != "" {
				assert.ErrorIs(t, first.Handler.CheckSavesPermission(ctx, current.DID, current.SessionID), ErrSavesNotAuthorized)
				assert.Empty(t, savesCycleLivePhases(t, first, tc.switchTo, ""), "the switched-to account inherits nothing")
			}
		})
	}
}

// Confirmed revocation while a grant refresh is in flight. Every local
// session loses access; after that session reconnects, the stale refresh and
// a stale provider completion neither restore the old grant nor touch the new
// generation.
func TestSavesAuthorizationCycleExpiredOwnerDisconnectFencesStaleCompletions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := testkit.DB(t)
	f := newSavesFixture(t)
	provider := installSavesCycleProvider(t, f)
	first, second := newSavesCycleInstance(t, f, db), newSavesCycleInstance(t, f, db)
	owner := syntax.DID(savesOwnerDID)
	web := first.session(t, savesOwnerDID, "ordinary-web")
	phone := first.session(t, savesOwnerDID, "ordinary-phone")
	webGrant := first.grant(t, web)
	phoneGrant := first.grant(t, phone)
	oldGeneration := savesCycleGrantRecord(t, first, owner, webGrant).Generation
	pending := historicalPending(t, first.Private, web)
	stale, err := first.Private.GetSession(ctx, owner, webGrant)
	require.NoError(t, err)

	provider.rejectNextRefresh()
	require.ErrorIs(t, savesCycleResourceCall(ctx, first, owner, phoneGrant), ErrRefreshRejected, "the phone's grant has expired at the provider")
	require.ErrorIs(t, first.Handler.CheckSavesPermission(ctx, phone.DID, phone.SessionID), ErrSavesNotAuthorized)

	held := provider.holdNextRefresh()
	refreshed := make(chan error, 1)
	go func() { refreshed <- savesCycleResourceCall(ctx, second, owner, webGrant) }()
	provider.awaitHeldRefresh(t)
	var disconnect error
	disconnected := make(chan struct{})
	go func() {
		disconnect = withdrawalConfirm(ctx, second)
		close(disconnected)
	}()
	coordinated := awaitSavesLockWaiters(t, db, 1, disconnected)
	if coordinated {
		provider.releaseRefresh()
	}
	<-disconnected
	require.NoError(t, disconnect, "confirmed loss withdraws access even after a grant expired")
	for _, instance := range []*savesCycleInstance{first, second} {
		for _, caller := range []*savesCaller{web, phone} {
			assert.ErrorIs(t, instance.Handler.CheckSavesPermission(ctx, caller.DID, caller.SessionID), ErrSavesNotAuthorized, "disconnect fences %s", caller.SessionID)
		}
	}
	assert.Empty(t, savesCycleLivePhases(t, first, savesOwnerDID, ""), "disconnect retires every local authorization")

	fresh := first.grant(t, web)
	provider.releaseRefresh()
	refreshErr := <-refreshed
	if !coordinated {
		assert.Error(t, refreshErr, "a refresh completing after disconnect and reconnect must not authorize its resource call")
		assert.NotContains(t, provider.resourceCalls(), held, "the disconnected grant's refreshed token reaches no resource")
	}
	second.rejectHistoricalCallback(t, pending.State)
	assertSavesCycleStaleGrantGone(t, second, provider, *stale)

	freshRecord := savesCycleGrantRecord(t, first, owner, fresh)
	assert.Greater(t, freshRecord.Generation, oldGeneration, "reconnecting starts a new generation")
	assert.Equal(t, map[SavesPhase]int{SavesPhaseActive: 1}, savesCycleLivePhases(t, first, savesOwnerDID, ""), "only the new generation is live")
	for _, instance := range []*savesCycleInstance{first, second} {
		assert.NoError(t, instance.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), "the new generation is unaffected by stale completions")
		assert.ErrorIs(t, instance.Handler.CheckSavesPermission(ctx, phone.DID, phone.SessionID), ErrSavesNotAuthorized)
	}
	assert.NoError(t, savesCycleResourceCall(ctx, first, owner, fresh), "the new grant is usable")
}

// savesCycleInstance is one AppView process: its own request and
// coordination pools over the shared test database, its own client and
// handler, the coordinated ordinary store and the PostgreSQL saves store.
type savesCycleInstance struct {
	f        *savesFixture
	Client   *OAuthClient
	Handler  *OAuthHandler
	Ordinary *PostgresOAuthStore
	Private  *PostgresSavesAuthorizationStore
}

func newSavesCycleInstance(t *testing.T, f *savesFixture, db *sql.DB) *savesCycleInstance {
	t.Helper()
	var name string
	require.NoError(t, db.QueryRow("SELECT current_database()").Scan(&name))
	open := func(connections int) *sql.DB {
		pool, err := sql.Open("postgres", testkit.Endpoints().Postgres.URL(name))
		require.NoError(t, err)
		pool.SetMaxOpenConns(connections)
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	request := open(8)
	ordinary, ok := NewCoordinatedPostgresOAuthStore(request, open(3), 0).(*PostgresOAuthStore)
	require.True(t, ok)
	private := NewPostgresSavesAuthorizationStore(request, credentialciphertest.Fixed())
	wrapped := NewMobileAwareStoreWrapper(ordinary)
	config := guardTestConfig("https://plc.example.invalid", true)
	config.PublicURL = savesOrigin
	config.Scopes = slices.Clone(covesOrdinaryScopes)
	client, err := NewOAuthClient(config, wrapped, resolvesTo(t, "127.0.0.1")) // coves:allow-host-literal: in-process TLS fixture
	require.NoError(t, err)
	routeGuardedClientToTLSServer(t, client.ClientApp.Resolver.Client, f.server)
	routeGuardedClientToTLSServer(t, client.ClientApp.Client, f.server)
	client.ClientApp.Dir = f.Directory
	handler := NewOAuthHandler(client, wrapped, WithUserIndexer(f.Effects), WithSavesAuthorization(SavesAuthorizationConfig{
		PilotFile: fixturePilot(t),
		Scopes:    []string{"atproto", savesScope}, ConsentVersion: savesVersion, Store: private,
	}))
	return &savesCycleInstance{f: f, Client: client, Handler: handler, Ordinary: ordinary, Private: private}
}

// session signs in an ordinary web session.
func (in *savesCycleInstance) session(t *testing.T, did, sessionID string) *savesCaller {
	t.Helper()
	key, err := atcrypto.GeneratePrivateKeyP256()
	require.NoError(t, err)
	require.NoError(t, in.Ordinary.SaveSession(context.Background(), indigooauth.ClientSessionData{
		AccountDID: syntax.DID(did), SessionID: sessionID, HostURL: "https://example.com", AuthServerURL: "https://example.com",
		AuthServerTokenEndpoint: "https://example.com/token", Scopes: slices.Clone(covesOrdinaryScopes),
		AccessToken: "ordinary-access-" + sessionID, RefreshToken: "ordinary-refresh-" + sessionID, DPoPPrivateKeyMultibase: key.Multibase(),
	}))
	token, err := in.Client.SealSession(did, sessionID, time.Hour)
	require.NoError(t, err)
	caller := &savesCaller{DID: syntax.DID(did), SessionID: sessionID, Token: token, Cookie: true, Origin: savesOrigin}
	return caller
}

func (in *savesCycleInstance) post(caller *savesCaller, handle func(*OAuthHandler, http.ResponseWriter, *http.Request), path string, body any) *httptest.ResponseRecorder {
	return in.f.serve(in.Handler, handle, http.MethodPost, path, caller, body)
}

func (in *savesCycleInstance) rejectHistoricalCallback(t *testing.T, state string) {
	t.Helper()
	before := in.f.TokenRequests()
	response := in.f.Callback(in.Handler, state, nil, nil)
	require.Equal(t, before, in.f.TokenRequests())
	require.NotContains(t, response.Header().Get("Location"), "code=")
	require.NotContains(t, response.Body.String(), "code=")
	for _, cookie := range response.Result().Cookies() {
		require.NotEqual(t, "coves_session", cookie.Name)
	}
}

func (in *savesCycleInstance) grant(t *testing.T, caller *savesCaller) string {
	t.Helper()
	store, ok := in.Handler.saves.store.(historicalStore)
	require.True(t, ok)
	a := historicalCandidate(t, store, caller, "saves-fixture-access")
	require.NoError(t, activateHistorical(t.Context(), in.Handler, a))
	require.Equal(t, SavesPhaseActive, savesStoreRead(t, in.Private, a.State).Phase)
	return a.GrantSessionID
}

func savesCycleGrantRecord(t *testing.T, in *savesCycleInstance, did syntax.DID, grantSessionID string) SavesAuthorization {
	t.Helper()
	records, err := in.Private.ListSavesAuthorizations(context.Background(), did)
	require.NoError(t, err)
	for _, record := range records {
		if record.GrantSessionID == grantSessionID {
			return record
		}
	}
	t.Fatalf("no authorization holds grant %q", grantSessionID)
	return SavesAuthorization{}
}

// savesCycleLivePhases counts the owner's non-retired authorizations, for one
// ordinary session or (sessionID "") all of them.
func savesCycleLivePhases(t *testing.T, in *savesCycleInstance, did, sessionID string) map[SavesPhase]int {
	t.Helper()
	records, err := in.Private.ListSavesAuthorizations(context.Background(), syntax.DID(did))
	require.NoError(t, err)
	phases := map[SavesPhase]int{}
	for _, record := range records {
		if record.Phase != SavesPhaseRetired && (sessionID == "" || record.SessionID == sessionID) {
			phases[record.Phase]++
		}
	}
	return phases
}

func savesCycleGrantStored(t *testing.T, in *savesCycleInstance, did syntax.DID, grantSessionID string) bool {
	t.Helper()
	_, err := in.Private.GetSession(context.Background(), did, grantSessionID)
	if errors.Is(err, ErrSessionNotFound) {
		return false
	}
	require.NoError(t, err)
	return true
}

// savesCycleResourceCall refreshes a grant and then calls a saves resource
// with it, as a sync job would.
func savesCycleResourceCall(ctx context.Context, in *savesCycleInstance, did syntax.DID, grantSessionID string) error {
	return RunSessionOperation(ctx, in.Handler.savesClientApp(in.Private), did, grantSessionID, func(session *indigooauth.ClientSession) error {
		if _, err := session.RefreshTokens(ctx); err != nil {
			return err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, session.Data.HostURL+"/xrpc/com.atproto.space.listRecords", nil)
		if err != nil {
			return err
		}
		response, err := session.DoWithAuth(session.Client, request, syntax.NSID("com.atproto.space.listRecords"))
		if err != nil {
			return err
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("saves resource answered HTTP %d", response.StatusCode)
		}
		return nil
	})
}

// assertSavesCycleStaleGrantGone replays a late completion that saves the
// retired grant's pre-retirement credentials, then checks the grant neither
// reappears nor authorizes another resource call.
func assertSavesCycleStaleGrantGone(t *testing.T, in *savesCycleInstance, provider *savesCycleProvider, stale indigooauth.ClientSessionData) {
	t.Helper()
	ctx := context.Background()
	_ = in.Private.SaveSession(ctx, stale) // a late writer; refusing it is allowed
	assert.False(t, savesCycleGrantStored(t, in, stale.AccountDID, stale.SessionID), "a retired grant must not reappear after a late save")
	before := len(provider.resourceCalls())
	assert.Error(t, savesCycleResourceCall(ctx, in, stale.AccountDID, stale.SessionID), "a retired grant must not run another operation")
	assert.Len(t, provider.resourceCalls(), before, "a retired grant must not reach a saves resource")
}

// savesCycleProvider extends the fixture provider: it counts authorization
// code exchanges, can hold or reject one refresh, answers
// each refresh with a numbered access token, and records which tokens reach
// the saves resource.
type savesCycleProvider struct {
	mu            sync.Mutex
	codeArrivals  int
	refreshes     int
	refreshHold   int
	refreshReject int
	// Combined-login tests use a single rotating family; legacy fixtures
	// can serve multiple independent incremental grants.
	combinedScope  string
	narrowAt       int
	refreshHeld    chan struct{}
	refreshRelease chan struct{}
	releaseOnce    sync.Once
	resources      []string
}

func installSavesCycleProvider(t *testing.T, f *savesFixture) *savesCycleProvider {
	t.Helper()
	p := &savesCycleProvider{
		refreshHeld: make(chan struct{}), refreshRelease: make(chan struct{}),
	}
	t.Cleanup(p.releaseRefresh)
	inner := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err == nil && r.PostForm.Get("grant_type") == "refresh_token" {
				p.refresh(w, r.PostForm.Get("refresh_token"))
				return
			}
			p.mu.Lock()
			p.codeArrivals++
			p.mu.Unlock()
		case "/xrpc/com.atproto.space.listRecords":
			p.mu.Lock()
			p.resources = append(p.resources, r.Header.Get("Authorization"))
			p.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"records":[]}`))
			return
		}
		inner.ServeHTTP(w, r)
	})
	return p
}

func (p *savesCycleProvider) refresh(w http.ResponseWriter, token string) {
	p.mu.Lock()
	p.refreshes++
	n := p.refreshes
	hold, reject := n == p.refreshHold, n == p.refreshReject
	scope := "atproto " + savesNormalizedScope
	if p.combinedScope != "" {
		want := "saves-fixture-refresh"
		if n > 1 {
			want = fmt.Sprintf("saves-refreshed-refresh-%d", n-1)
		}
		reject = reject || token != want
		scope = p.combinedScope
		if p.narrowAt > 0 && n >= p.narrowAt {
			scope = loginBase
		}
	}
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if hold {
		close(p.refreshHeld)
		<-p.refreshRelease
	}
	if reject {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		return
	}
	_, _ = fmt.Fprintf(w, `{"access_token":"saves-refreshed-access-%d","refresh_token":"saves-refreshed-refresh-%d","token_type":"DPoP","expires_in":3600,"scope":%q,"sub":%q}`,
		n, n, scope, savesOwnerDID)
}

func (p *savesCycleProvider) codeExchanges() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.codeArrivals
}

// holdNextRefresh holds the next refresh until releaseRefresh and returns
// the resource authorization its access token would produce.
func (p *savesCycleProvider) holdNextRefresh() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshHold = p.refreshes + 1
	return fmt.Sprintf("DPoP saves-refreshed-access-%d", p.refreshHold)
}

func (p *savesCycleProvider) awaitHeldRefresh(t *testing.T) {
	t.Helper()
	select {
	case <-p.refreshHeld:
	case <-time.After(10 * time.Second):
		p.releaseRefresh()
		t.Fatal("the held refresh never reached the provider")
	}
}

func (p *savesCycleProvider) releaseRefresh() {
	p.releaseOnce.Do(func() { close(p.refreshRelease) })
}

func (p *savesCycleProvider) rejectNextRefresh() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshReject = p.refreshes + 1
}

func (p *savesCycleProvider) resourceCalls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.resources)
}

// savesCycleTogether runs each run concurrently and calls during, with a
// channel closed once every run has returned, while they are in flight.
func savesCycleTogether(during func(done <-chan struct{}), runs ...func()) {
	var group sync.WaitGroup
	for _, run := range runs {
		group.Add(1)
		go func() {
			defer group.Done()
			run()
		}()
	}
	done := make(chan struct{})
	go func() { group.Wait(); close(done) }()
	during(done)
	<-done
}

// holdSavesAuthorizationRow locks one authorization row in its own
// transaction until the returned release (or test cleanup).
func holdSavesAuthorizationRow(t *testing.T, db *sql.DB, state string) (release func()) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	var found int
	require.NoError(t, tx.QueryRow(`SELECT 1 FROM saves_authorizations WHERE state = $1 FOR UPDATE`, state).Scan(&found))
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback() }) }
	t.Cleanup(release)
	return release
}

// awaitSavesLockWaiters reports true once want backends of the test database
// wait on a lock, or false if done closes first. It polls the database
// instead of sleeping.
func awaitSavesLockWaiters(t *testing.T, db *sql.DB, want int, done <-chan struct{}) bool {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			return false
		default:
		}
		var waiting int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting))
		if waiting >= want {
			return true
		}
		runtime.Gosched()
	}
	t.Fatalf("fewer than %d database lock waiters appeared", want)
	return false
}
