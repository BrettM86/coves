package user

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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/config"
	"Coves/internal/core/emailbudget"
	"Coves/internal/core/emailverification"
	"Coves/internal/core/mailer"

	oauthlib "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	verificationTestDID     = "did:plc:emailverifyhandler"
	verificationHashSecret  = "signup-test-cursor-secret-0123456789"
	verificationHostedPDS   = "https://pds.coves.me"
	verificationOtherPDS    = "https://pds.example.net"
	verificationAddress     = "verify-sentinel-7qm@example.com"
	requestVerificationPath = "/xrpc/social.coves.actor.requestEmailVerification"
	confirmVerificationPath = "/xrpc/social.coves.actor.confirmEmailVerification"
)

// verificationNow is the fixed clock every verification test runs at.
var verificationNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// verificationIsCovesPDS is the production matcher: coves.me plus pds.coves.me.
var verificationIsCovesPDS = config.PDSConfig{
	URL:            "https://coves.me",
	AdditionalURLs: []string{"https://pds.coves.me"},
}.IsCovesPDS

var sixDigitCode = regexp.MustCompile(`\b[0-9]{6}\b`)

// pendingVerificationCode is one SavePendingCode call.
type pendingVerificationCode struct {
	did       string
	codeHash  string
	expiresAt time.Time
}

// fakeVerificationRepository keeps verification rows and pending codes in
// memory. ConfirmCode treats a code whose expiry is not after now as expired
// and otherwise compares the stored hash with the submitted one, unless
// confirmErr is set, which it answers instead.
type fakeVerificationRepository struct {
	mu            sync.Mutex
	verified      map[string][]string
	pending       map[string]pendingVerificationCode
	saved         []pendingVerificationCode
	confirmHashes []string
	confirmErr    error
	calls         int
}

func newFakeVerificationRepository() *fakeVerificationRepository {
	return &fakeVerificationRepository{
		verified: map[string][]string{},
		pending:  map[string]pendingVerificationCode{},
	}
}

func (r *fakeVerificationRepository) VerifiedMethods(_ context.Context, did string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return append([]string{}, r.verified[did]...), nil
}

func (r *fakeVerificationRepository) SavePendingCode(_ context.Context, did, codeHash string, expiresAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	code := pendingVerificationCode{did: did, codeHash: codeHash, expiresAt: expiresAt}
	r.saved = append(r.saved, code)
	r.pending[did] = code
	return nil
}

func (r *fakeVerificationRepository) ConfirmCode(_ context.Context, did, codeHash string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.confirmHashes = append(r.confirmHashes, codeHash)
	if r.confirmErr != nil {
		return r.confirmErr
	}
	pending, ok := r.pending[did]
	if !ok || !pending.expiresAt.After(now) {
		return emailverification.ErrExpiredCode
	}
	if pending.codeHash != codeHash {
		return emailverification.ErrInvalidCode
	}
	delete(r.pending, did)
	r.verified[did] = append(r.verified[did], emailverification.MethodEmail)
	return nil
}

// pendingFor returns the DID's pending code and whether one exists.
func (r *fakeVerificationRepository) pendingFor(did string) (pendingVerificationCode, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	code, ok := r.pending[did]
	return code, ok
}

// savedCodes returns every SavePendingCode call so far.
func (r *fakeVerificationRepository) savedCodes() []pendingVerificationCode {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.saved)
}

func (r *fakeVerificationRepository) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// fakeAccountEmailReader answers every DID with address, or err.
type fakeAccountEmailReader struct {
	mu      sync.Mutex
	address string
	err     error
	dids    []string
}

func (f *fakeAccountEmailReader) AccountEmail(_ context.Context, did string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dids = append(f.dids, did)
	if f.err != nil {
		return "", f.err
	}
	return f.address, nil
}

func (f *fakeAccountEmailReader) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.dids)
}

// fakeVerificationBudget records each Spend key and answers err.
type fakeVerificationBudget struct {
	mu   sync.Mutex
	err  error
	keys []string
}

func (b *fakeVerificationBudget) Spend(_ context.Context, key string, _ time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.keys = append(b.keys, key)
	return b.err
}

func (b *fakeVerificationBudget) spends() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.keys)
}

// fakeVerificationMailer records each message and answers err.
type fakeVerificationMailer struct {
	mu       sync.Mutex
	err      error
	messages []mailer.Message
}

func (m *fakeVerificationMailer) Send(_ context.Context, msg mailer.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = append(m.messages, msg)
	return m.err
}

func (m *fakeVerificationMailer) sent() []mailer.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.messages)
}

