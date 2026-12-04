package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/signupemail"
)

// postgresSignupEmailTicketRepository stores sign-up email tickets.
type postgresSignupEmailTicketRepository struct {
	db *sql.DB
}

// NewSignupEmailTicketRepository returns the sign-up ticket repository.
func NewSignupEmailTicketRepository(db *sql.DB) signupemail.TicketRepository {
	return &postgresSignupEmailTicketRepository{db: db}
}

// Create stores a new, unused ticket.
func (r *postgresSignupEmailTicketRepository) Create(ctx context.Context, t signupemail.Ticket) error {
	if _, err := r.db.ExecContext(ctx, `
		INSERT INTO signup_email_tickets (ticket_hash, email_hash, code_hash, expires_at)
		VALUES ($1, $2, $3, $4)`,
		t.TicketHash, t.EmailHash, t.CodeHash, t.ExpiresAt.UTC()); err != nil {
		return fmt.Errorf("insert signup email ticket: %w", err)
	}
	return nil
}

// DeleteExpired removes every ticket whose expiry is before now.
func (r *postgresSignupEmailTicketRepository) DeleteExpired(ctx context.Context, now time.Time) error {
	if _, err := r.db.ExecContext(ctx, `
		DELETE FROM signup_email_tickets WHERE expires_at < $1`, now.UTC()); err != nil {
		return fmt.Errorf("delete expired signup email tickets: %w", err)
	}
	return nil
}

// CheckLocked reads the ticket under a row lock and calls decide with it, or
// with nil when there is none. When decide reports a wrong code, the wrong
// attempt is counted in the same transaction, so a concurrent check of the
// same ticket waits for the lock and then sees the new count.
func (r *postgresSignupEmailTicketRepository) CheckLocked(ctx context.Context, ticketHash string, decide func(*signupemail.StoredTicket) (bool, error)) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin signup ticket check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		t        signupemail.StoredTicket
		codeHash sql.NullString
		usedAt   sql.NullTime
	)
	stored := &t
	err = tx.QueryRowContext(ctx, `
		SELECT ticket_hash, email_hash, code_hash, wrong_attempts, expires_at, used_at
		FROM signup_email_tickets WHERE ticket_hash = $1
		FOR UPDATE`, ticketHash).
		Scan(&t.TicketHash, &t.EmailHash, &codeHash, &t.WrongAttempts, &t.ExpiresAt, &usedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		stored = nil
	case err != nil:
		return fmt.Errorf("lock signup email ticket: %w", err)
	default:
		if codeHash.Valid {
			t.CodeHash = &codeHash.String
		}
		if usedAt.Valid {
			t.UsedAt = &usedAt.Time
		}
	}

	wrongCode, decideErr := decide(stored)
	if !wrongCode {
		return decideErr
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE signup_email_tickets SET wrong_attempts = wrong_attempts + 1
		WHERE ticket_hash = $1`, ticketHash); err != nil {
		return fmt.Errorf("record wrong signup code: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit wrong signup code: %w", err)
	}
	return decideErr
}

// Claim marks an unused, unvoided, unexpired ticket used. It reports false
// when another caller claimed it first or the ticket cannot be claimed.
func (r *postgresSignupEmailTicketRepository) Claim(ctx context.Context, ticketHash string, now time.Time) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE signup_email_tickets SET used_at = $2
		WHERE ticket_hash = $1 AND used_at IS NULL AND wrong_attempts < $3 AND expires_at > $2`,
		ticketHash, now.UTC(), signupemail.MaxWrongCodes)
	if err != nil {
		return false, fmt.Errorf("claim signup email ticket: %w", err)
	}
	return rowsChanged(res)
}

// Release marks a ticket unused again.
func (r *postgresSignupEmailTicketRepository) Release(ctx context.Context, ticketHash string) error {
	if _, err := r.db.ExecContext(ctx, `
		UPDATE signup_email_tickets SET used_at = NULL WHERE ticket_hash = $1`, ticketHash); err != nil {
		return fmt.Errorf("release signup email ticket: %w", err)
	}
	return nil
}

// rowsChanged reports whether an update changed exactly one row.
func rowsChanged(res sql.Result) (bool, error) {
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read affected rows: %w", err)
	}
	return n == 1, nil
}
