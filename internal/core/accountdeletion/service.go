// Package accountdeletion deletes a Coves-hosted account on its PDS and then
// erases the AppView's copy.
//
// Step one (RequestCode) opens a short-lived password session on the PDS,
// asks it to email an account deletion code and revokes the session. Step two
// (DeleteAccount) sends the DID, the password and the code to the PDS's
// unauthenticated deleteAccount procedure, then erases the AppView data.
//
// Passwords, codes and tokens are never logged, stored or included in a
// returned error string.
package accountdeletion

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	covesoauth "Coves/internal/atproto/oauth"
	"Coves/internal/core/emailbudget"
	"Coves/internal/core/users"

	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
)

var (
	ErrNotCovesHosted   = errors.New("account is not hosted on a Coves PDS")
	ErrWrongPassword    = errors.New("wrong password")
	ErrAppPassword      = errors.New("app password cannot delete the account")
	ErrAccountTakenDown = errors.New("account is taken down")
	ErrInvalidCode      = errors.New("invalid or expired deletion code")
	ErrAttemptLimit     = errors.New("too many failed attempts")
	ErrEmailRateLimited = errors.New("deletion email rate limited")
	// ErrErasureIncomplete means the PDS deleted the account but the AppView
	// erasure failed. Submitting step two again finishes the erasure.
	ErrErasureIncomplete = errors.New("PDS account deleted but AppView erasure failed")
)

const (
	// maxFailedAttempts failures of one kind inside attemptWindow block the
	// next attempt for that DID without contacting the PDS.
	maxFailedAttempts = 5
	attemptWindow     = time.Hour

	// revokeTimeout bounds the session revocation, which runs even after the
	// request context is cancelled.
	revokeTimeout = 5 * time.Second
	// eraseTimeout bounds the AppView erasure, which runs even after the
	// request context is cancelled once the PDS has deleted the account.
	eraseTimeout = 30 * time.Second

	userAgent = "Coves-AppView"
)

// Eraser removes the AppView's data for a DID. users.UserService satisfies it.
type Eraser interface {
	DeleteAccount(ctx context.Context, did string) error
}

// Option configures a Service.
type Option func(*Service)

// Service runs the two-step PDS account deletion.
type Service struct {
	isCovesPDS func(origin string) bool
	budget     emailbudget.Budget
	eraser     Eraser
	now        func() time.Time

	// allowPrivateHosts stands the SSRF guard down; reachable only through
	// WithPrivateHostsAllowed.
	allowPrivateHosts bool
	httpClient        *http.Client

	attempts *attemptLimiter
}

// NewService builds a Service. isCovesPDS decides whether a session's PDS
// origin is a Coves PDS; budget is spent once per deletion email; eraser
// removes the AppView copy after the PDS deletes the account.
func NewService(isCovesPDS func(origin string) bool, budget emailbudget.Budget, eraser Eraser, opts ...Option) *Service {
	s := &Service{
		isCovesPDS: isCovesPDS,
		budget:     budget,
		eraser:     eraser,
		now:        time.Now,
		attempts:   newAttemptLimiter(),
	}
	for _, opt := range opts {
		opt(s)
	}
	s.httpClient = covesoauth.NewSSRFSafeHTTPClient(covesoauth.PrivateAddressOptions(s.allowPrivateHosts)...)
	return s
}

// WithClock injects the clock.
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// WithPrivateHostsAllowed allows PDS hosts on private addresses. Only tests
// and dev/CI wiring (app.allowPrivateHosts in cmd/server) pass it.
func WithPrivateHostsAllowed() Option { // coves:allow-ssrf-hatch: this IS the hatch itself; the name is the contract
	return func(s *Service) { s.allowPrivateHosts = true }
}

// PrivateHostOptions returns WithPrivateHostsAllowed when allowPrivate is
// set, and nothing otherwise. Wiring passes its dev-gated boolean here rather
// than calling the hatch directly.
func PrivateHostOptions(allowPrivate bool) []Option {
	if !allowPrivate {
		return nil
	}
	return []Option{WithPrivateHostsAllowed()} // coves:allow-ssrf-hatch: the gate helper allow-branch; its false branch returns nothing
}

// CovesHosted reports whether the session's PDS is a Coves PDS.
func (s *Service) CovesHosted(session *oauth.ClientSessionData) bool {
	_, ok := s.covesHost(session)
	return ok
}

// covesHost returns the origin of the session's PDS when it is a Coves PDS.
func (s *Service) covesHost(session *oauth.ClientSessionData) (string, bool) {
	if session == nil || s.isCovesPDS == nil {
		return "", false
	}
	host, err := url.Parse(session.HostURL)
	if err != nil || host.Scheme == "" || host.Host == "" {
		return "", false
	}
	origin := host.Scheme + "://" + host.Host
	if !s.isCovesPDS(origin) {
		return "", false
	}
	return origin, true
}

