package users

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
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/signupemail"

	indigoidentity "github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	createInviteCodePath         = "/xrpc/com.atproto.server.createInviteCode"
	createAccountPath            = "/xrpc/com.atproto.server.createAccount"
	requestEmailConfirmationPath = "/xrpc/com.atproto.server.requestEmailConfirmation"

	hostedHandle     = "alice.coves.social"
	hostedDID        = "did:plc:hostedacct7x"
	hostedAccessJwt  = "access-jwt-sentinel-3fz"
	hostedRefreshJwt = "refresh-jwt-sentinel-8kd"
	hostedInvite     = "invite-code-sentinel-q9"

	// Sentinels the caller supplies; they must never reach a log line.
	emailSentinel    = "email-sentinel-4hq@example.com"
	passwordSentinel = "password-sentinel-K82v"

	// The sign-up ticket and code the caller supplies; they must never reach
	// a log line either.
	signupTicket = "dGlja2V0LW9uZS0wMTIzNDU2Nzg5YWJjZGVmZ2hpams"
	signupCode   = "042917"
)

// pdsRequest is one request the fake PDS received.
type pdsRequest struct {
	Path          string
	Authorization string
	Body          []byte
}

// fakeSignupPDS answers createInviteCode, createAccount,
// requestEmailConfirmation, and the profile record's createRecord and
// getRecord, and records every request it receives.
type fakeSignupPDS struct {
	mu            sync.Mutex
	requests      []pdsRequest
	confirmStatus int
	server        *httptest.Server

	// profileCreateStatus and profileGetStatus are the statuses createRecord
	// and getRecord answer; zero means 200 for createRecord and 404 for
	// getRecord. Set through answerProfileRecord.
	profileCreateStatus int
	profileGetStatus    int

	// When createAccountGate is set, the createAccount handler closes
	// createAccountEntered and then waits for createAccountGate to close before
	// answering. Both are set before the first request.
	createAccountEntered chan struct{}
	createAccountGate    chan struct{}

	// createAccountStatus and createAccountBody, when the status is set and
	// not 200, are createAccount's refusal; a non-empty body with 200
	// replaces the success answer. inviteStatus, when set and not 200, is
	// createInviteCode's. Set through answerCreateAccount and
	// answerInvite.
	createAccountStatus int
	createAccountBody   string
	inviteStatus        int
}

func startFakeSignupPDS(t *testing.T, confirmStatus int) *fakeSignupPDS {
	t.Helper()
	pds := &fakeSignupPDS{confirmStatus: confirmStatus}
	pds.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		pds.mu.Lock()
		pds.requests = append(pds.requests, pdsRequest{
			Path:          r.URL.Path,
			Authorization: r.Header.Get("Authorization"),
			Body:          body,
		})
		profileCreateStatus, profileGetStatus := pds.profileCreateStatus, pds.profileGetStatus
		pds.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case createRecordPath:
			if profileCreateStatus == 0 || profileCreateStatus == http.StatusOK {
				_, _ = fmt.Fprintf(w, `{"uri":"at://%s/social.coves.actor.profile/self","cid":"bafyreisignupprofile"}`, hostedDID)
				return
			}
			w.WriteHeader(profileCreateStatus)
			_, _ = w.Write([]byte(`{"error":"InternalServerError","message":"repo write failed"}`))
		case getRecordPath:
			if profileGetStatus == http.StatusOK {
				_, _ = fmt.Fprintf(w, `{"uri":"at://%s/social.coves.actor.profile/self","cid":"bafyreisignupprofile","value":{"$type":"social.coves.actor.profile","createdAt":"2026-11-14T00:00:00Z"}}`, hostedDID)
				return
			}
			if profileGetStatus == 0 {
				profileGetStatus = http.StatusNotFound
			}
			w.WriteHeader(profileGetStatus)
			_, _ = w.Write([]byte(`{"error":"RecordNotFound","message":"Could not locate record"}`))
		case createInviteCodePath:
			pds.mu.Lock()
			inviteStatus := pds.inviteStatus
			pds.mu.Unlock()
			if inviteStatus != 0 && inviteStatus != http.StatusOK {
				w.WriteHeader(inviteStatus)
				_, _ = w.Write([]byte(`{"error":"InternalServerError","message":"invite store down"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":"` + hostedInvite + `"}`))
		case createAccountPath:
			pds.mu.Lock()
			entered, gate := pds.createAccountEntered, pds.createAccountGate
			pds.mu.Unlock()
			if gate != nil {
				close(entered)
				<-gate
			}
			pds.mu.Lock()
			status, refusal := pds.createAccountStatus, pds.createAccountBody
			pds.mu.Unlock()
			if status != 0 && status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(refusal))
				return
			}
			if refusal != "" {
				_, _ = w.Write([]byte(refusal))
				return
			}
			_, _ = fmt.Fprintf(w, `{"did":%q,"handle":%q,"accessJwt":%q,"refreshJwt":%q}`,
				hostedDID, hostedHandle, hostedAccessJwt, hostedRefreshJwt)
		case requestEmailConfirmationPath:
			w.WriteHeader(pds.confirmStatus)
			if pds.confirmStatus != http.StatusOK {
				_, _ = w.Write([]byte(`{"error":"InternalServerError","message":"mail transport down"}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"MethodNotImplemented"}`))
		}
	}))
	t.Cleanup(pds.server.Close)
	return pds
}

