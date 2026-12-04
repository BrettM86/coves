package routes

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/emailbudget"
	"Coves/internal/core/mailer"
	"Coves/internal/core/signupemail"
	"Coves/internal/core/users"

	"github.com/go-chi/chi/v5"
)

// social.coves.actor.requestSignupEmailCode seen from the wire: the REAL
// handler and the REAL signupemail service behind the route, with only the
// captcha verifier, the signup email budget, the mailer and the ticket store
// faked. What is under test is each outcome's status, error name and body,
// what was reserved, released, sent and stored, and that the logs never carry
// the address, the code, the ticket or the captcha token.

const (
	secPath          = "/xrpc/social.coves.actor.requestSignupEmailCode"
	secHashSecret    = "signup-test-cursor-secret-0123456789"
	secEmail         = "alice@example.com"
	secTurnstile     = "turnstile-token-sentinel-k3v"
	secClientIP      = "198.51.100.47"
	secSMTPPassword  = "smtp-password-sentinel-Q7w"
	secEmailHash     = "0b1006adeaaf6766578a637cd6e0426d608d51b95975733a941b4e8b496e7f61"
	secBudgetKey     = "adff0b31f4c761434e15be4546f95b9082faf5ec7d7f29f14a9eee54f01e0d03"
	secCodeHashLabel = "coves.signup.code.v1"
)

var (
	secNow       = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	secExpiresAt = time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	secSixDigits = regexp.MustCompile(`\b[0-9]{6}\b`)
)

// secBudgetCall is one ReserveSignup or ReleaseSignup the fake budget took.
type secBudgetCall struct {
	key string
	now time.Time
}

// secBudget is an emailbudget.SignupBudget that answers ReserveSignup with
// reserveErr and records every attempt, every successful reservation and
// every release.
type secBudget struct {
	reserveErr error

	mu       sync.Mutex
	attempts int
	reserved []secBudgetCall
	released []secBudgetCall
}

func (b *secBudget) ReserveSignup(_ context.Context, key string, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.attempts++
	if b.reserveErr != nil {
		return b.reserveErr
	}
	b.reserved = append(b.reserved, secBudgetCall{key: key, now: now})
	return nil
}

func (b *secBudget) ReleaseSignup(_ context.Context, key string, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released = append(b.released, secBudgetCall{key: key, now: now})
	return nil
}

// secMailer is a mailer.Mailer that answers sendErr and records every message.
type secMailer struct {
	sendErr error

	mu   sync.Mutex
	sent []mailer.Message
}

func (m *secMailer) Send(_ context.Context, msg mailer.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, msg)
	return m.sendErr
}

// secTickets is a signupemail.TicketRepository that records what it stores.
type secTickets struct {
	mu      sync.Mutex
	created []signupemail.Ticket
}

func (r *secTickets) Create(_ context.Context, t signupemail.Ticket) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.created = append(r.created, t)
	return nil
}

func (r *secTickets) DeleteExpired(context.Context, time.Time) error { return nil }
func (r *secTickets) CheckLocked(context.Context, string, func(*signupemail.StoredTicket) (bool, error)) error {
	return nil
}
func (r *secTickets) Claim(context.Context, string, time.Time) (bool, error) { return false, nil }
func (r *secTickets) Release(context.Context, string) error                  { return nil }

// secHMAC is the pinned keyed-hash format, computed here independently of the
// code under test: hex(HMAC-SHA-256(secret, label || 0x00 || value)).
func secHMAC(label, value string) string {
	mac := hmac.New(sha256.New, []byte(secHashSecret))
	mac.Write([]byte(label))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func secSHA256(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// secBody is a request body with the given email and the captcha token.
func secBody(t *testing.T, email string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"email": email, "turnstileToken": secTurnstile})
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	return string(raw)
}

// secServe serves one request through RegisterSignupEmailCodeRoute on a fresh
// router, so every call has its own per-client limiter.
func secServe(svc signupemail.Service, body string) *httptest.ResponseRecorder {
	mux := chi.NewRouter()
	RegisterSignupEmailCodeRoute(mux, svc)
	req := httptest.NewRequest(http.MethodPost, secPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Real-IP", secClientIP)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// secCodes returns every standalone 6-digit run in text.
func secCodes(text string) []string {
	return secSixDigits.FindAllString(text, -1)
}

func secHasErrorLog(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "level=ERROR") {
			return true
		}
	}
	return false
}

