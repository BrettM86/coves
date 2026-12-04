//go:build integration

package signupemail_test

import (
	"context"
	"testing"
	"time"

	"Coves/internal/core/mailer"
	"Coves/internal/core/signupemail"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// rcSentMailer accepts every message.
type rcSentMailer struct{}

func (rcSentMailer) Send(context.Context, mailer.Message) error { return nil }

// B7: a request deletes tickets that expired before now, keeps unexpired ones
// and stores its own.
func TestRequestCode_DeletesExpiredTickets(t *testing.T) {
	db := testkit.DB(t)
	ctx := context.Background()

	seeds := []struct {
		label     string
		expiresAt string
	}{
		{label: "expired-long-ago", expiresAt: "2026-11-30T10:00:00Z"},
		{label: "expired-just-now", expiresAt: "2026-12-01T09:59:59Z"},
		{label: "unexpired-soon", expiresAt: "2026-12-01T10:00:01Z"},
		{label: "unexpired-later", expiresAt: "2026-12-01T10:14:00Z"},
	}
	hashes := map[string]string{}
	for _, seed := range seeds {
		hash := testkit.UniqueIDWithPrefix(t, "seedticket")
		hashes[hash] = seed.label
		_, err := db.ExecContext(ctx, `
			INSERT INTO signup_email_tickets (ticket_hash, email_hash, code_hash, expires_at, created_at)
			VALUES ($1, $2, NULL, $3, '2026-11-30T09:00:00Z')`,
			hash, testkit.UniqueIDWithPrefix(t, "seedemail"), seed.expiresAt)
		require.NoError(t, err)
	}

	svc := signupemail.NewService(rcTurnstile{}, &rcBudget{}, rcSentMailer{},
		postgres.NewSignupEmailTicketRepository(db),
		"signup-test-cursor-secret-0123456789",
		signupemail.WithClock(func() time.Time { return rcNow }))
	resp, err := svc.RequestCode(ctx, signupemail.RequestCodeRequest{
		Email:          "alice@example.com",
		TurnstileToken: "turnstile-token",
		RemoteIP:       "198.51.100.48",
	})
	require.NoError(t, err)
	require.NotNil(t, resp)

	rows, err := db.QueryContext(ctx, `
		SELECT ticket_hash, to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM signup_email_tickets ORDER BY expires_at`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var remaining []string
	for rows.Next() {
		var hash, expiresAt string
		require.NoError(t, rows.Scan(&hash, &expiresAt))
		label, seeded := hashes[hash]
		if !seeded {
			label = "new"
		}
		remaining = append(remaining, label+" "+expiresAt)
	}
	require.NoError(t, rows.Err())

	require.Equal(t, []string{
		"unexpired-soon 2026-12-01T10:00:01Z",
		"unexpired-later 2026-12-01T10:14:00Z",
		"new 2026-12-01T10:15:00Z",
	}, remaining)
}