// answerProfileRecord sets the statuses createRecord and getRecord answer.
func (p *fakeSignupPDS) answerProfileRecord(createStatus, getStatus int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.profileCreateStatus = createStatus
	p.profileGetStatus = getStatus
}

// answerCreateAccount sets createAccount's answer; status 0 or 200 is success.
func (p *fakeSignupPDS) answerCreateAccount(status int, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.createAccountStatus = status
	p.createAccountBody = body
}

// answerInvite sets createInviteCode's status; 0 or 200 is success.
func (p *fakeSignupPDS) answerInvite(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inviteStatus = status
}

// gateCreateAccount makes the next createAccount close the returned entered
// channel and wait for gate to close before answering.
func (p *fakeSignupPDS) gateCreateAccount() (entered, gate chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.createAccountEntered = make(chan struct{})
	p.createAccountGate = make(chan struct{})
	return p.createAccountEntered, p.createAccountGate
}

// ungateCreateAccount makes createAccount answer at once again.
func (p *fakeSignupPDS) ungateCreateAccount() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.createAccountEntered = nil
	p.createAccountGate = nil
}

func (p *fakeSignupPDS) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func (p *fakeSignupPDS) requestsTo(path string) []pdsRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []pdsRequest
	for _, r := range p.requests {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

// recordingDirectory is an indigo identity.Directory that knows no one and
// records every Purge.
type recordingDirectory struct {
	mu     sync.Mutex
	purged []string
}

func (d *recordingDirectory) LookupHandle(context.Context, syntax.Handle) (*indigoidentity.Identity, error) {
	return nil, indigoidentity.ErrHandleNotFound
}

func (d *recordingDirectory) LookupDID(context.Context, syntax.DID) (*indigoidentity.Identity, error) {
	return nil, indigoidentity.ErrDIDNotFound
}

func (d *recordingDirectory) Lookup(context.Context, syntax.AtIdentifier) (*indigoidentity.Identity, error) {
	return nil, indigoidentity.ErrHandleNotFound
}

func (d *recordingDirectory) Purge(_ context.Context, atid syntax.AtIdentifier) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.purged = append(d.purged, atid.String())
	return nil
}

func (d *recordingDirectory) purgedIdentifiers() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.purged...)
}

// countingBaseDirectory answers handle not found until known is set, and
// counts the handle lookups that reach it.
type countingBaseDirectory struct {
	mu            sync.Mutex
	handleLookups int
	known         *indigoidentity.Identity
}

func (d *countingBaseDirectory) LookupHandle(_ context.Context, h syntax.Handle) (*indigoidentity.Identity, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.handleLookups++
	if d.known == nil || d.known.Handle != h.Normalize() {
		return nil, indigoidentity.ErrHandleNotFound
	}
	return d.known, nil
}

func (d *countingBaseDirectory) LookupDID(_ context.Context, did syntax.DID) (*indigoidentity.Identity, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.known == nil || d.known.DID != did {
		return nil, indigoidentity.ErrDIDNotFound
	}
	return d.known, nil
}

func (d *countingBaseDirectory) Lookup(ctx context.Context, atid syntax.AtIdentifier) (*indigoidentity.Identity, error) {
	if h, err := atid.AsHandle(); err == nil {
		return d.LookupHandle(ctx, h)
	}
	did, err := atid.AsDID()
	if err != nil {
		return nil, err
	}
	return d.LookupDID(ctx, did)
}

func (d *countingBaseDirectory) Purge(context.Context, syntax.AtIdentifier) error { return nil }

func (d *countingBaseDirectory) learn(ident *indigoidentity.Identity) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.known = ident
}

func (d *countingBaseDirectory) lookups() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.handleLookups
}

// lockedBuffer collects log output from any goroutine.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureServiceLogs sends slog's default logger and the standard log
// package to one buffer for the rest of the test. Tests that use it must not
// run in parallel.
func captureServiceLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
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

// fakeSignupTickets is a SignupTickets that knows one ticket and keeps honest
// claim state: Claim fails on a claimed ticket, Release frees it, and a
// Release on a context that is already done is refused, as a database call
// on a cancelled context would be.
type fakeSignupTickets struct {
	mu sync.Mutex

	ticket   string // the one ticket this store knows
	verified bool   // Check's answer for the known ticket
	checkErr error  // when set, Check's error for every ticket

	// winnerClaimsAfterCheck simulates a concurrent request with the same
	// ticket that claims it between this request's Check and Claim.
	winnerClaimsAfterCheck bool

	claimed           bool
	releases          int // releases that freed the ticket
	cancelledReleases int // releases refused because their context was done
}

func newFakeSignupTickets() *fakeSignupTickets {
	return &fakeSignupTickets{ticket: signupTicket, verified: true}
}

func (f *fakeSignupTickets) Check(_ context.Context, ticket, _ string, _ *string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.checkErr != nil {
		return false, f.checkErr
	}
	if ticket != f.ticket || f.claimed {
		return false, signupemail.ErrInvalidTicket
	}
	if f.winnerClaimsAfterCheck {
		f.claimed = true
	}
	return f.verified, nil
}