// verificationHarness is the handler driven through the real
// emailverification.Service on fakes and a clock that starts at
// verificationNow and moves only when a test sets now.
type verificationHarness struct {
	now     time.Time
	repo    *fakeVerificationRepository
	reader  *fakeAccountEmailReader
	budget  *fakeVerificationBudget
	mail    *fakeVerificationMailer
	service *emailverification.Service
	handler *EmailVerificationHandler
}

func newVerificationHarness(t *testing.T) *verificationHarness {
	t.Helper()
	h := &verificationHarness{
		now:    verificationNow,
		repo:   newFakeVerificationRepository(),
		reader: &fakeAccountEmailReader{address: verificationAddress},
		budget: &fakeVerificationBudget{},
		mail:   &fakeVerificationMailer{},
	}
	h.service = emailverification.NewService(verificationIsCovesPDS, h.repo, h.reader, h.budget, h.mail,
		verificationHashSecret, emailverification.WithClock(func() time.Time { return h.now }))
	h.handler = NewEmailVerificationHandler(h.service)
	return h
}

// assertNothingTouched fails when the reader, budget, mailer or repository
// was used.
func (h *verificationHarness) assertNothingTouched(t *testing.T) {
	t.Helper()
	assert.Empty(t, h.reader.calls(), "the PDS email reader must not be called")
	assert.Empty(t, h.budget.spends(), "the email budget must not be spent")
	assert.Empty(t, h.mail.sent(), "no email may be sent")
	assert.Zero(t, h.repo.callCount(), "the verification repository must not be touched")
}

// earlierPendingCode is a code delivered by an earlier request, still valid.
var earlierPendingCode = pendingVerificationCode{
	did:       verificationTestDID,
	codeHash:  "aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11",
	expiresAt: verificationNow.Add(10 * time.Minute),
}

// seedEarlierPendingCode stores earlierPendingCode as the DID's pending code
// without going through SavePendingCode, so saved stays empty.
func (h *verificationHarness) seedEarlierPendingCode() {
	h.repo.mu.Lock()
	defer h.repo.mu.Unlock()
	h.repo.pending[verificationTestDID] = earlierPendingCode
}

// assertEarlierPendingCodeKept fails when a pending code was saved or the
// earlier pending code was replaced or removed.
func (h *verificationHarness) assertEarlierPendingCodeKept(t *testing.T) {
	t.Helper()
	assert.Empty(t, h.repo.savedCodes(), "no pending code may be saved")
	pending, ok := h.repo.pendingFor(verificationTestDID)
	assert.True(t, ok, "the earlier pending code must remain")
	assert.Equal(t, earlierPendingCode, pending, "the earlier pending code must be unchanged")
}

// verificationSession is a session on hostURL holding only the base scopes:
// no email scope.
func verificationSession(hostURL string) *oauthlib.ClientSessionData {
	return &oauthlib.ClientSessionData{
		AccountDID:  syntax.DID(verificationTestDID),
		SessionID:   "verification-session-id",
		HostURL:     hostURL,
		AccessToken: "verification-access-token",
		Scopes:      []string{"atproto", "transition:generic"},
	}
}

// verificationProcedure is one of the two endpoints, driven the same way.
type verificationProcedure struct {
	name string
	path string
	body string
	call func(*EmailVerificationHandler, http.ResponseWriter, *http.Request)
}

var verificationProcedures = []verificationProcedure{
	{
		name: "requestEmailVerification",
		path: requestVerificationPath,
		call: (*EmailVerificationHandler).HandleRequestEmailVerification,
	},
	{
		name: "confirmEmailVerification",
		path: confirmVerificationPath,
		body: `{"code":"123456"}`,
		call: (*EmailVerificationHandler).HandleConfirmEmailVerification,
	},
}

var (
	requestProcedure = verificationProcedures[0]
	confirmProcedure = verificationProcedures[1]
)

// serveVerification sends one POST through the handler; a nil session sends
// it without an OAuth session.
func serveVerification(t *testing.T, handler *EmailVerificationHandler, procedure verificationProcedure, body string, session *oauthlib.ClientSessionData) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(http.MethodPost, procedure.path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if session != nil {
		req = setTestOAuthSession(req, session.AccountDID.String(), session)
	}
	rec := httptest.NewRecorder()
	procedure.call(handler, rec, req)
	return rec
}

// xrpcErrorName decodes the XRPC error envelope's error name.
func xrpcErrorName(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var envelope struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope), "body %q is not an XRPC error envelope", rec.Body.String())
	return envelope.Error
}

