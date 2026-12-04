package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/api/handlers/user"
	"Coves/internal/api/middleware"
	"Coves/internal/atproto/identity"
	"Coves/internal/core/media"
	"Coves/internal/core/signupemail"
	"Coves/internal/core/users"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/go-chi/chi/v5"
)

// social.coves.actor.createAccount and social.coves.actor.signup seen from the
// wire, with the REAL users service behind the REAL handler and only the PDS,
// the sign-up ticket store, the users repository and the identity resolver
// faked.
// What is under test is the whole mapping from a PDS answer to the status and
// error name a would-be account holder is shown, and that neither the response
// nor the logs ever carry the email, the password, the invite code or the
// account's tokens.

const (
	caInviteCodePath   = "/xrpc/com.atproto.server.createInviteCode"
	caCreateAccount    = "/xrpc/com.atproto.server.createAccount"
	caEmailConfirmPath = "/xrpc/com.atproto.server.requestEmailConfirmation"

	caHandle     = "alice.coves.social"
	caDID        = "did:plc:createacct7x"
	caAccessJwt  = "access-jwt-sentinel-r7m"
	caRefreshJwt = "refresh-jwt-sentinel-p2w"
	caInvite     = "invite-code-sentinel-z4"

	// Sentinels the caller supplies; they must never reach a log line.
	caEmail    = "email-sentinel-7tq@example.com"
	caPassword = "password-sentinel-W93x"

	// The sign-up ticket and code the caller supplies; they must never reach
	// a log line either. The ticket store is faked, so neither needs a real
	// shape.
	caTicket = "ticket-sentinel-m8v"
	caCode   = "code-sentinel-k3p"

	caClientIP = "198.51.100.23"
)

// caPDSRequest is one request the fake PDS received.
type caPDSRequest struct {
	path string
	body []byte
}

// caDropConnection, given as a fake PDS answer's status, closes the connection
// without answering, so the caller sees a transport failure.
const caDropConnection = -1

// caFakePDS answers requestEmailConfirmation with success, createInviteCode
// with the configured invite answer (the invite code when inviteStatus is 0),
// and createAccount with the configured status and body (success when
// accountStatus is 0). It records every request.
type caFakePDS struct {
	accountStatus int
	accountBody   string
	inviteStatus  int
	inviteBody    string

	mu       sync.Mutex
	requests []caPDSRequest
	server   *httptest.Server
}

func startCAFakePDS(t *testing.T, accountStatus int, accountBody string) *caFakePDS {
	t.Helper()
	return startCAFakePDSWithInvite(t, accountStatus, accountBody, 0, "")
}