// B1 + B2: every outcome of requestSignupEmailCode, served through the route
// with the real handler and service.
func TestRequestSignupEmailCode_Outcomes(t *testing.T) {
	const (
		ticketNone    = iota // no ticket stored
		ticketSent           // one ticket with a code hash
		ticketSkipped        // one ticket without a code hash
	)
	cases := []struct {
		name string
		// body overrides the request body built from email.
		body  string
		email string

		turnstileErr    error
		cloudflareEmpty bool // verifier is users.NewCloudflareTurnstile("")
		nilVerifier     bool // NewService gets a nil verifier
		reserveErr      error
		nilMailer       bool
		sendErr         error

		wantStatus       int
		wantError        string // XRPC error name for a non-200
		wantVerification string // for a 200
		wantTicket       int
		wantAttempts     int // ReserveSignup calls
		wantNetReserved  int // successful reservations minus releases
		wantSent         int // messages handed to the mailer
		wantErrorLog     bool
	}{
		{
			name: "code sent", email: secEmail,
			wantStatus: http.StatusOK, wantVerification: signupemail.VerificationCodeSent,
			wantTicket: ticketSent, wantAttempts: 1, wantNetReserved: 1, wantSent: 1,
		},
		{
			name: "address is trimmed and lowercased before hashing", email: " Alice@Example.COM ",
			wantStatus: http.StatusOK, wantVerification: signupemail.VerificationCodeSent,
			wantTicket: ticketSent, wantAttempts: 1, wantNetReserved: 1, wantSent: 1,
		},
		{
			name: "instance daily budget exhausted", email: secEmail,
			reserveErr: emailbudget.ErrDailyBudgetExhausted,
			wantStatus: http.StatusOK, wantVerification: signupemail.VerificationSkipped,
			wantTicket: ticketSkipped, wantAttempts: 1, wantNetReserved: 0, wantSent: 0,
		},
		{
			name: "SMTP unset", email: secEmail, nilMailer: true,
			wantStatus: http.StatusOK, wantVerification: signupemail.VerificationSkipped,
			wantTicket: ticketSkipped, wantAttempts: 1, wantNetReserved: 0, wantSent: 0,
		},
		{
			name: "relay refuses for quota", email: secEmail,
			sendErr:    fmt.Errorf("send: %w", mailer.ErrQuotaRefused),
			wantStatus: http.StatusOK, wantVerification: signupemail.VerificationSkipped,
			wantTicket: ticketSkipped, wantAttempts: 1, wantNetReserved: 0, wantSent: 1,
		},
		{
			name: "relay unreachable", email: secEmail,
			sendErr:    fmt.Errorf("send: %w", mailer.ErrRelayUnreachable),
			wantStatus: http.StatusOK, wantVerification: signupemail.VerificationSkipped,
			wantTicket: ticketSkipped, wantAttempts: 1, wantNetReserved: 0, wantSent: 1,
		},
		{
			name: "other send error", email: secEmail,
			sendErr:    errors.New("smtp: 554 transaction failed"),
			wantStatus: http.StatusOK, wantVerification: signupemail.VerificationSkipped,
			wantTicket: ticketSkipped, wantAttempts: 1, wantNetReserved: 0, wantSent: 1,
			wantErrorLog: true,
		},
		{
			name: "other send error carrying the address and the SMTP password", email: secEmail,
			sendErr:    errors.New("smtp: 535 auth failed for " + secEmail + " with password " + secSMTPPassword),
			wantStatus: http.StatusOK, wantVerification: signupemail.VerificationSkipped,
			wantTicket: ticketSkipped, wantAttempts: 1, wantNetReserved: 0, wantSent: 1,
			wantErrorLog: true,
		},
		{
			name: "relay rejects the recipient", email: secEmail,
			sendErr:    fmt.Errorf("send: %w", mailer.ErrRecipientRejected),
			wantStatus: http.StatusBadRequest, wantError: "InvalidEmail",
			wantTicket: ticketNone, wantAttempts: 1, wantNetReserved: 0, wantSent: 1,
		},
		{
			name: "address limit reached", email: secEmail,
			reserveErr: fmt.Errorf("reserve: %w", emailbudget.ErrAccountLimitReached),
			wantStatus: http.StatusTooManyRequests, wantError: "RateLimitExceeded",
			wantTicket: ticketNone, wantAttempts: 1, wantNetReserved: 0, wantSent: 0,
		},
		{
			name: "captcha rejected", email: secEmail,
			turnstileErr: &users.InvalidCaptchaError{Reason: "timeout-or-duplicate"},
			wantStatus:   http.StatusForbidden, wantError: "InvalidCaptcha",
			wantTicket: ticketNone,
		},
		{
			name: "captcha unavailable", email: secEmail,
			turnstileErr: &users.CaptchaUnavailableError{Reason: "transport"},
			wantStatus:   http.StatusServiceUnavailable, wantError: "CaptchaUnavailable",
			wantTicket: ticketNone,
		},
		{
			name: "captcha verifier without a secret", email: secEmail, cloudflareEmpty: true,
			wantStatus: http.StatusServiceUnavailable, wantError: "SignupDisabled",
			wantTicket: ticketNone,
		},
		{
			name: "no captcha verifier", email: secEmail, nilVerifier: true,
			wantStatus: http.StatusServiceUnavailable, wantError: "SignupDisabled",
			wantTicket: ticketNone,
		},
		{
			name: "empty address", email: "",
			wantStatus: http.StatusBadRequest, wantError: "InvalidEmail", wantTicket: ticketNone,
		},
		{
			name: "no at sign", email: "not-an-email",
			wantStatus: http.StatusBadRequest, wantError: "InvalidEmail", wantTicket: ticketNone,
		},
		{
			name: "two at signs", email: "two@@example.com",
			wantStatus: http.StatusBadRequest, wantError: "InvalidEmail", wantTicket: ticketNone,
		},
		{
			name: "display name form", email: "Alice <alice@example.com>",
			wantStatus: http.StatusBadRequest, wantError: "InvalidEmail", wantTicket: ticketNone,
		},
		{
			name:       "unknown body field",
			body:       `{"email":"alice@example.com","turnstileToken":"` + secTurnstile + `","handle":"alice.coves.social"}`,
			email:      secEmail,
			wantStatus: http.StatusBadRequest, wantError: "InvalidRequest", wantTicket: ticketNone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureCALogs(t)

			turnstile := &caTurnstile{err: tc.turnstileErr}
			var verifier signupemail.TurnstileVerifier = turnstile
			switch {
			case tc.cloudflareEmpty:
				verifier = users.NewCloudflareTurnstile("")
			case tc.nilVerifier:
				verifier = nil
			}
			budget := &secBudget{reserveErr: tc.reserveErr}
			mail := &secMailer{sendErr: tc.sendErr}
			var mailIface mailer.Mailer = mail
			if tc.nilMailer {
				mailIface = nil
			}
			tickets := &secTickets{}
			svc := signupemail.NewService(verifier, budget, mailIface, tickets, secHashSecret,
				signupemail.WithClock(func() time.Time { return secNow }))

			body := tc.body
			if body == "" {
				body = secBody(t, tc.email)
			}
			rec := secServe(svc, body)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}

			var ticket string
			if tc.wantStatus == http.StatusOK {
				var got map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatalf("decode 200 body %q: %v", rec.Body.String(), err)
				}
				keys := make([]string, 0, len(got))
				for k := range got {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				if !reflect.DeepEqual(keys, []string{"signupTicket", "verification"}) {
					t.Errorf("200 body keys = %v, want [signupTicket verification]", keys)
				}
				if got["verification"] != tc.wantVerification {
					t.Errorf("verification = %v, want %q", got["verification"], tc.wantVerification)
				}
				ticket, _ = got["signupTicket"].(string)
				if ticket == "" {
					t.Errorf("signupTicket is empty or not a string: %v", got["signupTicket"])
				}
			} else {
				var got struct {
					Error string `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
				}
				if got.Error != tc.wantError {
					t.Errorf("error = %q, want %q", got.Error, tc.wantError)
				}
			}

			// What was reserved and released.
			budget.mu.Lock()
			attempts, reserved, released := budget.attempts, budget.reserved, budget.released
			budget.mu.Unlock()
			if attempts != tc.wantAttempts {
				t.Errorf("ReserveSignup calls = %d, want %d", attempts, tc.wantAttempts)
			}
			if net := len(reserved) - len(released); net != tc.wantNetReserved {
				t.Errorf("net reservations = %d (reserved %d, released %d), want %d",
					net, len(reserved), len(released), tc.wantNetReserved)
			}
			for _, r := range reserved {
				if r.key != secBudgetKey {
					t.Errorf("reserved budget key = %q, want %q", r.key, secBudgetKey)
				}
				if !r.now.Equal(secNow) {
					t.Errorf("reserved at %v, want %v", r.now, secNow)
				}
			}
			for _, r := range released {
				if r.key != secBudgetKey {
					t.Errorf("released budget key = %q, want %q", r.key, secBudgetKey)
				}
				if !r.now.Equal(secNow) {
					t.Errorf("released at %v, want %v", r.now, secNow)
				}
			}

			// What was sent.
			mail.mu.Lock()
			sent := mail.sent
			mail.mu.Unlock()
			if len(sent) != tc.wantSent {
				t.Errorf("messages sent = %d, want %d", len(sent), tc.wantSent)
			}
			var code string
			if tc.wantTicket == ticketSent && len(sent) == 1 {
				msg := sent[0]
				if msg.To != secEmail {
					t.Errorf("message To = %q, want %q", msg.To, secEmail)
				}
				if strings.Contains(msg.Body, "Bluesky") {
					t.Errorf("message body mentions Bluesky")
				}
				codes := secCodes(msg.Body)
				if len(codes) != 1 {
					t.Errorf("message body holds %d six-digit codes, want exactly 1", len(codes))
				} else {
					code = codes[0]
				}
			}

			// What was stored.
			tickets.mu.Lock()
			created := tickets.created
			tickets.mu.Unlock()
			if tc.wantTicket == ticketNone {
				if len(created) != 0 {
					t.Errorf("tickets stored = %d, want 0", len(created))
				}
			} else if len(created) != 1 {
				t.Errorf("tickets stored = %d, want 1", len(created))
			} else {
				stored := created[0]
				if stored.EmailHash != secEmailHash {
					t.Errorf("EmailHash = %q, want %q", stored.EmailHash, secEmailHash)
				}
				if !stored.ExpiresAt.Equal(secExpiresAt) {
					t.Errorf("ExpiresAt = %v, want %v", stored.ExpiresAt, secExpiresAt)
				}
				if ticket != "" && stored.TicketHash != secSHA256(ticket) {
					t.Errorf("TicketHash = %q, want sha256 of the returned ticket %q", stored.TicketHash, secSHA256(ticket))
				}
				switch tc.wantTicket {
				case ticketSkipped:
					if stored.CodeHash != nil {
						t.Errorf("CodeHash = %q, want nil for a skipped ticket", *stored.CodeHash)
					}
				case ticketSent:
					if stored.CodeHash == nil {
						t.Errorf("CodeHash = nil, want the keyed hash of the emailed code")
					} else if code != "" && *stored.CodeHash != secHMAC(secCodeHashLabel, code) {
						t.Errorf("CodeHash = %q, want %q", *stored.CodeHash, secHMAC(secCodeHashLabel, code))
					}
				}
			}

			if tc.name == "code sent" {
				turnstile.mu.Lock()
				token, remoteIP := turnstile.lastToken, turnstile.lastRemoteIP
				turnstile.mu.Unlock()
				if token != secTurnstile || remoteIP != secClientIP {
					t.Errorf("captcha verified token %q from %q, want %q from %q", token, remoteIP, secTurnstile, secClientIP)
				}
			}

			// B2: nothing logged carries the address, the code, the ticket or the token.
			out := logs.String()
			if tc.wantErrorLog && !secHasErrorLog(out) {
				t.Errorf("no ERROR-level record logged for an unexpected send failure:\n%s", out)
			}
			sentinels := []string{secTurnstile, secSMTPPassword}
			if tc.email != "" {
				sentinels = append(sentinels, tc.email, strings.TrimSpace(tc.email), strings.ToLower(strings.TrimSpace(tc.email)))
			}
			if code != "" {
				sentinels = append(sentinels, code)
			}
			if ticket != "" {
				sentinels = append(sentinels, ticket)
			}
			assertNoSentinels(t, "log output", out, sentinels...)
			assertNoSentinels(t, "response body", rec.Body.String(), secTurnstile, secSMTPPassword)
		})
	}
}

// B1 item 10: the answer does not reveal whether an address is known; two
// different fresh addresses get the same status, the same body keys and the
// same verification value.
func TestRequestSignupEmailCode_AnswerDoesNotDependOnTheAddress(t *testing.T) {
	type answer struct {
		status       int
		keys         []string
		verification any
	}
	ask := func(email string) answer {
		svc := signupemail.NewService(&caTurnstile{}, &secBudget{}, &secMailer{}, &secTickets{}, secHashSecret,
			signupemail.WithClock(func() time.Time { return secNow }))
		rec := secServe(svc, secBody(t, email))
		var got map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		keys := make([]string, 0, len(got))
		for k := range got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return answer{status: rec.Code, keys: keys, verification: got["verification"]}
	}

	first := ask("fresh-one@example.com")
	second := ask("fresh-two@example.org")

	if first.status != http.StatusOK {
		t.Fatalf("first address: status = %d, want 200", first.status)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("answers differ by address: %+v vs %+v", first, second)
	}
	if !reflect.DeepEqual(first.keys, []string{"signupTicket", "verification"}) {
		t.Errorf("body keys = %v, want [signupTicket verification]", first.keys)
	}
}
