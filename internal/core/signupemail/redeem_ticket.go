package signupemail

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"
)

// MaxWrongCodes is the number of wrong codes after which a ticket is void.
const MaxWrongCodes = 5

var (
	// ErrInvalidTicket means the ticket is unknown, used, void or for another address.
	ErrInvalidTicket = errors.New("invalid signup ticket")
	// ErrExpiredTicket means the ticket's lifetime has passed.
	ErrExpiredTicket = errors.New("expired signup ticket")
	// ErrInvalidCode means the submitted code does not match.
	ErrInvalidCode = errors.New("invalid email code")
	// ErrCodeRequired means a code was sent but none was submitted.
	ErrCodeRequired = errors.New("email code required")
	// ErrCodeNotExpected means a code was submitted for a skipped ticket.
	ErrCodeNotExpected = errors.New("email code not expected")
)

// StoredTicket is a ticket row as stored.
type StoredTicket struct {
	TicketHash, EmailHash string
	CodeHash              *string
	WrongAttempts         int
	ExpiresAt             time.Time
	UsedAt                *time.Time
}

// TicketRedeemer checks, claims and releases signup tickets.
type TicketRedeemer struct {
	repo       TicketRepository
	hashSecret []byte
	now        func() time.Time
}

// NewTicketRedeemer builds a TicketRedeemer. A nil now uses time.Now.
func NewTicketRedeemer(repo TicketRepository, hashSecret string, now func() time.Time) *TicketRedeemer {
	if now == nil {
		now = time.Now
	}
	return &TicketRedeemer{repo: repo, hashSecret: []byte(hashSecret), now: now}
}

// Check verifies a ticket, address and code without claiming the ticket. It
// reports whether the address was verified by a code. A nil code means the
// field was absent. Only a wrong code is counted against the ticket. The
// whole check runs under the ticket's row lock, so every code comparison
// sees the wrong codes counted before it and at most MaxWrongCodes wrong
// codes are ever compared.
func (r *TicketRedeemer) Check(ctx context.Context, ticket, email string, code *string) (bool, error) {
	if ticket == "" {
		return false, ErrInvalidTicket
	}
	verified := false
	err := r.repo.CheckLocked(ctx, hashTicket(ticket), func(stored *StoredTicket) (bool, error) {
		if stored == nil || stored.UsedAt != nil || stored.WrongAttempts >= MaxWrongCodes {
			return false, ErrInvalidTicket
		}
		normalized, ok := normalizeEmail(email)
		if !ok || !hashesEqual(keyedHash(r.hashSecret, emailHashLabel, normalized), stored.EmailHash) {
			return false, ErrInvalidTicket
		}
		if !stored.ExpiresAt.After(r.now()) {
			return false, ErrExpiredTicket
		}
		if stored.CodeHash == nil {
			if code != nil {
				return false, ErrCodeNotExpected
			}
			return false, nil
		}
		if code == nil || *code == "" {
			return false, ErrCodeRequired
		}
		if hashesEqual(keyedHash(r.hashSecret, codeHashLabel, *code), *stored.CodeHash) {
			verified = true
			return false, nil
		}
		return true, ErrInvalidCode
	})
	if err != nil {
		// Either one of the answers above or a storage error the repository
		// already wrapped.
		return false, err
	}
	return verified, nil
}

// Claim marks the ticket used. A ticket that is used, void, expired or
// missing answers ErrInvalidTicket.
func (r *TicketRedeemer) Claim(ctx context.Context, ticket string) error {
	claimed, err := r.repo.Claim(ctx, hashTicket(ticket), r.now())
	if err != nil {
		return fmt.Errorf("claim signup ticket: %w", err)
	}
	if !claimed {
		return ErrInvalidTicket
	}
	return nil
}

// Release frees a claimed ticket so it can be used again.
func (r *TicketRedeemer) Release(ctx context.Context, ticket string) error {
	if err := r.repo.Release(ctx, hashTicket(ticket)); err != nil {
		return fmt.Errorf("release signup ticket: %w", err)
	}
	return nil
}

// hashesEqual compares two hex hashes in constant time.
func hashesEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