func startCAFakePDSWithInvite(t *testing.T, accountStatus int, accountBody string, inviteStatus int, inviteBody string) *caFakePDS {
	t.Helper()
	pds := &caFakePDS{accountStatus: accountStatus, accountBody: accountBody, inviteStatus: inviteStatus, inviteBody: inviteBody}
	pds.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		pds.mu.Lock()
		pds.requests = append(pds.requests, caPDSRequest{path: r.URL.Path, body: body})
		pds.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case caInviteCodePath:
			if pds.inviteStatus == caDropConnection {
				dropCAConnection(t, w)
				return
			}
			if pds.inviteStatus != 0 {
				w.WriteHeader(pds.inviteStatus)
				_, _ = w.Write([]byte(pds.inviteBody))
				return
			}
			_, _ = w.Write([]byte(`{"code":"` + caInvite + `"}`))
		case caCreateAccount:
			if pds.accountStatus == caDropConnection {
				dropCAConnection(t, w)
				return
			}
			if pds.accountStatus != 0 {
				w.WriteHeader(pds.accountStatus)
				_, _ = w.Write([]byte(pds.accountBody))
				return
			}
			_, _ = fmt.Fprintf(w, `{"did":%q,"handle":%q,"accessJwt":%q,"refreshJwt":%q}`,
				caDID, caHandle, caAccessJwt, caRefreshJwt)
		case caEmailConfirmPath:
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"MethodNotImplemented"}`))
		}
	}))
	t.Cleanup(pds.server.Close)
	return pds
}

// dropCAConnection closes the connection under w without writing a response.
func dropCAConnection(t *testing.T, w http.ResponseWriter) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Errorf("fake PDS: the response writer cannot be hijacked")
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		t.Errorf("fake PDS: hijack: %v", err)
		return
	}
	_ = conn.Close()
}

func (p *caFakePDS) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// pathCount is how many requests the fake PDS received on path.
func (p *caFakePDS) pathCount(path string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, req := range p.requests {
		if req.path == path {
			n++
		}
	}
	return n
}

// caTurnstile is a signupemail.TurnstileVerifier that answers err and records
// what it was asked to verify.
type caTurnstile struct {
	err error

	mu           sync.Mutex
	called       bool
	lastToken    string
	lastRemoteIP string
}

func (v *caTurnstile) Verify(_ context.Context, token, remoteIP string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.called = true
	v.lastToken = token
	v.lastRemoteIP = remoteIP
	return v.err
}

// caTickets is a users.SignupTickets that knows caTicket and keeps honest
// claim state. Check answers checkErr, or verified for the known ticket, and
// records what it was asked; Claim fails on a claimed ticket; Release answers
// releaseErr, or frees the ticket.
type caTickets struct {
	verified   bool
	checkErr   error
	releaseErr error

	mu              sync.Mutex
	claimed         bool
	releaseAttempts int
	checked         bool
	lastTicket      string
	lastEmail       string
	lastCode        *string
}

func (f *caTickets) Check(_ context.Context, ticket, email string, code *string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checked, f.lastTicket, f.lastEmail, f.lastCode = true, ticket, email, code
	if f.checkErr != nil {
		return false, f.checkErr
	}
	if ticket != caTicket || f.claimed {
		return false, signupemail.ErrInvalidTicket
	}
	return f.verified, nil
}

func (f *caTickets) Claim(_ context.Context, ticket string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ticket != caTicket || f.claimed {
		return signupemail.ErrInvalidTicket
	}
	f.claimed = true
	return nil
}

func (f *caTickets) Release(_ context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseAttempts++
	if f.releaseErr != nil {
		return f.releaseErr
	}
	f.claimed = false
	return nil
}

// caResolver is an identity.Resolver that knows no one and accepts purges.
type caResolver struct{}

func (caResolver) Resolve(context.Context, string) (*identity.Identity, error) {
	return nil, errors.New("caResolver: unknown identifier")
}

func (caResolver) ResolveHandle(context.Context, string) (string, string, error) {
	return "", "", errors.New("caResolver: unknown handle")
}

func (caResolver) ResolveDID(context.Context, string) (*identity.DIDDocument, error) {
	return nil, errors.New("caResolver: unknown DID")
}

func (caResolver) Purge(context.Context, string) error { return nil }

// caRepo is a users.UserRepository that answers CreateAccountWithTerms with
// writeErr, or with the row it was given. Any other call panics through the
// nil embedded interface.
type caRepo struct {
	users.UserRepository

	writeErr error
}

func (r *caRepo) CreateAccountWithTerms(_ context.Context, u *users.User, _ string, _ time.Time, _ bool) (*users.User, error) {
	if r.writeErr != nil {
		return nil, r.writeErr
	}
	return u, nil
}

// caHarness is the real users service wired to the fakes above.
type caHarness struct {
	pds     *caFakePDS
	tickets *caTickets
	service users.UserService
}

// newCAHarness wires the real service to pds, repo and a ticket store whose
// Check answers checkErr, or a skipped (unverified) ticket when it is nil.
func newCAHarness(t *testing.T, pds *caFakePDS, checkErr error, repo *caRepo) *caHarness {
	t.Helper()
	tickets := &caTickets{checkErr: checkErr}
	svc := users.NewUserService(repo, caResolver{}, pds.server.URL, tickets, "admin-pw",
		users.WithInstanceDomain("coves.social"))
	return &caHarness{pds: pds, tickets: tickets, service: svc}
}

// caLockedBuffer collects log output from any goroutine.
type caLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *caLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *caLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureCALogs sends slog's default logger and the standard log package to
// one buffer for the rest of the test. Tests that use it must not run in
// parallel.
func captureCALogs(t *testing.T) *caLockedBuffer {
	t.Helper()
	buf := &caLockedBuffer{}
	prevSlog := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	log.SetOutput(buf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return buf
}

// createAccountBody is a valid createAccount request body with overrides
// applied; an override of nil removes the field.
func createAccountBody(t *testing.T, overrides map[string]any) string {
	t.Helper()
	fields := map[string]any{
		"handle":               caHandle,
		"email":                caEmail,
		"password":             caPassword,
		"acceptedTermsVersion": "2026-11-14",
		"signupTicket":         caTicket,
		"emailCode":            caCode,
	}
	for k, v := range overrides {
		if v == nil {
			delete(fields, k)
			continue
		}
		fields[k] = v
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	return string(raw)
}

func postCreateAccount(t *testing.T, svc users.UserService, body, clientIP string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.actor.createAccount", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Real-IP", clientIP)
	rec := httptest.NewRecorder()
	user.NewCreateAccountHandler(svc).HandleCreateAccount(rec, req)
	return rec
}

func assertNoSentinels(t *testing.T, where, text string, sentinels ...string) {
	t.Helper()
	for _, s := range sentinels {
		if strings.Contains(text, s) {
			t.Errorf("%s contains %q:\n%s", where, s, text)
		}
	}
}

// B4: each PDS createAccount refusal reaches the caller as the status and
// error name the signup form branches on, and nothing logged carries the
// caller's email or password.
func TestCreateAccount_PDSRefusalMapping(t *testing.T) {
	cases := []struct {
		name          string
		pdsStatus     int
		pdsBody       string
		wantStatus    int
		wantError     string
		wantMessage   string
		wantLogged    bool
		bodyForbidden []string
	}{
		{
			name:       "handle already taken",
			pdsStatus:  http.StatusBadRequest,
			pdsBody:    `{"error":"InvalidRequest","message":"Handle already taken"}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "HandleNotAvailable",
		},
		{
			name:          "email already taken is a generic refusal",
			pdsStatus:     http.StatusBadRequest,
			pdsBody:       `{"error":"InvalidRequest","message":"Email already taken"}`,
			wantStatus:    http.StatusBadRequest,
			wantError:     "AccountNotCreated",
			wantMessage:   "can't create an account with these details",
			bodyForbidden: []string{caEmail, "Email already taken"},
		},
		{
			// The PDS caps password length (NEW_PASSWORD_MAX_LENGTH) and the
			// AppView checks only the minimum, so the cap arrives as this
			// refusal; it is the caller's to fix.
			name:       "password too long is a weak password",
			pdsStatus:  http.StatusBadRequest,
			pdsBody:    `{"error":"InvalidRequest","message":"Password too long"}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "WeakPassword",
		},
		{
			name:       "invite refusal is our fault, not the caller's",
			pdsStatus:  http.StatusBadRequest,
			pdsBody:    `{"error":"InvalidInviteCode","message":"Provided invite code not available"}`,
			wantStatus: http.StatusInternalServerError,
			wantError:  "InternalServerError",
			wantLogged: true,
		},
		{
			name:       "a 500 that mentions the handle is not InvalidHandle",
			pdsStatus:  http.StatusInternalServerError,
			pdsBody:    `{"error":"InternalServerError","message":"failed to persist handle"}`,
			wantStatus: http.StatusInternalServerError,
			wantError:  "InternalServerError",
			wantLogged: true,
		},
		{
			name:      "a 500 echoing the email and password",
			pdsStatus: http.StatusInternalServerError,
			pdsBody: `{"error":"InternalServerError","message":"could not create account for ` +
				caEmail + ` with password ` + caPassword + `"}`,
			wantStatus: http.StatusInternalServerError,
			wantError:  "InternalServerError",
			wantLogged: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pds := startCAFakePDS(t, tc.pdsStatus, tc.pdsBody)
			h := newCAHarness(t, pds, nil, &caRepo{})
			logs := captureCALogs(t)

			rec := postCreateAccount(t, h.service, createAccountBody(t, nil), caClientIP)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			body := decodeSignupError(t, rec)
			if body.Error != tc.wantError {
				t.Errorf("error = %q, want %q", body.Error, tc.wantError)
			}
			if tc.wantMessage != "" && body.Message != tc.wantMessage {
				t.Errorf("message = %q, want %q", body.Message, tc.wantMessage)
			}
			assertNoSentinels(t, "response body", rec.Body.String(),
				append([]string{caEmail, caPassword, caInvite}, tc.bodyForbidden...)...)

			out := logs.String()
			if tc.wantLogged && strings.TrimSpace(out) == "" {
				t.Errorf("a %d answer must be logged for operators; nothing was logged", tc.wantStatus)
			}
			assertNoSentinels(t, "log output", out, caEmail, caPassword)
		})
	}
}

