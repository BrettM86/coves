package signupemail_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/mailer"
	"Coves/internal/core/signupemail"
)

var rcNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// rcTurnstile accepts every token.
type rcTurnstile struct{}

func (rcTurnstile) Verify(context.Context, string, string) error { return nil }

// rcBudget is an emailbudget.SignupBudget that reserves every request and
// refuses a release whose context is already done, as a real database call
// on a cancelled context would.
type rcBudget struct {
	mu       sync.Mutex
	reserved int
	released int
}

func (b *rcBudget) ReserveSignup(context.Context, string, time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserved++
	return nil
}

func (b *rcBudget) ReleaseSignup(ctx context.Context, _ string, _ time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released++
	return nil
}

// rcCancellingMailer cancels the request's context, as a client disconnect
// mid-send would, and then fails the send.
type rcCancellingMailer struct {
	cancel context.CancelFunc
}

func (m *rcCancellingMailer) Send(context.Context, mailer.Message) error {
	m.cancel()
	return errors.New("smtp: connection reset")
}

// rcTickets stores tickets without regard to the context.
type rcTickets struct{}

func (rcTickets) Create(context.Context, signupemail.Ticket) error { return nil }
func (rcTickets) DeleteExpired(context.Context, time.Time) error   { return nil }
func (rcTickets) CheckLocked(context.Context, string, func(*signupemail.StoredTicket) (bool, error)) error {
	return nil
}
func (rcTickets) Claim(context.Context, string, time.Time) (bool, error) { return false, nil }
func (rcTickets) Release(context.Context, string) error                  { return nil }

// B1c: a client that disconnects while the send fails still gets its
// reservation released, because the release does not run on the request's
// cancelled context.
func TestRequestCode_ReleaseSurvivesRequestCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	budget := &rcBudget{}
	svc := signupemail.NewService(rcTurnstile{}, budget, &rcCancellingMailer{cancel: cancel}, rcTickets{},
		"signup-test-cursor-secret-0123456789",
		signupemail.WithClock(func() time.Time { return rcNow }))

	resp, err := svc.RequestCode(ctx, signupemail.RequestCodeRequest{
		Email:          "alice@example.com",
		TurnstileToken: "turnstile-token",
		RemoteIP:       "198.51.100.48",
	})
	if err != nil {
		t.Fatalf("RequestCode error = %v, want a skipped ticket", err)
	}
	if resp == nil {
		t.Fatalf("RequestCode returned no response, want a skipped ticket")
	}
	if resp.Verification != signupemail.VerificationSkipped {
		t.Errorf("verification = %q, want %q", resp.Verification, signupemail.VerificationSkipped)
	}
	budget.mu.Lock()
	reserved, released := budget.reserved, budget.released
	budget.mu.Unlock()
	if reserved != 1 || released != 1 {
		t.Errorf("reserved %d, released %d; want 1 and 1 (net zero)", reserved, released)
	}
}

// rcFailingMailer fails every send with err.
type rcFailingMailer struct {
	err error
}

func (m rcFailingMailer) Send(context.Context, mailer.Message) error { return m.err }

// rcRecordingMailer accepts every send and keeps the message bodies.
type rcRecordingMailer struct {
	mu     sync.Mutex
	bodies []string
}

func (m *rcRecordingMailer) Send(_ context.Context, msg mailer.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bodies = append(m.bodies, msg.Body)
	return nil
}

// rcCaptureLogs sends the default logger's JSON output to a buffer for the
// rest of the test.
func rcCaptureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logged
}

