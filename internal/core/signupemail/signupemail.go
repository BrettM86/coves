// Package signupemail issues sign-up tickets and emails the 6-digit code that
// proves the person signing up holds the address, before any account exists.
//
// Only keyed hashes of the address and the code are stored or used as budget
// keys, and nothing here logs the address, the code, the ticket or the captcha
// token.
package signupemail

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/mail"
	"strings"
	"time"

	"Coves/internal/core/emailbudget"
	"Coves/internal/core/mailer"
)

const (
	VerificationCodeSent = "codeSent"
	VerificationSkipped  = "skipped"
	TicketLifetime       = 15 * time.Minute
)

// Purpose labels for the keyed hashes. Each use has its own label so a hash
// made for one purpose never matches a hash made for another.
const (
	emailHashLabel   = "coves.signup.email.v1"
	budgetKeyLabel   = "coves.signup.budget.v1"
	codeHashLabel    = "coves.signup.code.v1"
	maxEmailLength   = 254
	releaseTimeout   = 5 * time.Second
	codeEmailSubject = "Your Coves sign-up code"
)

// TurnstileVerifier verifies a captcha token.
type TurnstileVerifier interface {
	Verify(ctx context.Context, token, remoteIP string) error
}

// RequestCodeRequest is one requestSignupEmailCode call.
type RequestCodeRequest struct {
	Email, TurnstileToken, RemoteIP string
}

// RequestCodeResponse is the answer to a requestSignupEmailCode call.
type RequestCodeResponse struct {
	SignupTicket string `json:"signupTicket"`
	Verification string `json:"verification"`
}

// Ticket is one stored signup ticket. Every field is a hash or a time; the
// ticket, the address and the code themselves are never stored.
type Ticket struct {
	TicketHash, EmailHash string
	CodeHash              *string // nil when verification was skipped
	ExpiresAt             time.Time
}

// TicketRepository stores signup tickets.
type TicketRepository interface {
	Create(ctx context.Context, t Ticket) error
	DeleteExpired(ctx context.Context, now time.Time) error
	// CheckLocked locks the ticket row and calls decide with it (nil when
	// there is none) inside one transaction. When decide reports a wrong
	// code, one wrong attempt is counted on an unused ticket under
	// MaxWrongCodes before the lock is released. It returns decide's error.
	CheckLocked(ctx context.Context, ticketHash string, decide func(stored *StoredTicket) (wrongCode bool, err error)) error
	Claim(ctx context.Context, ticketHash string, now time.Time) (claimed bool, err error)
	Release(ctx context.Context, ticketHash string) error
}

// Service handles requestSignupEmailCode.
type Service interface {
	RequestCode(ctx context.Context, req RequestCodeRequest) (*RequestCodeResponse, error)
}

var (
	// ErrInvalidEmail means the address is malformed or was rejected.
	ErrInvalidEmail = errors.New("invalid email address")
	// ErrSignupDisabled means the service has no captcha verifier.
	ErrSignupDisabled = errors.New("signup not configured")
)

type service struct {
	turnstile  TurnstileVerifier
	budget     emailbudget.SignupBudget
	mail       mailer.Mailer
	tickets    TicketRepository
	hashSecret []byte
	now        func() time.Time
}

// Option customises the service.
type Option func(*service)

// WithClock replaces the service's clock.
func WithClock(now func() time.Time) Option {
	return func(s *service) { s.now = now }
}