// RequestCode asks the PDS to email an account deletion code. It opens a
// password session for the session's DID, refuses app passwords, spends the
// email budget, calls requestAccountDelete and always revokes the session it
// opened.
func (s *Service) RequestCode(ctx context.Context, session *oauth.ClientSessionData, password string) error {
	host, ok := s.covesHost(session)
	if !ok {
		return ErrNotCovesHosted
	}
	did := session.AccountDID.String()
	if !s.attempts.reserve(did, s.now(), failedPassword) {
		return ErrAttemptLimit
	}

	created, err := s.createSession(ctx, host, did, password)
	if err != nil {
		return err
	}
	defer s.revokeSession(ctx, host, did, created.RefreshJwt)

	if isAppPasswordToken(created.AccessJwt) {
		return ErrAppPassword
	}
	if err := s.budget.Spend(ctx, did, s.now()); err != nil {
		return fmt.Errorf("spending email budget: %w", err)
	}
	if err := comatproto.ServerRequestAccountDelete(ctx, s.apiClient(host, created.AccessJwt)); err != nil {
		return mapRequestAccountDeleteError(err)
	}
	return nil
}

// DeleteAccount deletes the account on the PDS and erases the AppView copy.
// A PDS answer that the account is already gone also erases, so a retry after
// a deletion whose response was lost completes the erasure.
func (s *Service) DeleteAccount(ctx context.Context, session *oauth.ClientSessionData, password, code string) error {
	host, ok := s.covesHost(session)
	if !ok {
		return ErrNotCovesHosted
	}
	did := session.AccountDID.String()
	if !s.attempts.reserve(did, s.now(), failedPassword, failedCode) {
		return ErrAttemptLimit
	}

	if err := s.deleteOnPDS(ctx, host, did, password, code); err != nil {
		return err
	}

	// The PDS account is gone; finish the erasure even if the caller has
	// gone away.
	eraseContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), eraseTimeout)
	defer cancel()
	if err := s.eraser.DeleteAccount(eraseContext, did); err != nil && !errors.Is(err, users.ErrUserNotFound) {
		return fmt.Errorf("%w: %w", ErrErasureIncomplete, err)
	}
	return nil
}

// createSession opens a password session for did and ends the attempt
// RequestCode reserved, counting a wrong password as a failure. The deferred
// finish also releases the slot when the PDS call panics.
func (s *Service) createSession(ctx context.Context, host, did, password string) (*comatproto.ServerCreateSession_Output, error) {
	var failed []failureKind
	defer func() { s.attempts.finish(did, s.now(), failed...) }()

	created, err := comatproto.ServerCreateSession(ctx, s.apiClient(host, ""), &comatproto.ServerCreateSession_Input{
		Identifier: did,
		Password:   password,
	})
	if err != nil {
		err = mapPDSError("createSession", err)
		if errors.Is(err, ErrWrongPassword) {
			failed = []failureKind{failedPassword}
		}
		return nil, err
	}
	return created, nil
}

// deleteOnPDS calls the PDS deleteAccount procedure and ends the attempt
// DeleteAccount reserved, counting a wrong password or code as a failure. An
// account the PDS no longer has counts as deleted. The deferred finish also
// releases the slot when the PDS call panics.
func (s *Service) deleteOnPDS(ctx context.Context, host, did, password, code string) error {
	var failed []failureKind
	defer func() { s.attempts.finish(did, s.now(), failed...) }()

	err := comatproto.ServerDeleteAccount(ctx, s.apiClient(host, ""), &comatproto.ServerDeleteAccount_Input{
		Did:      did,
		Password: password,
		Token:    code,
	})
	if err == nil || isAccountNotFound(err) {
		return nil
	}
	err = mapPDSError("deleteAccount", err)
	switch {
	case errors.Is(err, ErrWrongPassword):
		failed = []failureKind{failedPassword}
	case errors.Is(err, ErrInvalidCode):
		failed = []failureKind{failedCode}
	}
	return err
}

// apiClient builds an XRPC client for host on the guarded transport. A
// non-empty bearer is sent as the Authorization header.
func (s *Service) apiClient(host, bearer string) *atclient.APIClient {
	headers := http.Header{"User-Agent": []string{userAgent}}
	if bearer != "" {
		headers.Set("Authorization", "Bearer "+bearer)
	}
	return &atclient.APIClient{Client: s.httpClient, Host: host, Headers: headers}
}

// revokeSession deletes the PDS session with its refresh token, detached
// from the request's cancellation. A failure is logged and otherwise ignored:
// the session expires on its own.
func (s *Service) revokeSession(ctx context.Context, host, did, refreshToken string) {
	revokeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	if err := comatproto.ServerDeleteSession(revokeContext, s.apiClient(host, refreshToken)); err != nil {
		slog.Warn("account deletion: revoking PDS session failed", "did", did, "error", err)
	}
}