// A relay that refuses for quota is routine pressure and logs WARN; a relay
// that cannot be reached is an outage and logs ERROR. Both issue a skipped
// ticket, and neither log carries the address or the error text.
func TestRequestCode_RelayFailureLogLevels(t *testing.T) {
	const email = "relay-log@example.com"
	const errorText = "dial tcp 192.0.2.7:587: connection refused"
	cases := []struct {
		name      string
		sendErr   error
		wantLevel string
	}{
		{"quota refused", fmt.Errorf("%w: 451 try later", mailer.ErrQuotaRefused), "WARN"},
		{"relay unreachable", fmt.Errorf("%w: %s", mailer.ErrRelayUnreachable, errorText), "ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logged := rcCaptureLogs(t)
			svc := signupemail.NewService(rcTurnstile{}, &rcBudget{}, rcFailingMailer{err: tc.sendErr}, rcTickets{},
				"signup-test-cursor-secret-0123456789",
				signupemail.WithClock(func() time.Time { return rcNow }))

			resp, err := svc.RequestCode(context.Background(), signupemail.RequestCodeRequest{
				Email:          email,
				TurnstileToken: "turnstile-token",
				RemoteIP:       "198.51.100.48",
			})
			if err != nil {
				t.Fatalf("RequestCode error = %v, want a skipped ticket", err)
			}
			if resp == nil || resp.Verification != signupemail.VerificationSkipped {
				t.Fatalf("response = %+v, want verification %q", resp, signupemail.VerificationSkipped)
			}

			output := logged.String()
			if strings.Contains(output, email) {
				t.Errorf("log output contains the address: %s", output)
			}
			if strings.Contains(output, errorText) || strings.Contains(output, "451 try later") {
				t.Errorf("log output contains the error text: %s", output)
			}
			var levels []string
			for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
				if line == "" {
					continue
				}
				var record map[string]any
				if err := json.Unmarshal([]byte(line), &record); err != nil {
					t.Fatalf("decode log line %q: %v", line, err)
				}
				levels = append(levels, fmt.Sprint(record["level"]))
			}
			if len(levels) != 1 || levels[0] != tc.wantLevel {
				t.Errorf("log levels = %v, want one %s record", levels, tc.wantLevel)
			}
		})
	}
}

// Every request gets a fresh random ticket and a fresh random code, so a
// ticket or code from one request says nothing about another.
func TestRequestCode_TicketsAndCodesAreRandom(t *testing.T) {
	const requests = 20
	mail := &rcRecordingMailer{}
	svc := signupemail.NewService(rcTurnstile{}, &rcBudget{}, mail, rcTickets{},
		"signup-test-cursor-secret-0123456789",
		signupemail.WithClock(func() time.Time { return rcNow }))

	ticketPattern := regexp.MustCompile(`^[A-Za-z0-9_-]{43,}$`)
	tickets := make(map[string]bool, requests)
	for i := 0; i < requests; i++ {
		resp, err := svc.RequestCode(context.Background(), signupemail.RequestCodeRequest{
			Email:          fmt.Sprintf("random-%d@example.com", i),
			TurnstileToken: "turnstile-token",
			RemoteIP:       "198.51.100.48",
		})
		if err != nil {
			t.Fatalf("request %d: RequestCode error = %v", i, err)
		}
		if resp.Verification != signupemail.VerificationCodeSent {
			t.Fatalf("request %d: verification = %q, want %q", i, resp.Verification, signupemail.VerificationCodeSent)
		}
		if !ticketPattern.MatchString(resp.SignupTicket) {
			t.Errorf("request %d: ticket %q is not at least 43 base64url characters", i, resp.SignupTicket)
		}
		if tickets[resp.SignupTicket] {
			t.Errorf("request %d: ticket repeated an earlier ticket", i)
		}
		tickets[resp.SignupTicket] = true
	}

	codePattern := regexp.MustCompile(`\b\d{6}\b`)
	codes := make(map[string]bool, requests)
	mail.mu.Lock()
	defer mail.mu.Unlock()
	if len(mail.bodies) != requests {
		t.Fatalf("sent %d emails, want %d", len(mail.bodies), requests)
	}
	for i, body := range mail.bodies {
		code := codePattern.FindString(body)
		if code == "" {
			t.Fatalf("email %d carries no 6-digit code", i)
		}
		codes[code] = true
	}
	if len(codes) < 2 {
		t.Errorf("all %d codes were equal, want random codes", requests)
	}
}
