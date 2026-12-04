package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"Coves/internal/core/emailbudget"
)

// postgresSignupEmailBudget is the Postgres-backed emailbudget.SignupBudget.
// It shares the email budget tables with the signed-in budget: the per-address
// windows live in email_budget_account_windows keyed by the caller's keyed
// hash of the address, and every reservation counts against the instance
// total in email_budget_days.
type postgresSignupEmailBudget struct {
	db         *sql.DB
	dailyLimit int
}

// NewSignupEmailBudget returns the sign-up email budget: dailyLimit emails per
// UTC day across the instance, plus the per-address caps.
func NewSignupEmailBudget(db *sql.DB, dailyLimit int) emailbudget.SignupBudget {
	return &postgresSignupEmailBudget{db: db, dailyLimit: dailyLimit}
}

// ReserveSignup records one email for emailKey at now, or refuses it. Unlike
// Spend, the per-address caps are checked even when the daily limit is unset,
// so an address at its cap is always told so rather than skipped.
func (b *postgresSignupEmailBudget) ReserveSignup(ctx context.Context, emailKey string, now time.Time) error {
	return spendEmailBudget(ctx, b.db, b.dailyLimit, emailKey, now)
}

// ReleaseSignup gives back one reservation ReserveSignup made for emailKey at
// the same now: the key's hour and day windows and the instance day each drop
// by one.
func (b *postgresSignupEmailBudget) ReleaseSignup(ctx context.Context, emailKey string, now time.Time) error {
	now = now.UTC()
	hourStart := now.Truncate(time.Hour)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("start signup email budget release: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Same lock order as a reservation: the key's day window, then its hour
	// window, then the day total. The explicit ordered lock is needed because a
	// multi-row UPDATE locks rows in scan order, which can be hour first and
	// deadlock against a concurrent reservation for the same key.
	if _, err := tx.ExecContext(ctx, `
		SELECT 1 FROM email_budget_account_windows
		WHERE did = $1 AND ((window_kind = 'day' AND window_start = $2) OR (window_kind = 'hour' AND window_start = $3))
		ORDER BY window_kind
		FOR UPDATE`, emailKey, dayStart, hourStart); err != nil {
		return fmt.Errorf("lock signup email budget windows: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE email_budget_account_windows SET sent = sent - 1
		WHERE did = $1 AND sent > 0
		  AND ((window_kind = 'day' AND window_start = $2) OR (window_kind = 'hour' AND window_start = $3))`,
		emailKey, dayStart, hourStart); err != nil {
		return fmt.Errorf("release signup email budget windows: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE email_budget_days SET sent = sent - 1
		WHERE day = $1::date AND sent > 0`, dayStart.Format(time.DateOnly)); err != nil {
		return fmt.Errorf("release signup email budget day: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit signup email budget release: %w", err)
	}
	return nil
}