// Field errors come back with their own names, and the PDS (invite mint
// included) hears nothing.
func TestCreateAccount_FieldErrorsNeverReachThePDS(t *testing.T) {
	cases := []struct {
		name       string
		overrides  map[string]any
		wantStatus int
		wantError  string
	}{
		{
			name:       "invalid handle",
			overrides:  map[string]any{"handle": "ab.coves.social"},
			wantStatus: http.StatusBadRequest,
			wantError:  "InvalidHandle",
		},
		{
			name:       "invalid email",
			overrides:  map[string]any{"email": "not-an-email"},
			wantStatus: http.StatusBadRequest,
			wantError:  "InvalidEmail",
		},
		{
			name:       "weak password",
			overrides:  map[string]any{"password": "short"},
			wantStatus: http.StatusBadRequest,
			wantError:  "WeakPassword",
		},
		{
			name:       "outdated terms version",
			overrides:  map[string]any{"acceptedTermsVersion": "2025-01-01"},
			wantStatus: http.StatusBadRequest,
			wantError:  "InvalidTermsVersion",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pds := startCAFakePDS(t, 0, "")
			h := newCAHarness(t, pds, nil, &caRepo{})

			rec := postCreateAccount(t, h.service, createAccountBody(t, tc.overrides), caClientIP)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := decodeSignupError(t, rec).Error; got != tc.wantError {
				t.Errorf("error = %q, want %q", got, tc.wantError)
			}
			if n := pds.requestCount(); n != 0 {
				t.Errorf("the PDS received %d request(s); it must hear nothing for this refusal", n)
			}
		})
	}
}