func (f *fakeSignupTickets) Claim(_ context.Context, ticket string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ticket != f.ticket || f.claimed {
		return signupemail.ErrInvalidTicket
	}
	f.claimed = true
	return nil
}

func (f *fakeSignupTickets) Release(ctx context.Context, ticket string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		f.cancelledReleases++
		return err
	}
	if ticket == f.ticket {
		f.claimed = false
	}
	f.releases++
	return nil
}

// state reports whether the ticket is claimed and how many releases freed it
// or were refused for a done context.
func (f *fakeSignupTickets) state() (claimed bool, releases, cancelledReleases int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.claimed, f.releases, f.cancelledReleases
}

// hostedSignupHarness is a users service wired to a fake PDS, a fake ticket
// store, a testify repository and a permissive Coves resolver.
type hostedSignupHarness struct {
	pds      *fakeSignupPDS
	tickets  *fakeSignupTickets
	repo     *MockUserRepository
	resolver *MockIdentityResolver
	service  UserService
}

// newHostedSignupHarness builds the harness. checkErr, when set, is the ticket
// store's Check error for every ticket.
func newHostedSignupHarness(t *testing.T, checkErr error, confirmStatus int, opts ...UserServiceOption) *hostedSignupHarness {
	t.Helper()
	h := &hostedSignupHarness{
		pds:      startFakeSignupPDS(t, confirmStatus),
		tickets:  newFakeSignupTickets(),
		repo:     new(MockUserRepository),
		resolver: new(MockIdentityResolver),
	}
	h.tickets.checkErr = checkErr
	h.resolver.On("Purge", mock.Anything, mock.Anything).Return(nil).Maybe()
	h.repo.On("MarkCovesProfileRecordSeen", mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	h.service = NewUserService(h.repo, h.resolver, h.pds.server.URL, h.tickets, "admin-pw",
		append([]UserServiceOption{WithInstanceDomain("coves.social")}, opts...)...)
	return h
}

func (h *hostedSignupHarness) repoWriteSucceeds() {
	h.repo.On("CreateAccountWithTerms", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(&User{DID: hostedDID, Handle: hostedHandle, PDSURL: h.pds.server.URL}, nil)
}

func validHostedRequest() CreateHostedAccountRequest {
	return CreateHostedAccountRequest{
		Handle:               hostedHandle,
		Email:                emailSentinel,
		Password:             passwordSentinel,
		AcceptedTermsVersion: "2026-11-14",
		SignupTicket:         signupTicket,
		EmailCode:            ptrString(signupCode),
	}
}

func ptrString(s string) *string { return &s }

// B3: a missing or outdated terms version is refused, the ticket is not
// claimed, and nothing reaches the PDS.
func TestCreateHostedAccount_TermsVersionRejected(t *testing.T) {
	cases := []struct {
		name         string
		termsVersion string
	}{
		{name: "missing terms version", termsVersion: ""},
		{name: "outdated terms version", termsVersion: "2025-01-01"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostedSignupHarness(t, nil, http.StatusOK)
			req := validHostedRequest()
			req.AcceptedTermsVersion = tc.termsVersion

			resp, err := h.service.CreateHostedAccount(context.Background(), req)

			require.ErrorIs(t, err, ErrInvalidTermsVersion)
			assert.Nil(t, resp)
			assert.Equal(t, 0, h.pds.requestCount(), "the PDS must not be called for a terms refusal")
			claimed, _, _ := h.tickets.state()
			assert.False(t, claimed, "a terms refusal must not claim the ticket")
		})
	}
}

// B2 (service wiring): field errors come back typed and nothing reaches the PDS.
func TestCreateHostedAccount_FieldErrorsReachNoPDS(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*CreateHostedAccountRequest)
		wantErr any
	}{
		{
			name:    "invalid handle",
			mutate:  func(r *CreateHostedAccountRequest) { r.Handle = "ab.coves.social" },
			wantErr: new(*InvalidHandleError),
		},
		{
			// Sign-up keeps refusing PDS-reserved names in any letter case;
			// only community creation may take one through the admin route.
			name:    "PDS-reserved name in upper case",
			mutate:  func(r *CreateHostedAccountRequest) { r.Handle = "NEWS.coves.social" },
			wantErr: new(*InvalidHandleError),
		},
		{
			name:    "invalid email",
			mutate:  func(r *CreateHostedAccountRequest) { r.Email = "not-an-email" },
			wantErr: new(*InvalidEmailError),
		},
		{
			name:    "weak password",
			mutate:  func(r *CreateHostedAccountRequest) { r.Password = "short" },
			wantErr: new(*WeakPasswordError),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostedSignupHarness(t, nil, http.StatusOK)
			req := validHostedRequest()
			tc.mutate(&req)

			resp, err := h.service.CreateHostedAccount(context.Background(), req)

			require.ErrorAs(t, err, tc.wantErr)
			assert.Nil(t, resp)
			assert.Equal(t, 0, h.pds.requestCount(), "the PDS must not be called for a field error")
			claimed, _, _ := h.tickets.state()
			assert.False(t, claimed, "a field error must not claim the ticket")
		})
	}
}

