package accountdeletion

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// XRPC method paths the service may call.
const (
	pathCreateSession        = "/xrpc/com.atproto.server.createSession"
	pathRequestAccountDelete = "/xrpc/com.atproto.server.requestAccountDelete"
	pathDeleteSession        = "/xrpc/com.atproto.server.deleteSession"
	pathDeleteAccount        = "/xrpc/com.atproto.server.deleteAccount"
)

const (
	scopeAccess      = "com.atproto.access"
	scopeAppPassword = "com.atproto.appPass"
	scopeRefresh     = "com.atproto.refresh"
)

// xrpcError is an XRPC error response the fake PDS sends.
type xrpcError struct {
	status  int
	name    string
	message string
}

// recordedRequest is one request the fake PDS received.
type recordedRequest struct {
	path          string
	authorization string
	body          map[string]string
}

type fakeAccount struct {
	password  string
	code      string
	exists    bool
	takenDown bool
}

type fakeSession struct {
	did     string
	access  string
	refresh string
}

// fakePDS is an httptest XRPC PDS that records requests and tracks the
// sessions it has issued and not yet seen revoked.
type fakePDS struct {
	server *httptest.Server

	mu       sync.Mutex
	accounts map[string]*fakeAccount
	requests []recordedRequest
	active   map[string]*fakeSession // keyed by refresh token
	issued   []string                // every access and refresh token issued
	serial   int

	// Behaviour switches, set by tests before the call under test.
	appPasswordScope bool       // createSession issues an app-password access token
	requestDeleteErr *xrpcError // requestAccountDelete answers with this
	codeExpired      bool       // deleteAccount with the right code answers ExpiredToken
	afterCommitErr   *xrpcError // deleteAccount commits the deletion, then answers with this
	deleteAccountErr *xrpcError // deleteAccount answers with this without deleting
	// deleteCommitted, when set, is closed after deleteAccount commits; the
	// handler then blocks until the client goes away.
	deleteCommitted chan struct{}
	// hold, when set, parks every request to its path after recording it
	// until the hold is released or the client goes away.
	hold *requestHold
}

// requestHold parks requests to one path: each parked request sends on held,
// then waits for release to close.
type requestHold struct {
	path    string
	held    chan struct{}
	release chan struct{}
}

func newFakePDS(t *testing.T) *fakePDS {
	t.Helper()
	pds := &fakePDS{accounts: map[string]*fakeAccount{}, active: map[string]*fakeSession{}}
	pds.server = httptest.NewServer(http.HandlerFunc(pds.serve))
	t.Cleanup(pds.server.Close)
	return pds
}

func (p *fakePDS) addAccount(did, password, code string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accounts[did] = &fakeAccount{password: password, code: code, exists: true}
}

func (p *fakePDS) setTakenDown(did string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accounts[did].takenDown = true
}

func (p *fakePDS) set(fn func(p *fakePDS)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(p)
}

func (p *fakePDS) accountExists(did string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.accounts[did].exists
}

func (p *fakePDS) allRequests() []recordedRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

func (p *fakePDS) requestsTo(path string) []recordedRequest {
	var matched []recordedRequest
	for _, request := range p.allRequests() {
		if request.path == path {
			matched = append(matched, request)
		}
	}
	return matched
}

func (p *fakePDS) activeSessions() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.active)
}

func (p *fakePDS) issuedTokens() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.issued)
}

// sessionFor builds the stored OAuth session the web layer hands the service.
func (p *fakePDS) sessionFor(did string) *oauth.ClientSessionData {
	return &oauth.ClientSessionData{AccountDID: syntax.DID(did), SessionID: "session-" + did, HostURL: p.server.URL}
}

func (p *fakePDS) serve(w http.ResponseWriter, r *http.Request) {
	body := map[string]string{}
	if r.Body != nil {
		raw := map[string]any{}
		if err := json.NewDecoder(r.Body).Decode(&raw); err == nil {
			for key, value := range raw {
				body[key] = fmt.Sprint(value)
			}
		}
	}
	p.mu.Lock()
	p.requests = append(p.requests, recordedRequest{path: r.URL.Path, authorization: r.Header.Get("Authorization"), body: body})
	hold := p.hold
	p.mu.Unlock()

	if hold != nil && hold.path == r.URL.Path {
		hold.held <- struct{}{}
		select {
		case <-hold.release:
		case <-r.Context().Done():
			return
		}
	}

	switch r.URL.Path {
	case pathCreateSession:
		p.createSession(w, body)
	case pathRequestAccountDelete:
		p.requestAccountDelete(w, r)
	case pathDeleteSession:
		p.deleteSession(w, r)
	case pathDeleteAccount:
		p.deleteAccount(w, r, body)
	default:
		writeXRPCError(w, xrpcError{http.StatusNotImplemented, "MethodNotImplemented", "Method Not Implemented"})
	}
}

func (p *fakePDS) createSession(w http.ResponseWriter, body map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account, ok := p.accounts[body["identifier"]]
	if !ok || !account.exists || account.password != body["password"] {
		writeXRPCError(w, xrpcError{http.StatusUnauthorized, "AuthenticationRequired", "Invalid identifier or password"})
		return
	}
	if account.takenDown {
		writeXRPCError(w, xrpcError{http.StatusUnauthorized, "AccountTakedown", "Account has been taken down"})
		return
	}
	did := body["identifier"]
	scope := scopeAccess
	if p.appPasswordScope {
		scope = scopeAppPassword
	}
	p.serial++
	session := &fakeSession{
		did:     did,
		access:  fakeJWT(did, scope, p.serial),
		refresh: fakeJWT(did, scopeRefresh, p.serial),
	}
	p.active[session.refresh] = session
	p.issued = append(p.issued, session.access, session.refresh)
	writeJSON(w, http.StatusOK, map[string]any{
		"did": did, "handle": "deleteme.coves.me", "accessJwt": session.access, "refreshJwt": session.refresh, "active": true,
	})
}