// mailedCode returns the 6-digit code in the one message sent.
func mailedCode(t *testing.T, mail *fakeVerificationMailer) string {
	t.Helper()
	sent := mail.sent()
	require.Len(t, sent, 1, "exactly one verification email must be sent")
	code := sixDigitCode.FindString(sent[0].Body)
	require.NotEmpty(t, code, "the email body must carry a 6-digit code")
	return code
}

// DoD 1, 2, 6: a hosted, unverified account with no email scope requests a
// code, gets one Coves email at the PDS address, and confirms with it.
func TestEmailVerification_RequestThenConfirmWithoutEmailScope(t *testing.T) {
	h := newVerificationHarness(t)
	session := verificationSession(verificationHostedPDS)

	rec := serveVerification(t, h.handler, requestProcedure, "", session)

	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	assert.JSONEq(t, `{}`, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), verificationAddress, "the response must not carry the address")
	assert.Equal(t, []string{verificationTestDID}, h.reader.calls(), "the address is read once, by DID")
	assert.Equal(t, []string{verificationTestDID}, h.budget.spends(), "the budget is spent once on the DID key")
	sent := h.mail.sent()
	require.Len(t, sent, 1, "exactly one verification email must be sent")
	assert.Equal(t, verificationAddress, sent[0].To)
	code := mailedCode(t, h.mail)

	require.Len(t, h.repo.saved, 1, "one pending code must be stored")
	saved := h.repo.saved[0]
	assert.Equal(t, verificationTestDID, saved.did)
	assert.Regexp(t, `^[0-9a-f]{64}$`, saved.codeHash, "the stored code must be a 64-character lowercase hex hash")
	assert.NotEqual(t, code, saved.codeHash, "the plain code must not be stored")
	assert.True(t, time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC).Equal(saved.expiresAt),
		"expiry = %v, want 2026-12-01T10:15:00Z", saved.expiresAt)

	rec = serveVerification(t, h.handler, confirmProcedure, `{"code":"`+code+`"}`, session)

	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	assert.JSONEq(t, `{}`, rec.Body.String())
	methods, err := h.repo.VerifiedMethods(context.Background(), verificationTestDID)
	require.NoError(t, err)
	assert.Equal(t, []string{"email"}, methods, "the email verification must be recorded for the DID")
	assert.Equal(t, []string{verificationTestDID}, h.reader.calls(), "confirming must not read the address from the PDS")
	assert.Equal(t, []string{verificationTestDID}, h.budget.spends(), "confirming must not spend budget")
	assert.Len(t, h.mail.sent(), 1, "confirming must not send email")
}

// DoD 3: an account on another PDS is refused on both endpoints before
// anything is touched.
func TestEmailVerification_OtherPDSIsNotHosted(t *testing.T) {
	for _, procedure := range verificationProcedures {
		t.Run(procedure.name, func(t *testing.T) {
			h := newVerificationHarness(t)

			rec := serveVerification(t, h.handler, procedure, procedure.body, verificationSession(verificationOtherPDS))

			assert.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, "AccountNotHosted", xrpcErrorName(t, rec))
			h.assertNothingTouched(t)
		})
	}
}

// DoD 4: a refused budget answers 429, sends nothing and keeps the earlier
// pending code.
func TestRequestEmailVerification_BudgetRefusals(t *testing.T) {
	tests := []struct {
		name      string
		budgetErr error
		wantError string
	}{
		{"daily budget exhausted", emailbudget.ErrDailyBudgetExhausted, "EmailBudgetExhausted"},
		{"account limit reached", emailbudget.ErrAccountLimitReached, "RateLimitExceeded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newVerificationHarness(t)
			h.seedEarlierPendingCode()
			h.budget.err = tt.budgetErr

			rec := serveVerification(t, h.handler, requestProcedure, "", verificationSession(verificationHostedPDS))

			assert.Equal(t, http.StatusTooManyRequests, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, tt.wantError, xrpcErrorName(t, rec))
			assert.Equal(t, []string{verificationTestDID}, h.budget.spends(), "the refusal comes from the DID-keyed budget")
			assert.Empty(t, h.mail.sent(), "a refused budget sends no email")
			h.assertEarlierPendingCodeKept(t)
		})
	}
}

// DoD 5: an already verified account is refused on both endpoints without
// spending budget or sending email.
func TestEmailVerification_AlreadyVerified(t *testing.T) {
	for _, procedure := range verificationProcedures {
		t.Run(procedure.name, func(t *testing.T) {
			h := newVerificationHarness(t)
			h.repo.verified[verificationTestDID] = []string{"email"}

			rec := serveVerification(t, h.handler, procedure, procedure.body, verificationSession(verificationHostedPDS))

			assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, "EmailAlreadyVerified", xrpcErrorName(t, rec))
			assert.Empty(t, h.budget.spends(), "an already verified account spends no budget")
			assert.Empty(t, h.mail.sent(), "an already verified account gets no email")
		})
	}
}