// B6: when the users write fails on every attempt, the caller gets the
// account's DID in a setup-incomplete error, the caches are still purged, and
// the log names the DID without the email or password.
func TestCreateHostedAccount_SetupIncompleteAfterRepeatedWriteFailures(t *testing.T) {
	oauthDir := &recordingDirectory{}
	h := newHostedSignupHarness(t, nil, http.StatusOK,
		WithOAuthDirectory(oauthDir))
	h.repo.On("CreateAccountWithTerms", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil, fmt.Errorf("insert users row for %s with %s: connection reset", emailSentinel, passwordSentinel))
	logs := captureServiceLogs(t)

	resp, err := h.service.CreateHostedAccount(context.Background(), validHostedRequest())

	var setupErr *AccountSetupIncompleteError
	require.ErrorAs(t, err, &setupErr)
	assert.Equal(t, hostedDID, setupErr.DID)
	assert.Nil(t, resp)

	h.resolver.AssertCalled(t, "Purge", mock.Anything, hostedHandle)
	h.resolver.AssertCalled(t, "Purge", mock.Anything, hostedDID)
	assert.Contains(t, oauthDir.purgedIdentifiers(), hostedHandle)

	h.repo.AssertNumberOfCalls(t, "CreateAccountWithTerms", 3)

	out := logs.String()
	assert.Contains(t, out, hostedDID, "the failure must be logged with the DID")
	assert.Regexp(t, `level=ERROR [^\n]*did=`+regexp.QuoteMeta(hostedDID), out,
		"the final failure must be logged at error level with the DID")
	assert.NotContains(t, out, emailSentinel)
	assert.NotContains(t, out, passwordSentinel)
}

// A caller that goes away while the PDS is still processing createAccount
// must not abandon the call: the PDS can commit the account anyway, so the
// AppView waits for the answer and writes the users row with the terms.
func TestCreateHostedAccount_CallerCancelDuringCreateAccountStillCompletesSetup(t *testing.T) {
	h := newHostedSignupHarness(t, nil, http.StatusOK)
	h.repoWriteSucceeds()
	entered, gate := h.pds.gateCreateAccount()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		resp *CreateHostedAccountResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := h.service.CreateHostedAccount(ctx, validHostedRequest())
		done <- result{resp, err}
	}()

	<-entered
	cancel()
	close(gate)
	got := <-done

	require.NoError(t, got.err)
	require.NotNil(t, got.resp)
	assert.Equal(t, CreateHostedAccountResponse{DID: hostedDID, Handle: hostedHandle}, *got.resp)
	h.repo.AssertCalled(t, "CreateAccountWithTerms", mock.Anything, mock.Anything, CurrentTermsVersion, mock.Anything, mock.Anything)
}

// B6: a users write that fails twice and then succeeds completes the signup.
func TestCreateHostedAccount_RetriesUsersWriteThenSucceeds(t *testing.T) {
	h := newHostedSignupHarness(t, nil, http.StatusOK)
	h.repo.On("CreateAccountWithTerms", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil, errors.New("connection reset")).Twice()
	h.repo.On("CreateAccountWithTerms", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(&User{DID: hostedDID, Handle: hostedHandle}, nil).Once()

	resp, err := h.service.CreateHostedAccount(context.Background(), validHostedRequest())

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, CreateHostedAccountResponse{DID: hostedDID, Handle: hostedHandle}, *resp)
}

// B5: a successful signup records terms version 2026-11-14 at the time of the
// call and asks the PDS for no confirmation email: the account stays
// unverified until it verifies through Coves.
func TestCreateHostedAccount_SuccessRecordsTermsAndRequestsNoPDSConfirmation(t *testing.T) {
	h := newHostedSignupHarness(t, nil, http.StatusOK)

	var (
		gotUser    *User
		gotTerms   string
		gotAccepts time.Time
	)
	h.repo.On("CreateAccountWithTerms", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			gotUser = args.Get(1).(*User)
			gotTerms = args.String(2)
			gotAccepts = args.Get(3).(time.Time)
		}).
		Return(&User{DID: hostedDID, Handle: hostedHandle}, nil)

	before := time.Now()
	resp, err := h.service.CreateHostedAccount(context.Background(), validHostedRequest())
	after := time.Now()

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, CreateHostedAccountResponse{DID: hostedDID, Handle: hostedHandle}, *resp)

	require.NotNil(t, gotUser, "the users row must be written")
	assert.Equal(t, hostedDID, gotUser.DID)
	assert.Equal(t, "2026-11-14", gotTerms)
	assert.False(t, gotAccepts.IsZero(), "acceptedAt must be set")
	assert.False(t, gotAccepts.Before(before), "acceptedAt %v is before the call started %v", gotAccepts, before)
	assert.False(t, gotAccepts.After(after), "acceptedAt %v is after the call returned %v", gotAccepts, after)

	assert.Empty(t, h.pds.requestsTo(requestEmailConfirmationPath),
		"createAccount must not ask the PDS for a confirmation email")

	h.resolver.AssertCalled(t, "Purge", mock.Anything, hostedHandle)
	h.resolver.AssertCalled(t, "Purge", mock.Anything, hostedDID)
}

