package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/emailbudget"
)

// postgresEmailBudget is the Postgres-backed emailbudget.Budget.
type postgresEmailBudget struct {
	db         *sql.DB
	dailyLimit int
}

// NewEmailBudget returns an email budget that allows dailyLimit emails per UTC
// day across the instance, plus the per-account caps.
func NewEmailBudget(db *sql.DB, dailyLimit int) emailbudget.Budget {
	return &postgresEmailBudget{db: db, dailyLimit: dailyLimit}
}

// Spend records one email for did at now, or refuses it.
//
// The windows are fixed in UTC: the instance total and the per-account daily
// cap count the UTC calendar day of now, the per-account hourly cap its UTC
// clock hour. The checks and the increments run in one transaction holding
// the account's window rows and then the day's total row, always in that
// order, so concurrent spends cannot overshoot a cap and a refused spend
// consumes nothing.
func (b *postgresEmailBudget) Spend(ctx context.Context, did string, now time.Time) error {
	if b.dailyLimit <= 0 {
		return emailbudget.ErrDailyBudgetExhausted
	}
	return spendEmailBudget(ctx, b.db, b.dailyLimit, did, now)
}

// spendEmailBudget records one email for key at now, or refuses it: the
// key's hour and day windows are checked first (ErrAccountLimitReached), then
// the instance total for the day (ErrDailyBudgetExhausted). A dailyLimit of
// zero or less refuses every email that passes the window checks. A refusal
// rolls back, so it writes nothing.
func spendEmailBudget(ctx context.Context, db *sql.DB, dailyLimit int, did string, now time.Time) error {
	now = now.UTC()
	hourStart := now.Truncate(time.Hour)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	day := dayStart.Format(time.DateOnly)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("start email budget transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO email_budget_account_windows (did, window_kind, window_start)
		VALUES ($1, 'day', $2), ($1, 'hour', $3)
		ON CONFLICT DO NOTHING`, did, dayStart, hourStart); err != nil {
		return fmt.Errorf("create email budget account windows: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT window_kind, sent FROM email_budget_account_windows
		WHERE did = $1 AND ((window_kind = 'day' AND window_start = $2) OR (window_kind = 'hour' AND window_start = $3))
		ORDER BY window_kind
		FOR UPDATE`, did, dayStart, hourStart)
	if err != nil {
		return fmt.Errorf("lock email budget account windows: %w", err)
	}
	var daySent, hourSent int
	for rows.Next() {
		var kind string
		var sent int
		if err := rows.Scan(&kind, &sent); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read email budget account window: %w", err)
		}
		if kind == "day" {
			daySent = sent
		} else {
			hourSent = sent
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("read email budget account windows: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read email budget account windows: %w", err)
	}
	if hourSent >= emailbudget.PerAccountHourlyLimit || daySent >= emailbudget.PerAccountDailyLimit {
		return emailbudget.ErrAccountLimitReached
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO email_budget_days (day, sent) VALUES ($1::date, 0)
		ON CONFLICT DO NOTHING`, day); err != nil {
		return fmt.Errorf("create email budget day: %w", err)
	}
	var totalSent int
	err = tx.QueryRowContext(ctx, `
		UPDATE email_budget_days SET sent = sent + 1
		WHERE day = $1::date AND sent < $2
		RETURNING sent`, day, dailyLimit).Scan(&totalSent)
	if errors.Is(err, sql.ErrNoRows) {
		return emailbudget.ErrDailyBudgetExhausted
	}
	if err != nil {
		return fmt.Errorf("spend email budget day: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE email_budget_account_windows SET sent = sent + 1
		WHERE did = $1 AND ((window_kind = 'day' AND window_start = $2) OR (window_kind = 'hour' AND window_start = $3))`,
		did, dayStart, hourStart); err != nil {
		return fmt.Errorf("spend email budget account windows: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit email budget spend: %w", err)
	}
	return nil
}