// isAppPasswordToken reports whether the access token's scope claim is an
// app-password scope (com.atproto.appPass or com.atproto.appPassPrivileged).
// An unreadable token is not treated as an app password; the PDS then
// refuses requestAccountDelete itself if the scope is wrong.
func isAppPasswordToken(accessToken string) bool {
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return false
	}
	return strings.HasPrefix(claims.Scope, "com.atproto.appPass")
}

// isAccountNotFound reports the PDS deleteAccount answer for an account that
// no longer exists.
func isAccountNotFound(err error) bool {
	var apiErr *atclient.APIError
	return errors.As(err, &apiErr) &&
		apiErr.StatusCode == http.StatusBadRequest &&
		apiErr.Name == "InvalidRequest" &&
		strings.EqualFold(apiErr.Message, "account not found")
}

// mapRequestAccountDeleteError maps the requestAccountDelete refusals: a bad
// token scope means an app-password session, and a 429 is the PDS's own
// deletion-email rate limit.
func mapRequestAccountDeleteError(err error) error {
	var apiErr *atclient.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.StatusCode == http.StatusBadRequest && apiErr.Name == "InvalidToken" && apiErr.Message == "Bad token scope":
			return fmt.Errorf("%w: %w", ErrAppPassword, err)
		case apiErr.StatusCode == http.StatusTooManyRequests:
			return fmt.Errorf("%w: %w", ErrEmailRateLimited, err)
		}
	}
	return mapPDSError("requestAccountDelete", err)
}

// mapPDSError wraps a PDS XRPC error with the matching sentinel, keeping the
// original error in the chain.
func mapPDSError(method string, err error) error {
	var apiErr *atclient.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Name == "AccountTakedown":
			return fmt.Errorf("%w: %w", ErrAccountTakenDown, err)
		case apiErr.StatusCode == http.StatusUnauthorized && apiErr.Name == "AuthenticationRequired":
			return fmt.Errorf("%w: %w", ErrWrongPassword, err)
		case apiErr.StatusCode == http.StatusBadRequest && (apiErr.Name == "InvalidToken" || apiErr.Name == "ExpiredToken"):
			return fmt.Errorf("%w: %w", ErrInvalidCode, err)
		case apiErr.StatusCode == http.StatusTooManyRequests:
			return fmt.Errorf("%w: %w", ErrAttemptLimit, err)
		}
	}
	return fmt.Errorf("PDS %s: %w", method, err)
}

// failureKind names the attempt counter a failure counts toward.
type failureKind int

const (
	failedPassword failureKind = iota
	failedCode
)

// attemptLimiter counts failed attempts per DID and kind over a rolling
// window, plus the attempts per DID still waiting on the PDS. An attempt in
// flight counts toward every kind, so parallel guesses cannot all pass the
// check before the first failure is recorded. It is in memory: one AppView
// process, reset on restart.
type attemptLimiter struct {
	mu       sync.Mutex
	failures map[failureKind]map[string][]time.Time
	inFlight map[string]int
}

func newAttemptLimiter() *attemptLimiter {
	return &attemptLimiter{
		failures: map[failureKind]map[string][]time.Time{
			failedPassword: {},
			failedCode:     {},
		},
		inFlight: map[string]int{},
	}
}

// reserve admits one attempt for did when, for each of kinds, its failures
// inside the window ending at now plus the attempts in flight stay below
// maxFailedAttempts. An admitted attempt must be ended with finish.
func (l *attemptLimiter) reserve(did string, now time.Time, kinds ...failureKind) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, kind := range kinds {
		if len(l.prune(kind, did, now))+l.inFlight[did] >= maxFailedAttempts {
			return false
		}
	}
	l.inFlight[did]++
	return true
}

// finish ends an attempt admitted by reserve and counts a failure at now for
// each of failed.
func (l *attemptLimiter) finish(did string, now time.Time, failed ...failureKind) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight[did]--; l.inFlight[did] <= 0 {
		delete(l.inFlight, did)
	}
	for _, kind := range failed {
		l.failures[kind][did] = append(l.prune(kind, did, now), now)
	}
}

// prune drops failures that have left the window and returns the rest. The
// caller holds l.mu.
func (l *attemptLimiter) prune(kind failureKind, did string, now time.Time) []time.Time {
	byDID := l.failures[kind]
	recent := byDID[did][:0]
	for _, failedAt := range byDID[did] {
		if now.Sub(failedAt) < attemptWindow {
			recent = append(recent, failedAt)
		}
	}
	if len(recent) == 0 {
		delete(byDID, did)
		return nil
	}
	byDID[did] = recent
	return recent
}