// B8: a handle lookup that failed before the account existed is cached by the
// OAuth client's real CacheDirectory; signup must purge it so the next lookup
// reaches the base directory and finds the new DID, even when the users write
// failed.
func TestCreateHostedAccount_PurgesOAuthDirectoryNegativeCache(t *testing.T) {
	ctx := context.Background()
	base := &countingBaseDirectory{}
	// Constructed as in internal/atproto/oauth/client.go.
	cacheDir := indigoidentity.NewCacheDirectory(base, 100_000, time.Hour*24, time.Minute*2, time.Minute*5)

	_, err := cacheDir.LookupHandle(ctx, syntax.Handle(hostedHandle))
	require.ErrorIs(t, err, indigoidentity.ErrHandleNotFound)
	_, err = cacheDir.LookupHandle(ctx, syntax.Handle(hostedHandle))
	require.ErrorIs(t, err, indigoidentity.ErrHandleNotFound)
	require.Equal(t, 1, base.lookups(), "precondition: the not-found result is cached")

	h := newHostedSignupHarness(t, nil, http.StatusOK,
		WithOAuthDirectory(cacheDir))
	h.repo.On("CreateAccountWithTerms", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil, errors.New("connection reset"))

	_, _ = h.service.CreateHostedAccount(ctx, validHostedRequest())

	base.learn(&indigoidentity.Identity{
		DID:         syntax.DID(hostedDID),
		Handle:      syntax.Handle(hostedHandle),
		AlsoKnownAs: []string{"at://" + hostedHandle},
	})

	ident, err := cacheDir.LookupHandle(ctx, syntax.Handle(hostedHandle))
	require.NoError(t, err, "the cached not-found must have been purged by signup")
	assert.Equal(t, hostedDID, ident.DID.String())
	assert.Greater(t, base.lookups(), 1, "the lookup after signup must reach the base directory")
}

// B6: once the users row is written, signup creates the account's
// social.coves.actor.profile/self record on the PDS with the access token
// createAccount issued, and marks it seen. A failed profile write never fails
// the signup and marks nothing.
func TestCreateHostedAccount_WritesCovesProfileRecord(t *testing.T) {
	cases := []struct {
		name         string
		createStatus int
		getStatus    int
		wantMarked   bool
	}{
		{name: "profile record created", createStatus: http.StatusOK, wantMarked: true},
		{name: "profile record write fails and the record is absent", createStatus: http.StatusInternalServerError, getStatus: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostedSignupHarness(t, nil, http.StatusOK)
			h.repoWriteSucceeds()
			h.pds.answerProfileRecord(tc.createStatus, tc.getStatus)

			// createdAt is RFC 3339 without fractions, so the lower bound is
			// truncated to the second.
			before := time.Now().Truncate(time.Second)
			resp, err := h.service.CreateHostedAccount(context.Background(), validHostedRequest())
			after := time.Now()

			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.Equal(t, CreateHostedAccountResponse{DID: hostedDID, Handle: hostedHandle}, *resp)

			creates := h.pds.requestsTo(createRecordPath)
			require.Len(t, creates, 1, "one createRecord for the profile record")
			assert.Equal(t, "Bearer "+hostedAccessJwt, creates[0].Authorization)
			var body struct {
				Repo       string         `json:"repo"`
				Collection string         `json:"collection"`
				Rkey       string         `json:"rkey"`
				Record     map[string]any `json:"record"`
			}
			require.NoError(t, json.Unmarshal(creates[0].Body, &body))
			assert.Equal(t, hostedDID, body.Repo)
			assert.Equal(t, "social.coves.actor.profile", body.Collection)
			assert.Equal(t, "self", body.Rkey)
			require.Len(t, body.Record, 2, "the record holds exactly $type and createdAt: %v", body.Record)
			assert.Equal(t, "social.coves.actor.profile", body.Record["$type"])
			createdAtText, _ := body.Record["createdAt"].(string)
			createdAt, err := time.Parse(time.RFC3339, createdAtText)
			require.NoError(t, err, "createdAt %q must be RFC 3339", createdAtText)
			assert.False(t, createdAt.Before(before), "createdAt %v is before the call started %v", createdAt, before)
			assert.False(t, createdAt.After(after), "createdAt %v is after the call returned %v", createdAt, after)

			if tc.wantMarked {
				h.repo.AssertCalled(t, "MarkCovesProfileRecordSeen", mock.Anything, hostedDID, mock.Anything)
			} else {
				h.repo.AssertNotCalled(t, "MarkCovesProfileRecordSeen", mock.Anything, mock.Anything, mock.Anything)
			}
		})
	}
}