// NewService builds the requestSignupEmailCode service. A nil turnstile makes
// every request answer ErrSignupDisabled; a nil mail means SMTP is not
// configured, so every ticket is issued with verification skipped.
func NewService(turnstile TurnstileVerifier, budget emailbudget.SignupBudget, mail mailer.Mailer, tickets TicketRepository, hashSecret string, opts ...Option) Service {
	s := &service{
		turnstile:  turnstile,
		budget:     budget,
		mail:       mail,
		tickets:    tickets,
		hashSecret: []byte(hashSecret),
		now:        time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// RequestCode checks the captcha and the address, reserves one email from the
// budget, sends the code and stores a ticket. A request that sends nothing
// gives its reservation back, so only a sent code stays counted.
func (s *service) RequestCode(ctx context.Context, req RequestCodeRequest) (*RequestCodeResponse, error) {
	if s.turnstile == nil {
		return nil, ErrSignupDisabled
	}
	if err := s.turnstile.Verify(ctx, req.TurnstileToken, req.RemoteIP); err != nil {
		return nil, err
	}

	email, ok := normalizeEmail(req.Email)
	if !ok {
		return nil, ErrInvalidEmail
	}

	now := s.now().UTC()
	if err := s.tickets.DeleteExpired(ctx, now); err != nil {
		return nil, fmt.Errorf("delete expired signup tickets: %w", err)
	}

	budgetKey := keyedHash(s.hashSecret, budgetKeyLabel, email)
	reserved := false
	switch err := s.budget.ReserveSignup(ctx, budgetKey, now); {
	case err == nil:
		reserved = true
	case errors.Is(err, emailbudget.ErrDailyBudgetExhausted):
		// Nothing was reserved; the ticket is issued with verification skipped.
	default:
		// ErrAccountLimitReached is passed through for the caller's 429.
		return nil, err
	}

	var codeHash *string
	if reserved {
		sent, hash, err := s.sendCode(ctx, email)
		if !sent {
			s.release(ctx, budgetKey, now)
		}
		if err != nil {
			return nil, err
		}
		codeHash = hash
	}

	ticket, err := randomTicket()
	if err != nil {
		return nil, err
	}
	if err := s.tickets.Create(ctx, Ticket{
		TicketHash: hashTicket(ticket),
		EmailHash:  keyedHash(s.hashSecret, emailHashLabel, email),
		CodeHash:   codeHash,
		ExpiresAt:  now.Add(TicketLifetime),
	}); err != nil {
		return nil, fmt.Errorf("store signup ticket: %w", err)
	}

	verification := VerificationSkipped
	if codeHash != nil {
		verification = VerificationCodeSent
	}
	return &RequestCodeResponse{SignupTicket: ticket, Verification: verification}, nil
}

// sendCode emails a fresh code to email. It reports whether a code was sent
// and, if so, the code's keyed hash. An error is returned only for a refusal
// the caller must answer (ErrInvalidEmail) or a failure to make a code; every
// other send failure means verification is skipped.
func (s *service) sendCode(ctx context.Context, email string) (sent bool, codeHash *string, err error) {
	if s.mail == nil {
		return false, nil, nil
	}
	code, err := randomCode()
	if err != nil {
		return false, nil, err
	}
	sendErr := s.mail.Send(ctx, mailer.Message{To: email, Subject: codeEmailSubject, Body: codeEmailBody(code)})
	switch {
	case sendErr == nil:
		hash := keyedHash(s.hashSecret, codeHashLabel, code)
		return true, &hash, nil
	case errors.Is(sendErr, mailer.ErrRecipientRejected):
		return false, nil, ErrInvalidEmail
	case errors.Is(sendErr, mailer.ErrQuotaRefused):
		slog.Warn("signup email: relay refused the message for quota; verification skipped")
		return false, nil, nil
	case errors.Is(sendErr, mailer.ErrRelayUnreachable):
		// An outage skips verification for every sign-up, so it is an error.
		slog.Error("signup email: relay unreachable; verification skipped")
		return false, nil, nil
	default:
		// The error text can carry the address or relay credentials, so it is
		// not logged.
		slog.Error("signup email: sending the verification code failed; verification skipped")
		return false, nil, nil
	}
}

// release gives back the reservation a request did not use. It runs detached
// from the request's cancellation, because a client that disconnects during a
// failed send is exactly when the request context is already done; the
// timeout keeps a wedged database from pinning the request.
func (s *service) release(ctx context.Context, budgetKey string, now time.Time) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if err := s.budget.ReleaseSignup(releaseCtx, budgetKey, now); err != nil {
		slog.Warn("signup email: releasing an unused email reservation failed", slog.String("error", err.Error()))
	}
}

// keyedHash is hex(HMAC-SHA-256(secret, label || 0x00 || value)).
func keyedHash(secret []byte, label, value string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(label))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

// hashTicket is hex(SHA-256(ticket)), the stored form of a ticket.
func hashTicket(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return hex.EncodeToString(sum[:])
}

// normalizeEmail trims and lowercases the address and accepts it only as a
// bare address with one @ and a non-empty local part and domain.
func normalizeEmail(raw string) (string, bool) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || len(email) > maxEmailLength || strings.Count(email, "@") != 1 {
		return "", false
	}
	local, domain, _ := strings.Cut(email, "@")
	if local == "" || domain == "" || strings.ContainsAny(email, " \t\r\n<>") {
		return "", false
	}
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Name != "" || parsed.Address != email {
		return "", false
	}
	return email, true
}

// randomTicket returns an opaque 256-bit ticket.
func randomTicket() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate signup ticket: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// randomCode returns a uniformly random 6-digit code.
func randomCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", fmt.Errorf("generate signup code: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// codeEmailBody is the plain-text sign-up code email.
func codeEmailBody(code string) string {
	return "Your Coves sign-up code is " + code + ".\n\n" +
		"Enter it on the sign-up form within 15 minutes.\n\n" +
		"If you did not ask to create a Coves account, you can ignore this email.\n"
}