// Signup that is not configured and a failed
// invite mint each come back with their own status and name, and createAccount
// is never called. A PDS that cannot be reached or answers garbage is 503
// PDSUnavailable; a PDS that refuses the mint is 500, because the refusal is
// this AppView's to fix.
func TestCreateAccount_UnavailableAndInviteMintFailures(t *testing.T) {
	cases := []struct {
		name string
		// instanceDomain empty means signup is not configured.
		instanceDomain string
		inviteStatus   int
		inviteBody     string
		wantStatus     int
		wantError      string
		// wantInviteCalls is how many invite mints the PDS must see.
		wantInviteCalls int
	}{
		{
			name:       "no instance domain configured",
			wantStatus: http.StatusServiceUnavailable,
			wantError:  "SignupDisabled",
		},
		{
			name:            "invite mint transport failure",
			instanceDomain:  "coves.social",
			inviteStatus:    caDropConnection,
			wantStatus:      http.StatusServiceUnavailable,
			wantError:       "PDSUnavailable",
			wantInviteCalls: 1,
		},
		{
			name:            "invite mint answer is not JSON",
			instanceDomain:  "coves.social",
			inviteStatus:    http.StatusOK,
			inviteBody:      `not json`,
			wantStatus:      http.StatusServiceUnavailable,
			wantError:       "PDSUnavailable",
			wantInviteCalls: 1,
		},
		{
			name:            "invite mint answer has an empty code",
			instanceDomain:  "coves.social",
			inviteStatus:    http.StatusOK,
			inviteBody:      `{"code":""}`,
			wantStatus:      http.StatusInternalServerError,
			wantError:       "InternalServerError",
			wantInviteCalls: 1,
		},
		{
			name:            "admin credentials refused",
			instanceDomain:  "coves.social",
			inviteStatus:    http.StatusUnauthorized,
			inviteBody:      `{"error":"AuthenticationRequired","message":"Invalid admin password"}`,
			wantStatus:      http.StatusInternalServerError,
			wantError:       "InternalServerError",
			wantInviteCalls: 1,
		},
		{
			name:            "invite mint answered 500",
			instanceDomain:  "coves.social",
			inviteStatus:    http.StatusInternalServerError,
			inviteBody:      `{"error":"InternalServerError","message":"boom"}`,
			wantStatus:      http.StatusInternalServerError,
			wantError:       "InternalServerError",
			wantInviteCalls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pds := startCAFakePDSWithInvite(t, 0, "", tc.inviteStatus, tc.inviteBody)
			var opts []users.UserServiceOption
			if tc.instanceDomain != "" {
				opts = append(opts, users.WithInstanceDomain(tc.instanceDomain))
			}
			svc := users.NewUserService(&caRepo{}, caResolver{}, pds.server.URL,
				&caTickets{}, "admin-pw", opts...)
			logs := captureCALogs(t)

			rec := postCreateAccount(t, svc, createAccountBody(t, nil), caClientIP)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := decodeSignupError(t, rec).Error; got != tc.wantError {
				t.Errorf("error = %q, want %q", got, tc.wantError)
			}
			if n := pds.pathCount(caInviteCodePath); n != tc.wantInviteCalls {
				t.Errorf("the PDS saw %d invite mint(s), want %d", n, tc.wantInviteCalls)
			}
			if n := pds.pathCount(caCreateAccount); n != 0 {
				t.Errorf("the PDS saw %d createAccount call(s); it must see none", n)
			}
			assertNoSentinels(t, "response body", rec.Body.String(), caEmail, caPassword)
			assertNoSentinels(t, "log output", logs.String(), caEmail, caPassword)
		})
	}
}