// B2 (DoD 1, 2): a good ticket creates the account and the users write is
// asked to record the email as verified exactly when a code was sent and
// matched. The ticket stays claimed.
func TestCreateHostedAccount_TicketVerificationReachesUsersWrite(t *testing.T) {
	cases := []struct {
		name         string
		verified     bool
		code         *string
		wantVerified bool
	}{
		{name: "code sent and matched", verified: true, code: ptrString(signupCode), wantVerified: true},
		{name: "verification skipped", verified: false, code: nil, wantVerified: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostedSignupHarness(t, nil, http.StatusOK)
			h.tickets.verified = tc.verified
			var gotVerified *bool
			h.repo.On("CreateAccountWithTerms", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) {
					v := args.Bool(4)
					gotVerified = &v
				}).
				Return(&User{DID: hostedDID, Handle: hostedHandle}, nil)
			req := validHostedRequest()
			req.EmailCode = tc.code

			resp, err := h.service.CreateHostedAccount(context.Background(), req)

			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.Equal(t, CreateHostedAccountResponse{DID: hostedDID, Handle: hostedHandle}, *resp)
			require.NotNil(t, gotVerified, "the users row must be written")
			assert.Equal(t, tc.wantVerified, *gotVerified, "emailVerified passed to CreateAccountWithTerms")
			claimed, releases, _ := h.tickets.state()
			assert.True(t, claimed, "a used ticket must stay claimed after the account is created")
			assert.Zero(t, releases, "a used ticket must not be released after success")
		})
	}
}

// B2 (DoD 3, 4, 5): every ticket refusal from Check comes back unchanged and
// stops the call before anything reaches the PDS, even when the handle is
// also invalid: the ticket is checked first.
func TestCreateHostedAccount_TicketRefusalReachesNoPDS(t *testing.T) {
	wrapped := fmt.Errorf("ticket lookup: %w", signupemail.ErrInvalidTicket)
	cases := []struct {
		name     string
		checkErr error
		handle   string
	}{
		{name: "invalid ticket", checkErr: signupemail.ErrInvalidTicket},
		{name: "wrapped invalid ticket", checkErr: wrapped},
		{name: "expired ticket", checkErr: signupemail.ErrExpiredTicket},
		{name: "wrong code", checkErr: signupemail.ErrInvalidCode},
		{name: "code required", checkErr: signupemail.ErrCodeRequired},
		{name: "code not expected", checkErr: signupemail.ErrCodeNotExpected},
		{name: "expired ticket with an invalid handle", checkErr: signupemail.ErrExpiredTicket, handle: "ab.coves.social"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostedSignupHarness(t, tc.checkErr, http.StatusOK)
			h.repoWriteSucceeds()
			req := validHostedRequest()
			if tc.handle != "" {
				req.Handle = tc.handle
			}

			resp, err := h.service.CreateHostedAccount(context.Background(), req)

			require.ErrorIs(t, err, tc.checkErr)
			assert.Nil(t, resp)
			assert.Equal(t, 0, h.pds.requestCount(), "the PDS must not be called after a ticket refusal")
		})
	}
}

// B2: a request whose Check passed but whose Claim lost the race to a
// concurrent request with the same ticket gets ErrInvalidTicket, reaches no
// PDS, and does not release the winner's claim.
func TestCreateHostedAccount_LostClaimRaceReachesNoPDS(t *testing.T) {
	h := newHostedSignupHarness(t, nil, http.StatusOK)
	h.repoWriteSucceeds()
	h.tickets.winnerClaimsAfterCheck = true

	resp, err := h.service.CreateHostedAccount(context.Background(), validHostedRequest())

	require.ErrorIs(t, err, signupemail.ErrInvalidTicket)
	assert.Nil(t, resp)
	assert.Equal(t, 0, h.pds.requestCount(), "the PDS must not be called after a lost claim")
	claimed, releases, cancelled := h.tickets.state()
	assert.True(t, claimed, "the winner's claim must survive")
	assert.Zero(t, releases+cancelled, "a lost claim must not release the ticket")
}

// B2 (DoD 6): a failure after the ticket was claimed that leaves no account
// releases the ticket and returns the original error, and the same ticket
// then creates the account.
func TestCreateHostedAccount_FailureAfterClaimReleasesTicket(t *testing.T) {
	cases := []struct {
		name    string
		arrange func(p *fakeSignupPDS)
		check   func(t *testing.T, err error)
	}{
		{
			name: "handle taken",
			arrange: func(p *fakeSignupPDS) {
				p.answerCreateAccount(http.StatusBadRequest, `{"error":"InvalidRequest","message":"Handle already taken: alice.coves.social"}`)
			},
			check: func(t *testing.T, err error) {
				var target *HandleNotAvailableError
				require.ErrorAs(t, err, &target)
			},
		},
		{
			name: "password refused",
			arrange: func(p *fakeSignupPDS) {
				p.answerCreateAccount(http.StatusBadRequest, `{"error":"InvalidRequest","message":"Password too long"}`)
			},
			check: func(t *testing.T, err error) {
				var target *WeakPasswordError
				require.ErrorAs(t, err, &target)
			},
		},
		{
			name: "email address not supported",
			arrange: func(p *fakeSignupPDS) {
				p.answerCreateAccount(http.StatusBadRequest, `{"error":"InvalidRequest","message":"This email address is not supported, please use a different email address"}`)
			},
			check: func(t *testing.T, err error) {
				var target *InvalidEmailError
				require.ErrorAs(t, err, &target)
			},
		},
		{
			name: "PDS server error",
			arrange: func(p *fakeSignupPDS) {
				p.answerCreateAccount(http.StatusBadGateway, `{"error":"InternalServerError","message":"upstream failed"}`)
			},
			check: func(t *testing.T, err error) {
				require.Error(t, err)
			},
		},
		{
			name:    "invite mint failure",
			arrange: func(p *fakeSignupPDS) { p.answerInvite(http.StatusInternalServerError) },
			check: func(t *testing.T, err error) {
				var target *InviteMintError
				require.ErrorAs(t, err, &target)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostedSignupHarness(t, nil, http.StatusOK)
			h.repoWriteSucceeds()
			tc.arrange(h.pds)

			resp, err := h.service.CreateHostedAccount(context.Background(), validHostedRequest())

			tc.check(t, err)
			assert.Nil(t, resp)
			claimed, releases, _ := h.tickets.state()
			assert.False(t, claimed, "the ticket must be free again after a failure that left no account")
			assert.Equal(t, 1, releases, "the ticket must be released once after a failure that left no account")

			h.pds.answerCreateAccount(http.StatusOK, "")
			h.pds.answerInvite(http.StatusOK)
			resp, err = h.service.CreateHostedAccount(context.Background(), validHostedRequest())

			require.NoError(t, err, "the released ticket must create the account on the next call")
			require.NotNil(t, resp)
			assert.Equal(t, CreateHostedAccountResponse{DID: hostedDID, Handle: hostedHandle}, *resp)
		})
	}
}