// DoD 7: the repository's verdict on a submitted code reaches the client.
// An unknown body field is ignored rather than refused.
func TestConfirmEmailVerification_CodeRefusals(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		confirmErr error
		wantError  string
	}{
		{"wrong code", `{"code":"123456"}`, emailverification.ErrInvalidCode, "InvalidEmailCode"},
		{"expired, voided or no pending code", `{"code":"123456"}`, emailverification.ErrExpiredCode, "ExpiredEmailCode"},
		{"wrapped expired code", `{"code":"123456"}`, fmt.Errorf("confirming: %w", emailverification.ErrExpiredCode), "ExpiredEmailCode"},
		{"unknown field is ignored", `{"code":"123456","extra":true}`, nil, "ExpiredEmailCode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newVerificationHarness(t)
			h.repo.confirmErr = tt.confirmErr

			rec := serveVerification(t, h.handler, confirmProcedure, tt.body, verificationSession(verificationHostedPDS))

			assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, tt.wantError, xrpcErrorName(t, rec))
			assert.Empty(t, h.reader.calls(), "confirming must not read the address from the PDS")
			assert.Empty(t, h.budget.spends(), "confirming must not spend budget")
		})
	}
}

// DoD 7: a missing, empty or unreadable code is an invalid request that
// never reaches the repository.
func TestConfirmEmailVerification_MissingCodeIsInvalidRequest(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"no code field", `{}`},
		{"empty code", `{"code":""}`},
		{"malformed JSON", `{"code":`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newVerificationHarness(t)

			rec := serveVerification(t, h.handler, confirmProcedure, tt.body, verificationSession(verificationHostedPDS))

			assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, "InvalidRequest", xrpcErrorName(t, rec))
			assert.Empty(t, h.repo.confirmHashes, "no code may be checked without one")
		})
	}
}

// DoD 8: without an OAuth session both endpoints answer 401.
func TestEmailVerification_NoSessionIsAuthenticationRequired(t *testing.T) {
	for _, procedure := range verificationProcedures {
		t.Run(procedure.name, func(t *testing.T) {
			h := newVerificationHarness(t)

			rec := serveVerification(t, h.handler, procedure, procedure.body, nil)

			assert.Equal(t, http.StatusUnauthorized, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, "AuthenticationRequired", xrpcErrorName(t, rec))
			h.assertNothingTouched(t)
		})
	}
}

// DoD 8: when the PDS cannot supply the address, the request answers 502
// without spending budget or sending email, including on a PDS timeout.
func TestRequestEmailVerification_EmailReaderFailureIsUpstreamFailure(t *testing.T) {
	tests := []struct {
		name      string
		readerErr error
	}{
		{"PDS refuses the admin read", errors.New("getAccountInfo: status 500")},
		{"PDS read times out", fmt.Errorf("getAccountInfo: %w", context.DeadlineExceeded)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newVerificationHarness(t)
			h.seedEarlierPendingCode()
			h.reader.err = tt.readerErr

			rec := serveVerification(t, h.handler, requestProcedure, "", verificationSession(verificationHostedPDS))

			assert.Equal(t, http.StatusBadGateway, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, "UpstreamFailure", xrpcErrorName(t, rec))
			assert.Empty(t, h.budget.spends(), "a failed address read spends no budget")
			assert.Empty(t, h.mail.sent(), "a failed address read sends no email")
			h.assertEarlierPendingCodeKept(t)
		})
	}
}

// A send the relay refuses answers 502 and leaves the code from the earlier,
// delivered email pending, so the user can still confirm with it.
func TestRequestEmailVerification_SendFailureKeepsEarlierCode(t *testing.T) {
	tests := []struct {
		name    string
		sendErr error
	}{
		{"relay unreachable", fmt.Errorf("sending: %w", mailer.ErrRelayUnreachable)},
		{"recipient rejected", fmt.Errorf("sending: %w", mailer.ErrRecipientRejected)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newVerificationHarness(t)
			h.seedEarlierPendingCode()
			h.mail.err = tt.sendErr

			rec := serveVerification(t, h.handler, requestProcedure, "", verificationSession(verificationHostedPDS))

			assert.Equal(t, http.StatusBadGateway, rec.Code, "body: %s", rec.Body.String())
			assert.Len(t, h.mail.sent(), 1, "the send was attempted once")
			h.assertEarlierPendingCodeKept(t)
		})
	}
}