// A body over the endpoint's size cap is 413 PayloadTooLarge, and the PDS
// hears nothing.
func TestCreateAccount_OversizedBodyIs413(t *testing.T) {
	t.Parallel()
	pds := startCAFakePDS(t, 0, "")
	h := newCAHarness(t, pds, nil, &caRepo{})

	body := createAccountBody(t, map[string]any{"signupTicket": strings.Repeat("A", 10000)})
	rec := postCreateAccount(t, h.service, body, caClientIP)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeSignupError(t, rec).Error; got != "PayloadTooLarge" {
		t.Errorf("error = %q, want %q", got, "PayloadTooLarge")
	}
	if n := pds.requestCount(); n != 0 {
		t.Errorf("the PDS received %d request(s) for an oversized body", n)
	}
	h.tickets.mu.Lock()
	defer h.tickets.mu.Unlock()
	if h.tickets.checked {
		t.Error("the ticket was checked for an oversized body")
	}
}

// B5: a created account answers 200 with exactly did and handle and none of
// the secrets the PDS handed back, and the body's signupTicket, email and
// emailCode reach the ticket store.
func TestCreateAccount_SuccessReturnsOnlyDIDAndHandle(t *testing.T) {
	t.Parallel()
	pds := startCAFakePDS(t, 0, "")
	h := newCAHarness(t, pds, nil, &caRepo{})

	rec := postCreateAccount(t, h.service, createAccountBody(t, nil), caClientIP)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not a JSON object: %v (body: %s)", err, rec.Body.String())
	}
	want := map[string]any{"did": caDID, "handle": caHandle}
	if len(body) != len(want) || body["did"] != want["did"] || body["handle"] != want["handle"] {
		t.Errorf("body = %v, want exactly %v", body, want)
	}
	assertNoSentinels(t, "response body", rec.Body.String(), caInvite, caAccessJwt, caRefreshJwt)

	h.tickets.mu.Lock()
	defer h.tickets.mu.Unlock()
	if !h.tickets.checked {
		t.Fatal("the signup ticket was never checked")
	}
	if h.tickets.lastTicket != caTicket || h.tickets.lastEmail != caEmail {
		t.Errorf("ticket store asked about a different ticket or email than the body carried")
	}
	if h.tickets.lastCode == nil || *h.tickets.lastCode != caCode {
		t.Errorf("ticket store was not given the body's emailCode")
	}
}