// B2: a failure after the claim while the request's context is already
// cancelled still releases the ticket, because the release does not run on
// the request's context; the same ticket then creates the account.
func TestCreateHostedAccount_ReleaseSurvivesRequestCancellation(t *testing.T) {
	h := newHostedSignupHarness(t, nil, http.StatusOK)
	h.repoWriteSucceeds()
	h.pds.answerCreateAccount(http.StatusBadGateway, `{"error":"InternalServerError","message":"upstream failed"}`)
	entered, gate := h.pds.gateCreateAccount()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := h.service.CreateHostedAccount(ctx, validHostedRequest())
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("CreateHostedAccount returned %v before reaching createAccount", err)
	}
	cancel()
	close(gate)
	require.Error(t, <-done)

	claimed, releases, cancelled := h.tickets.state()
	assert.False(t, claimed, "the ticket must be free again after a failure on a cancelled request")
	assert.Equal(t, 1, releases, "the release must run on a context that is not cancelled")
	assert.Zero(t, cancelled, "the release must not run on the cancelled request context")

	h.pds.ungateCreateAccount()
	h.pds.answerCreateAccount(http.StatusOK, "")
	resp, err := h.service.CreateHostedAccount(context.Background(), validHostedRequest())
	require.NoError(t, err, "the released ticket must create the account on the next call")
	require.NotNil(t, resp)
}

