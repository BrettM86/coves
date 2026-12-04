// Package emailverification lets a signed-in Coves-hosted account verify its
// email with a code Coves sends, and records the verified fact in Coves.
//
// Only a keyed hash of the code is stored, and nothing here logs or returns
// the address or the code.
package emailverification

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"slices"
	"time"

	"Coves/internal/core/emailbudget"
	"Coves/internal/core/mailer"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
)

const (
	// CodeLifetime is how long a mailed code stays valid.
	CodeLifetime = 15 * time.Minute
	// MaxWrongAttempts is how many wrong submissions void a pending code.
	MaxWrongAttempts = 5
	// MethodEmail is the verification method recorded for a confirmed email.
	MethodEmail = "email"
)

const (
	// codeHashLabel separates this code's keyed hash from every other keyed
	// hash made with the same secret.
	codeHashLabel    = "coves.email-verification.code.v1"
	codeEmailSubject = "Your Coves email verification code"
	// saveCodeTimeout bounds storing a code after it was mailed. The save
	// ignores the request's cancellation so a client that disconnects after
	// the relay accepted the message does not lose the delivered code.
	saveCodeTimeout = 5 * time.Second
)

var (
	ErrNotCovesHosted  = errors.New("account is not hosted on the Coves PDS")
	ErrAlreadyVerified = errors.New("email already verified")
	ErrInvalidCode     = errors.New("invalid email verification code")
	ErrExpiredCode     = errors.New("expired email verification code")
	// errMailerNotConfigured means SMTP is not configured, so no code can be sent.
	errMailerNotConfigured = errors.New("email verification: no mailer configured")
)

// Repository stores verification rows and the pending signed-in code.
type Repository interface {
	// VerifiedMethods returns the DID's verified methods, never nil on success.
	VerifiedMethods(ctx context.Context, did string) ([]string, error)
	// SavePendingCode replaces any pending code for the DID and resets its
	// wrong-attempt count.
	SavePendingCode(ctx context.Context, did, codeHash string, expiresAt time.Time) error
	// ConfirmCode atomically checks codeHash against the DID's pending code:
	// nil records the email verification and consumes the code, ErrInvalidCode
	// counts a wrong attempt, and ErrExpiredCode means there is no live code.
	ConfirmCode(ctx context.Context, did, codeHash string, now time.Time) error
}

// AccountEmailReader reads the address on the account's PDS record.
type AccountEmailReader interface {
	AccountEmail(ctx context.Context, did string) (string, error)
}

// Option configures a Service.
type Option func(*Service)

// WithClock sets the Service's clock.
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// Service sends and checks signed-in email verification codes.
type Service struct {
	isCovesPDS func(origin string) bool
	repo       Repository
	emails     AccountEmailReader
	budget     emailbudget.Budget
	mail       mailer.Mailer
	hashSecret []byte
	now        func() time.Time
}

// NewService returns a Service. isCovesPDS decides whether a session's PDS
// origin is the Coves PDS; a nil isCovesPDS treats every account as hosted
// elsewhere. A nil mail means SMTP is not configured, so requests fail before
// any budget is spent. hashSecret keys the stored code hash.
func NewService(isCovesPDS func(origin string) bool, repo Repository, emails AccountEmailReader, budget emailbudget.Budget, mail mailer.Mailer, hashSecret string, opts ...Option) *Service {
	s := &Service{
		isCovesPDS: isCovesPDS,
		repo:       repo,
		emails:     emails,
		budget:     budget,
		mail:       mail,
		hashSecret: []byte(hashSecret),
		now:        time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// RequestVerification mails a new code to the address on the account's PDS
// record and, only once the send succeeds, stores its keyed hash, replacing
// any pending code. A refused or failed request leaves the earlier pending
// code valid. Budget errors are returned unchanged.
func (s *Service) RequestVerification(ctx context.Context, session *oauth.ClientSessionData) error {
	did, err := s.hostedUnverifiedDID(ctx, session)
	if err != nil {
		return err
	}
	address, err := s.emails.AccountEmail(ctx, did)
	if err != nil {
		return fmt.Errorf("reading the account email from the PDS: %w", err)
	}
	if s.mail == nil {
		return errMailerNotConfigured
	}
	now := s.now().UTC()
	if err := s.budget.Spend(ctx, did, now); err != nil {
		return err
	}
	code, err := randomCode()
	if err != nil {
		return err
	}
	if err := s.mail.Send(ctx, mailer.Message{To: address, Subject: codeEmailSubject, Body: codeEmailBody(code)}); err != nil {
		return fmt.Errorf("sending the verification code: %w", err)
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveCodeTimeout)
	defer cancel()
	if err := s.repo.SavePendingCode(saveCtx, did, s.codeHash(code), now.Add(CodeLifetime)); err != nil {
		return fmt.Errorf("storing the pending verification code: %w", err)
	}
	return nil
}

// ConfirmVerification checks code against the pending code and records the
// verification. It never spends budget and never contacts the PDS.
func (s *Service) ConfirmVerification(ctx context.Context, session *oauth.ClientSessionData, code string) error {
	did, err := s.hostedUnverifiedDID(ctx, session)
	if err != nil {
		return err
	}
	return s.repo.ConfirmCode(ctx, did, s.codeHash(code), s.now().UTC())
}

// VerifiedMethods reports the account's verified methods. It returns nil
// without touching the repository for an account not hosted on the Coves PDS.
func (s *Service) VerifiedMethods(ctx context.Context, session *oauth.ClientSessionData) ([]string, error) {
	if !s.isHosted(session) {
		return nil, nil
	}
	return s.repo.VerifiedMethods(ctx, session.AccountDID.String())
}

// hostedUnverifiedDID returns the session's DID when the account is hosted on
// the Coves PDS and its email is not yet verified.
func (s *Service) hostedUnverifiedDID(ctx context.Context, session *oauth.ClientSessionData) (string, error) {
	if !s.isHosted(session) {
		return "", ErrNotCovesHosted
	}
	did := session.AccountDID.String()
	methods, err := s.repo.VerifiedMethods(ctx, did)
	if err != nil {
		return "", fmt.Errorf("reading verified methods: %w", err)
	}
	if slices.Contains(methods, MethodEmail) {
		return "", ErrAlreadyVerified
	}
	return did, nil
}

// isHosted reports whether the session's PDS origin is the Coves PDS.
func (s *Service) isHosted(session *oauth.ClientSessionData) bool {
	if session == nil || s.isCovesPDS == nil {
		return false
	}
	host, err := url.Parse(session.HostURL)
	if err != nil || host.Scheme == "" || host.Host == "" {
		return false
	}
	return s.isCovesPDS(host.Scheme + "://" + host.Host)
}

// codeHash is hex(HMAC-SHA-256(secret, label || 0x00 || code)).
func (s *Service) codeHash(code string) string {
	mac := hmac.New(sha256.New, s.hashSecret)
	mac.Write([]byte(codeHashLabel))
	mac.Write([]byte{0})
	mac.Write([]byte(code))
	return hex.EncodeToString(mac.Sum(nil))
}

// randomCode returns a uniformly random 6-digit code.
func randomCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", fmt.Errorf("generating the verification code: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// codeEmailBody is the plain-text verification code email.
func codeEmailBody(code string) string {
	return "Your Coves email verification code is " + code + ".\n\n" +
		"Enter it in Coves within 15 minutes.\n\n" +
		"If you did not ask to verify this address, you can ignore this email.\n"
}