// A body with a field the endpoint does not define is refused before the
// service runs.
func TestCreateAccount_UnknownFieldIsRejected(t *testing.T) {
	t.Parallel()
	pds := startCAFakePDS(t, 0, "")
	h := newCAHarness(t, pds, nil, &caRepo{})

	rec := postCreateAccount(t, h.service, createAccountBody(t, map[string]any{"inviteCode": "smuggled"}), caClientIP)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if n := pds.requestCount(); n != 0 {
		t.Errorf("the PDS received %d request(s) for a refused body", n)
	}
}

// B6 at the HTTP boundary: the PDS account exists but the users write never
// succeeds, so the caller is told setup is incomplete and is handed no
// secrets.
func TestCreateAccount_SetupIncompleteIs500(t *testing.T) {
	t.Parallel()
	pds := startCAFakePDS(t, 0, "")
	h := newCAHarness(t, pds, nil, &caRepo{writeErr: errors.New("connection reset")})

	rec := postCreateAccount(t, h.service, createAccountBody(t, nil), caClientIP)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeSignupError(t, rec).Error; got != "AccountSetupIncomplete" {
		t.Errorf("error = %q, want %q", got, "AccountSetupIncomplete")
	}
	assertNoSentinels(t, "response body", rec.Body.String(), caInvite, caAccessJwt, caRefreshJwt)
}

// The published social.coves.actor.signup runs the same PDS error mapping:
// a taken handle and a refused invite are the caller's to fix (400), and an
// unknown PDS failure is a logged 500 that leaks nothing. The signup lexicon
// declares no error name for a refusal of the account's details, so a taken
// email is a 500 too, and the route itself logs it at ERROR.
func TestSignup_PDSRefusalMappingThroughRealService(t *testing.T) {
	cases := []struct {
		name       string
		pdsStatus  int
		pdsBody    string
		wantStatus int
		wantError  string
		wantLogged bool
		// wantRouteErrorLog is set when the signup route's own fallback must
		// log the error at ERROR.
		wantRouteErrorLog bool
	}{
		{
			name:              "email already taken",
			pdsStatus:         http.StatusBadRequest,
			pdsBody:           `{"error":"InvalidRequest","message":"Email already taken"}`,
			wantStatus:        http.StatusInternalServerError,
			wantError:         "InternalServerError",
			wantLogged:        true,
			wantRouteErrorLog: true,
		},
		{
			name:              "PDS closes the connection",
			pdsStatus:         caDropConnection,
			wantStatus:        http.StatusInternalServerError,
			wantError:         "InternalServerError",
			wantLogged:        true,
			wantRouteErrorLog: true,
		},
		{
			name:       "handle already taken",
			pdsStatus:  http.StatusBadRequest,
			pdsBody:    `{"error":"InvalidRequest","message":"Handle already taken"}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "HandleNotAvailable",
		},
		{
			name:       "invite code refused",
			pdsStatus:  http.StatusBadRequest,
			pdsBody:    `{"error":"InvalidInviteCode","message":"Provided invite code not available"}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "InvalidInviteCode",
		},
		{
			name:      "unknown 500 echoing the email and password",
			pdsStatus: http.StatusInternalServerError,
			pdsBody: `{"error":"InternalServerError","message":"could not create account for ` +
				caEmail + ` with password ` + caPassword + `"}`,
			wantStatus:        http.StatusInternalServerError,
			wantError:         "InternalServerError",
			wantLogged:        true,
			wantRouteErrorLog: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pds := startCAFakePDS(t, tc.pdsStatus, tc.pdsBody)
			h := newCAHarness(t, pds, nil, &caRepo{})
			logs := captureCALogs(t)

			raw, err := json.Marshal(map[string]string{
				"handle":     caHandle,
				"email":      caEmail,
				"password":   caPassword,
				"inviteCode": "invite-supplied-by-caller",
			})
			if err != nil {
				t.Fatalf("marshal request body: %v", err)
			}
			rec := postSignup(t, h.service, string(raw))

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := decodeSignupError(t, rec).Error; got != tc.wantError {
				t.Errorf("error = %q, want %q", got, tc.wantError)
			}
			assertNoSentinels(t, "response body", rec.Body.String(), caEmail, caPassword)

			out := logs.String()
			if tc.wantLogged && strings.TrimSpace(out) == "" {
				t.Errorf("a %d answer must be logged for operators; nothing was logged", tc.wantStatus)
			}
			if tc.wantRouteErrorLog && !hasSignupRouteErrorLog(out) {
				t.Errorf("the signup route must log its unexpected error at ERROR; logs:\n%s", out)
			}
			assertNoSentinels(t, "log output", out, caEmail, caPassword)
		})
	}
}