// B2 (DoD 7): when the PDS refuses the email as taken, or the account exists
// but its setup is incomplete (including a 200 answer that cannot be used),
// the ticket stays claimed. A verified email
// that is taken answers ErrEmailAlreadyRegistered; an unverified one keeps
// the generic refusal.
func TestCreateHostedAccount_TicketKeptWhenAccountOrEmailExists(t *testing.T) {
	const emailTaken = `{"error":"InvalidRequest","message":"Email already taken"}`
	cases := []struct {
		name     string
		verified bool
		code     *string
		arrange  func(h *hostedSignupHarness)
		check    func(t *testing.T, err error)
	}{
		{
			name:     "verified email taken",
			verified: true,
			code:     ptrString(signupCode),
			arrange: func(h *hostedSignupHarness) {
				h.repoWriteSucceeds()
				h.pds.answerCreateAccount(http.StatusBadRequest, emailTaken)
			},
			check: func(t *testing.T, err error) { require.ErrorIs(t, err, ErrEmailAlreadyRegistered) },
		},
		{
			name:     "unverified email taken",
			verified: false,
			arrange: func(h *hostedSignupHarness) {
				h.repoWriteSucceeds()
				h.pds.answerCreateAccount(http.StatusBadRequest, emailTaken)
			},
			check: func(t *testing.T, err error) { require.ErrorIs(t, err, ErrAccountDetailsNotAccepted) },
		},
		{
			name:     "account setup incomplete",
			verified: true,
			code:     ptrString(signupCode),
			arrange: func(h *hostedSignupHarness) {
				h.repo.On("CreateAccountWithTerms", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Return(nil, errors.New("connection reset"))
			},
			check: func(t *testing.T, err error) {
				var target *AccountSetupIncompleteError
				require.ErrorAs(t, err, &target)
			},
		},
		{
			name:     "success answer that cannot be parsed",
			verified: true,
			code:     ptrString(signupCode),
			arrange: func(h *hostedSignupHarness) {
				h.pds.answerCreateAccount(http.StatusOK, `{"did":`)
			},
			check: func(t *testing.T, err error) {
				var target *AccountSetupIncompleteError
				require.ErrorAs(t, err, &target)
			},
		},
		{
			name:     "success answer missing did, handle or accessJwt",
			verified: true,
			code:     ptrString(signupCode),
			arrange: func(h *hostedSignupHarness) {
				h.pds.answerCreateAccount(http.StatusOK, `{"handle":"`+hostedHandle+`"}`)
			},
			check: func(t *testing.T, err error) {
				var target *AccountSetupIncompleteError
				require.ErrorAs(t, err, &target)
			},
		},
		{
			name:     "non-200 success answer that cannot be parsed",
			verified: true,
			code:     ptrString(signupCode),
			arrange: func(h *hostedSignupHarness) {
				h.pds.answerCreateAccount(http.StatusCreated, `{"did":`)
			},
			check: func(t *testing.T, err error) {
				var target *AccountSetupIncompleteError
				require.ErrorAs(t, err, &target)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostedSignupHarness(t, nil, http.StatusOK)
			h.tickets.verified = tc.verified
			tc.arrange(h)
			req := validHostedRequest()
			req.EmailCode = tc.code

			resp, err := h.service.CreateHostedAccount(context.Background(), req)

			tc.check(t, err)
			assert.Nil(t, resp)
			claimed, releases, cancelled := h.tickets.state()
			assert.True(t, claimed, "the ticket must stay claimed")
			assert.Zero(t, releases+cancelled, "the ticket must not be released")
		})
	}
}

// B2: without a ticket store the create-account call is not configured.
func TestCreateHostedAccount_NoTicketStoreIsSignupDisabled(t *testing.T) {
	pds := startFakeSignupPDS(t, http.StatusOK)
	service := NewUserService(new(MockUserRepository), nil, pds.server.URL, nil, "admin-pw",
		WithInstanceDomain("coves.social"))

	resp, err := service.CreateHostedAccount(context.Background(), validHostedRequest())

	require.ErrorIs(t, err, ErrSignupDisabled)
	assert.Nil(t, resp)
	assert.Equal(t, 0, pds.requestCount(), "the PDS must not be called when signup is disabled")
}

// Users and communities share the instance's handle namespace. A legacy
// community holds c-{name}, so the PDS would hand a user the bare {name}
// handle; the community-name check refuses it before the ticket is claimed.
func TestCreateHostedAccount_RefusesACommunityName(t *testing.T) {
	var asked []string
	check := func(_ context.Context, name string) (bool, error) {
		asked = append(asked, name)
		return true, nil
	}
	h := newHostedSignupHarness(t, nil, http.StatusOK, WithCommunityNameCheck(check))

	resp, err := h.service.CreateHostedAccount(context.Background(), validHostedRequest())

	var notAvailable *HandleNotAvailableError
	require.ErrorAs(t, err, &notAvailable)
	assert.Nil(t, resp)
	assert.Equal(t, []string{strings.TrimSuffix(hostedHandle, ".coves.social")}, asked,
		"the check is asked about the name in front of the instance domain")
	assert.Equal(t, 0, h.pds.requestCount(), "the PDS must not be called for a community's name")
	claimed, _, _ := h.tickets.state()
	assert.False(t, claimed, "a refused name must not claim the ticket")
}

func TestCreateHostedAccount_CommunityNameCheckFailureIsAnError(t *testing.T) {
	check := func(context.Context, string) (bool, error) { return false, errors.New("database is down") }
	h := newHostedSignupHarness(t, nil, http.StatusOK, WithCommunityNameCheck(check))

	resp, err := h.service.CreateHostedAccount(context.Background(), validHostedRequest())

	require.Error(t, err)
	var notAvailable *HandleNotAvailableError
	assert.False(t, errors.As(err, &notAvailable), "a failed check is not an answer")
	assert.Nil(t, resp)
	assert.Equal(t, 0, h.pds.requestCount())
}

// A configured instance domain with a stray dot still strips to the bare name:
// otherwise the check is asked about the whole handle and answers "free".
func TestCreateHostedAccount_CommunityNameCheckIgnoresAStrayDotInTheDomain(t *testing.T) {
	var asked []string
	check := func(_ context.Context, name string) (bool, error) {
		asked = append(asked, name)
		return true, nil
	}
	h := newHostedSignupHarness(t, nil, http.StatusOK, WithCommunityNameCheck(check), WithInstanceDomain("coves.social."))

	_, err := h.service.CreateHostedAccount(context.Background(), validHostedRequest())

	var notAvailable *HandleNotAvailableError
	require.ErrorAs(t, err, &notAvailable)
	assert.Equal(t, []string{strings.TrimSuffix(hostedHandle, ".coves.social")}, asked)
}

// The older social.coves.actor.signup path refuses a community's name too.
func TestRegisterAccount_RefusesACommunityName(t *testing.T) {
	var asked []string
	check := func(_ context.Context, name string) (bool, error) {
		asked = append(asked, name)
		return true, nil
	}
	h := newHostedSignupHarness(t, nil, http.StatusOK, WithCommunityNameCheck(check))

	resp, err := h.service.RegisterAccount(context.Background(), RegisterAccountRequest{
		Handle: hostedHandle, Email: emailSentinel, Password: passwordSentinel,
	})

	var notAvailable *HandleNotAvailableError
	require.ErrorAs(t, err, &notAvailable)
	assert.Nil(t, resp)
	assert.Equal(t, []string{strings.TrimSuffix(hostedHandle, ".coves.social")}, asked)
	assert.Equal(t, 0, h.pds.requestCount(), "the PDS must not be called for a community's name")
}