// Q-02a: a mailed code is valid for 15 minutes from the request, measured on
// the service clock. At 10:15 or later the code is expired.
func TestConfirmEmailVerification_CodeExpiresAfterLifetime(t *testing.T) {
	tests := []struct {
		name       string
		confirmAt  time.Time
		wantStatus int
		wantError  string
	}{
		{"one second before expiry", verificationNow.Add(emailverification.CodeLifetime - time.Second), http.StatusOK, ""},
		{"at expiry", verificationNow.Add(emailverification.CodeLifetime), http.StatusBadRequest, "ExpiredEmailCode"},
		{"after expiry", verificationNow.Add(emailverification.CodeLifetime + time.Minute), http.StatusBadRequest, "ExpiredEmailCode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newVerificationHarness(t)
			session := verificationSession(verificationHostedPDS)
			rec := serveVerification(t, h.handler, requestProcedure, "", session)
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
			code := mailedCode(t, h.mail)

			h.now = tt.confirmAt
			rec = serveVerification(t, h.handler, confirmProcedure, `{"code":"`+code+`"}`, session)

			require.Equal(t, tt.wantStatus, rec.Code, "body: %s", rec.Body.String())
			if tt.wantError != "" {
				assert.Equal(t, tt.wantError, xrpcErrorName(t, rec))
				assert.Empty(t, h.repo.verified[verificationTestDID], "an expired code must not verify the email")
			}
		})
	}
}

// The submitted code reaches the repository as the keyed hash
// hex(HMAC-SHA-256(secret, "coves.email-verification.code.v1" || 0x00 || code)),
// computed independently with openssl.
func TestConfirmEmailVerification_SubmitsTheKeyedHash(t *testing.T) {
	h := newVerificationHarness(t)

	rec := serveVerification(t, h.handler, confirmProcedure, `{"code":"042917"}`, verificationSession(verificationHostedPDS))

	assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, []string{"57fbae0e1809b7fd0711d1a9ab6747eeb30e3d8ba593a879190c9210051079bb"}, h.repo.confirmHashes)
}

// verificationLogBuffer collects log output from any goroutine.
type verificationLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *verificationLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *verificationLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureVerificationLogs sends slog's default logger and the standard log
// package to one buffer for the rest of the test. Tests that use it must not
// run in parallel.
func captureVerificationLogs(t *testing.T) *verificationLogBuffer {
	t.Helper()
	buf := &verificationLogBuffer{}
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

// DoD 11: across success and failure outcomes, no log line carries the
// address or the mailed code. Not parallel: it captures the global loggers.
func TestEmailVerification_LogsCarryNoAddressOrCode(t *testing.T) {
	logs := captureVerificationLogs(t)
	session := verificationSession(verificationHostedPDS)

	// Success: the code is mailed, and kept to search the logs for.
	h := newVerificationHarness(t)
	rec := serveVerification(t, h.handler, requestProcedure, "", session)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	code := mailedCode(t, h.mail)

	// A wrong code against the pending one.
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	rec = serveVerification(t, h.handler, confirmProcedure, `{"code":"`+wrong+`"}`, session)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())

	// A confirm body with the address as an unknown key, and a malformed one.
	serveVerification(t, h.handler, confirmProcedure, `{"code":"123456",`+`"`+verificationAddress+`":true}`, session)
	serveVerification(t, h.handler, confirmProcedure, `{"code":"123456","`+verificationAddress+`":tru`, session)

	// The correct code.
	rec = serveVerification(t, h.handler, confirmProcedure, `{"code":"`+code+`"}`, session)
	assert.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	// The PDS cannot supply the address.
	readerFails := newVerificationHarness(t)
	readerFails.reader.err = errors.New("getAccountInfo: status 500")
	serveVerification(t, readerFails.handler, requestProcedure, "", session)

	// The mailer refuses the message.
	mailerFails := newVerificationHarness(t)
	mailerFails.mail.err = fmt.Errorf("sending: %w", mailer.ErrRecipientRejected)
	rec = serveVerification(t, mailerFails.handler, requestProcedure, "", session)
	assert.Equal(t, http.StatusBadGateway, rec.Code, "body: %s", rec.Body.String())
	failedCode := mailedCode(t, mailerFails.mail)

	out := logs.String()
	assert.NotContains(t, out, verificationAddress, "logs must not carry the email address")
	// Word boundaries keep a code from matching inside a longer number such
	// as a nanosecond timestamp.
	assert.NotRegexp(t, `\b`+code+`\b`, out, "logs must not carry the mailed code")
	assert.NotRegexp(t, `\b`+failedCode+`\b`, out, "logs must not carry the code of a failed send")
}