// hasSignupRouteErrorLog reports whether the captured text-handler output has
// an ERROR line from the signup route's unexpected-error fallback.
func hasSignupRouteErrorLog(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, `msg="signup: unexpected error"`) {
			return true
		}
	}
	return false
}

// caSuccessService answers CreateHostedAccount with a created account. Any
// other call panics through the nil embedded interface.
type caSuccessService struct {
	users.UserService
}

func (caSuccessService) CreateHostedAccount(context.Context, users.CreateHostedAccountRequest) (*users.CreateHostedAccountResponse, error) {
	return &users.CreateHostedAccountResponse{DID: caDID, Handle: caHandle}, nil
}

// B9: createAccount has its own per-client budget of 5 a minute, and one
// client spending it leaves another client's untouched.
func TestCreateAccount_PerClientRateLimit(t *testing.T) {
	t.Parallel()
	clientConfig := indigooauth.NewLocalhostConfig("http://127.0.0.1:0/oauth/callback", []string{"atproto"})
	pipeline, err := media.NewPipeline(media.Config{MaxConcurrent: 1, MaxLongEdge: media.DefaultMaxLongEdge})
	if err != nil {
		t.Fatalf("media pipeline: %v", err)
	}
	mux := chi.NewRouter()
	RegisterUserRoutesWithOptions(mux, caSuccessService{}, middleware.NewOAuthAuthMiddleware(nil, nil),
		indigooauth.NewClientApp(&clientConfig, nil), &UserRouteOptions{MediaPipeline: pipeline})

	post := func(clientIP string) int {
		req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.actor.createAccount",
			strings.NewReader(createAccountBody(t, nil)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Real-IP", clientIP)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	const spender = "203.0.113.61"
	for i := 1; i <= 5; i++ {
		if code := post(spender); code == http.StatusTooManyRequests {
			t.Fatalf("request %d of 5 was rate limited", i)
		}
	}
	if code := post(spender); code != http.StatusTooManyRequests {
		t.Errorf("request 6 from one client: status = %d, want 429", code)
	}
	if code := post("203.0.113.62"); code == http.StatusTooManyRequests {
		t.Errorf("another client was rate limited by the first client's spending")
	}
}

// B3: each sign-up ticket refusal, and a verified email the PDS already has,
// reaches the caller as the status and error name the sign-up form branches
// on. (An unverified taken email stays AccountNotCreated; see
// TestCreateAccount_PDSRefusalMapping.)
func TestCreateAccount_SignupTicketErrorMapping(t *testing.T) {
	cases := []struct {
		name      string
		checkErr  error
		verified  bool
		pdsStatus int
		pdsBody   string
		wantError string
	}{
		{name: "wrong code", checkErr: signupemail.ErrInvalidCode, wantError: "InvalidEmailCode"},
		{name: "expired ticket", checkErr: signupemail.ErrExpiredTicket, wantError: "ExpiredSignupTicket"},
		{name: "invalid ticket", checkErr: signupemail.ErrInvalidTicket, wantError: "InvalidSignupTicket"},
		{name: "code required", checkErr: signupemail.ErrCodeRequired, wantError: "InvalidRequest"},
		{name: "code not expected", checkErr: signupemail.ErrCodeNotExpected, wantError: "InvalidRequest"},
		{
			name:      "verified email already registered",
			verified:  true,
			pdsStatus: http.StatusBadRequest,
			pdsBody:   `{"error":"InvalidRequest","message":"Email already taken"}`,
			wantError: "EmailAlreadyRegistered",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pds := startCAFakePDS(t, tc.pdsStatus, tc.pdsBody)
			h := newCAHarness(t, pds, tc.checkErr, &caRepo{})
			h.tickets.verified = tc.verified

			rec := postCreateAccount(t, h.service, createAccountBody(t, nil), caClientIP)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body.String())
			}
			if got := decodeSignupError(t, rec).Error; got != tc.wantError {
				t.Errorf("error = %q, want %q", got, tc.wantError)
			}
			assertNoSentinels(t, "response body", rec.Body.String(), caEmail, caPassword, caTicket, caCode)
		})
	}
}