func (p *fakePDS) requestAccountDelete(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	var session *fakeSession
	for _, candidate := range p.active {
		if candidate.access == token {
			session = candidate
		}
	}
	if session == nil {
		writeXRPCError(w, xrpcError{http.StatusUnauthorized, "InvalidToken", "Token could not be verified"})
		return
	}
	if p.requestDeleteErr != nil {
		writeXRPCError(w, *p.requestDeleteErr)
		return
	}
	if p.appPasswordScope {
		writeXRPCError(w, xrpcError{http.StatusBadRequest, "InvalidToken", "Bad token scope"})
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (p *fakePDS) deleteSession(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if _, ok := p.active[token]; !ok {
		writeXRPCError(w, xrpcError{http.StatusUnauthorized, "InvalidToken", "Token could not be verified"})
		return
	}
	delete(p.active, token)
	w.WriteHeader(http.StatusOK)
}

func (p *fakePDS) deleteAccount(w http.ResponseWriter, r *http.Request, body map[string]string) {
	p.mu.Lock()
	if p.deleteAccountErr != nil {
		refusal := *p.deleteAccountErr
		p.mu.Unlock()
		writeXRPCError(w, refusal)
		return
	}
	account, ok := p.accounts[body["did"]]
	if !ok || !account.exists {
		p.mu.Unlock()
		writeXRPCError(w, xrpcError{http.StatusBadRequest, "InvalidRequest", "account not found"})
		return
	}
	if account.password != body["password"] {
		p.mu.Unlock()
		writeXRPCError(w, xrpcError{http.StatusUnauthorized, "AuthenticationRequired", "Invalid did or password"})
		return
	}
	if account.code != body["token"] {
		p.mu.Unlock()
		writeXRPCError(w, xrpcError{http.StatusBadRequest, "InvalidToken", "Token is invalid"})
		return
	}
	if p.codeExpired {
		p.mu.Unlock()
		writeXRPCError(w, xrpcError{http.StatusBadRequest, "ExpiredToken", "Token is expired"})
		return
	}
	account.exists = false
	afterCommitErr := p.afterCommitErr
	committed := p.deleteCommitted
	p.mu.Unlock()

	if committed != nil {
		close(committed)
		<-r.Context().Done()
		return
	}
	if afterCommitErr != nil {
		writeXRPCError(w, *afterCommitErr)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// fakeJWT is an unsigned JWT-shaped token whose payload carries scope and sub.
func fakeJWT(did, scope string, serial int) string {
	encode := base64.RawURLEncoding.EncodeToString
	header := encode([]byte(`{"alg":"ES256K","typ":"at+jwt"}`))
	payload, _ := json.Marshal(map[string]any{"scope": scope, "sub": did, "jti": fmt.Sprintf("%s-%d", scope, serial), "exp": 4102444800})
	return header + "." + encode(payload) + "." + encode([]byte(fmt.Sprintf("signature-%s-%d", scope, serial)))
}

func writeXRPCError(w http.ResponseWriter, e xrpcError) {
	writeJSON(w, e.status, map[string]string{"error": e.name, "message": e.message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// fakeBudget records spends and returns err.
type fakeBudget struct {
	mu      sync.Mutex
	err     error
	onSpend func()
	spends  []budgetSpend
}

type budgetSpend struct {
	did string
	now time.Time
}

func (b *fakeBudget) Spend(_ context.Context, did string, now time.Time) error {
	b.mu.Lock()
	b.spends = append(b.spends, budgetSpend{did: did, now: now})
	onSpend, err := b.onSpend, b.err
	b.mu.Unlock()
	if onSpend != nil {
		onSpend()
	}
	return err
}

func (b *fakeBudget) allSpends() []budgetSpend {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.spends)
}

// fakeEraser records erasures; errs are returned in order, then nil.
type fakeEraser struct {
	mu    sync.Mutex
	errs  []error
	calls []string
}

func (e *fakeEraser) DeleteAccount(_ context.Context, did string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, did)
	if len(e.errs) == 0 {
		return nil
	}
	err := e.errs[0]
	e.errs = e.errs[1:]
	return err
}

func (e *fakeEraser) erased() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls)
}

// testClock is an injectable, settable clock.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) set(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// harness wires a Service to one fake PDS, budget, eraser and clock.
type harness struct {
	pds     *fakePDS
	budget  *fakeBudget
	eraser  *fakeEraser
	clock   *testClock
	service *Service
}

const (
	testDID      = "did:plc:accountdeletetest"
	otherDID     = "did:plc:accountdeleteother"
	testPassword = "correct-horse-battery-staple"
	testCode     = "ABCDE-12345"
)

var t0 = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

func newHarness(t *testing.T) *harness {
	t.Helper()
	pds := newFakePDS(t)
	pds.addAccount(testDID, testPassword, testCode)
	pds.addAccount(otherDID, "other-account-password", "OTHER-99999")
	h := &harness{pds: pds, budget: &fakeBudget{}, eraser: &fakeEraser{}, clock: &testClock{now: t0}}
	pdsOrigin := pds.server.URL
	h.service = NewService(
		func(origin string) bool { return origin == pdsOrigin },
		h.budget, h.eraser,
		WithClock(h.clock.Now), WithPrivateHostsAllowed(),
	)
	return h
}

// captureLogs routes the default slog logger into a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logged
}