// B3 (DoD 8): a body that still carries the retired turnstileToken field is
// refused as an unknown field, before the service runs.
func TestCreateAccount_TurnstileTokenIsRejected(t *testing.T) {
	t.Parallel()
	pds := startCAFakePDS(t, 0, "")
	h := newCAHarness(t, pds, nil, &caRepo{})

	rec := postCreateAccount(t, h.service, createAccountBody(t, map[string]any{"turnstileToken": "turnstile-token-ca"}), caClientIP)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeSignupError(t, rec).Error; got != "InvalidRequest" {
		t.Errorf("error = %q, want %q", got, "InvalidRequest")
	}
	if n := pds.requestCount(); n != 0 {
		t.Errorf("the PDS received %d request(s) for a refused body", n)
	}
}

// B3 (DoD 9): the outcomes that log while the email, password, code and
// ticket are all in play keep every one of them out of the logs, and the
// caller still gets the original outcome.
func TestCreateAccount_LogsCarryNoSignupSecrets(t *testing.T) {
	secretText := fmt.Sprintf("failed for %s / %s / %s / %s", caEmail, caPassword, caCode, caTicket)
	cases := []struct {
		name       string
		pdsStatus  int
		pdsBody    string
		writeErr   error
		releaseErr error
		wantStatus int
		wantError  string
		// wantReleaseAttempts is how many releases must have been tried.
		wantReleaseAttempts int
	}{
		{
			name:       "users write fails after the account exists",
			writeErr:   errors.New(secretText),
			wantStatus: http.StatusInternalServerError,
			wantError:  "AccountSetupIncomplete",
		},
		{
			name:                "ticket release fails after the PDS refuses the handle",
			pdsStatus:           http.StatusBadRequest,
			pdsBody:             `{"error":"InvalidRequest","message":"Handle already taken"}`,
			releaseErr:          errors.New(secretText),
			wantStatus:          http.StatusBadRequest,
			wantError:           "HandleNotAvailable",
			wantReleaseAttempts: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pds := startCAFakePDS(t, tc.pdsStatus, tc.pdsBody)
			h := newCAHarness(t, pds, nil, &caRepo{writeErr: tc.writeErr})
			h.tickets.verified = true
			h.tickets.releaseErr = tc.releaseErr
			logs := captureCALogs(t)

			rec := postCreateAccount(t, h.service, createAccountBody(t, nil), caClientIP)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := decodeSignupError(t, rec).Error; got != tc.wantError {
				t.Errorf("error = %q, want %q", got, tc.wantError)
			}
			h.tickets.mu.Lock()
			attempts := h.tickets.releaseAttempts
			h.tickets.mu.Unlock()
			if attempts != tc.wantReleaseAttempts {
				t.Errorf("ticket release attempts = %d, want %d", attempts, tc.wantReleaseAttempts)
			}
			out := logs.String()
			if strings.TrimSpace(out) == "" {
				t.Errorf("the failure must be logged for operators; nothing was logged")
			}
			assertNoSentinels(t, "log output", out, caEmail, caPassword, caCode, caTicket)
			assertNoSentinels(t, "response body", rec.Body.String(), caEmail, caPassword, caCode, caTicket)
		})
	}
}
