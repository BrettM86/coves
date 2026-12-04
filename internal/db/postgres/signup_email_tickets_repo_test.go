//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/signupemail"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// B7: Create stores a sent ticket and a skipped ticket as supplied, with no
// wrong attempts and unused.
func TestSignupEmailTicketRepository_Create(t *testing.T) {
	t.Parallel()

	codeHash := "b9c6af9a4396b8c92c09cde9ac71d47aade63c73da4847ec3593b85414c8d16d"
	cases := []struct {
		name     string
		codeHash *string
		wantCode sql.NullString
	}{
		{
			name:     "sent ticket keeps its code hash",
			codeHash: &codeHash,
			wantCode: sql.NullString{String: "b9c6af9a4396b8c92c09cde9ac71d47aade63c73da4847ec3593b85414c8d16d", Valid: true},
		},
		{
			name:     "skipped ticket has no code hash",
			codeHash: nil,
			wantCode: sql.NullString{},
		},
	}

	db := testkit.DB(t)
	repo := NewSignupEmailTicketRepository(db)
	ctx := context.Background()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ticketHash := testkit.UniqueIDWithPrefix(t, "ticket")
			emailHash := testkit.UniqueIDWithPrefix(t, "email")
			require.NoError(t, repo.Create(ctx, signupemail.Ticket{
				TicketHash: ticketHash,
				EmailHash:  emailHash,
				CodeHash:   tc.codeHash,
				ExpiresAt:  time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC),
			}))

			var (
				gotEmail      string
				gotCode       sql.NullString
				gotExpires    string
				gotAttempts   int
				gotUsedAtNull bool
			)
			require.NoError(t, db.QueryRowContext(ctx, `
				SELECT email_hash, code_hash,
				       to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
				       wrong_attempts, used_at IS NULL
				FROM signup_email_tickets WHERE ticket_hash = $1`, ticketHash).
				Scan(&gotEmail, &gotCode, &gotExpires, &gotAttempts, &gotUsedAtNull))
			require.Equal(t, emailHash, gotEmail)
			require.Equal(t, tc.wantCode, gotCode)
			require.Equal(t, "2026-12-01T10:15:00Z", gotExpires)
			require.Equal(t, 0, gotAttempts)
			require.True(t, gotUsedAtNull, "a new ticket is unused")
		})
	}
}

// signupTicketNow is the fixed clock for the redemption repository tests.
var signupTicketNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// seededSignupTicket is a signup_email_tickets row written directly, so a
// test can start from any stored state.
type seededSignupTicket struct {
	codeHash      *string
	wrongAttempts int
	expiresAt     time.Time
	usedAt        *time.Time
}

// seedSignupTicket writes row under a fresh ticket hash and returns the hash.
func seedSignupTicket(t *testing.T, db *sql.DB, row seededSignupTicket) string {
	t.Helper()
	ticketHash := testkit.UniqueIDWithPrefix(t, "ticket")
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO signup_email_tickets (ticket_hash, email_hash, code_hash, wrong_attempts, expires_at, used_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		ticketHash, "c50e3d5af42bc720ab3adf95eac275a99f8324917ab691c0c7b27297282d77e2",
		row.codeHash, row.wrongAttempts, row.expiresAt, row.usedAt)
	require.NoError(t, err, "seeding a signup ticket")
	return ticketHash
}

// signupTicketState reads the redemption columns of one ticket.
func signupTicketState(t *testing.T, db *sql.DB, ticketHash string) (wrongAttempts int, usedAt *time.Time) {
	t.Helper()
	var used sql.NullTime
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT wrong_attempts, used_at FROM signup_email_tickets WHERE ticket_hash = $1`, ticketHash).
		Scan(&wrongAttempts, &used))
	if used.Valid {
		at := used.Time.UTC()
		usedAt = &at
	}
	return wrongAttempts, usedAt
}

// B5: CheckLocked hands decide every stored field of a ticket, and nil for a
// missing one.
func TestSignupEmailTicketRepository_CheckLockedReadsTicket(t *testing.T) {
	t.Parallel()

	codeHash := "b9c6af9a4396b8c92c09cde9ac71d47aade63c73da4847ec3593b85414c8d16d"
	usedAt := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)
	cases := []struct {
		name string
		row  seededSignupTicket
		want signupemail.StoredTicket // TicketHash filled in per row
	}{
		{
			name: "sent, unused ticket",
			row:  seededSignupTicket{codeHash: &codeHash, expiresAt: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)},
			want: signupemail.StoredTicket{
				EmailHash: "c50e3d5af42bc720ab3adf95eac275a99f8324917ab691c0c7b27297282d77e2",
				CodeHash:  &codeHash,
				ExpiresAt: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC),
			},
		},
		{
			name: "skipped ticket with wrong attempts, used",
			row:  seededSignupTicket{wrongAttempts: 3, expiresAt: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC), usedAt: &usedAt},
			want: signupemail.StoredTicket{
				EmailHash:     "c50e3d5af42bc720ab3adf95eac275a99f8324917ab691c0c7b27297282d77e2",
				WrongAttempts: 3,
				ExpiresAt:     time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC),
				UsedAt:        &usedAt,
			},
		},
	}

	db := testkit.DB(t)
	repo := NewSignupEmailTicketRepository(db)
	ctx := context.Background()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ticketHash := seedSignupTicket(t, db, tc.row)
			var got *signupemail.StoredTicket
			require.NoError(t, repo.CheckLocked(ctx, ticketHash, func(stored *signupemail.StoredTicket) (bool, error) {
				got = stored
				return false, nil
			}))
			require.NotNil(t, got, "CheckLocked must pass the stored ticket")
			want := tc.want
			want.TicketHash = ticketHash
			got.ExpiresAt = got.ExpiresAt.UTC()
			if got.UsedAt != nil {
				at := got.UsedAt.UTC()
				got.UsedAt = &at
			}
			require.Equal(t, want, *got)
		})
	}

	t.Run("missing ticket", func(t *testing.T) {
		called := false
		require.NoError(t, repo.CheckLocked(ctx, testkit.UniqueIDWithPrefix(t, "noticket"), func(stored *signupemail.StoredTicket) (bool, error) {
			called = true
			require.Nil(t, stored, "a missing ticket is passed as nil")
			return false, nil
		}))
		require.True(t, called, "CheckLocked calls decide for a missing ticket")
	})
}

// B5: eight concurrent checks that count a wrong code while the ticket is
// under five wrong attempts count exactly five, and the stored count never
// passes five.
func TestSignupEmailTicketRepository_CheckLockedCountsWrongCodesConcurrently(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	repo := NewSignupEmailTicketRepository(db)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	codeHash := "b9c6af9a4396b8c92c09cde9ac71d47aade63c73da4847ec3593b85414c8d16d"
	ticketHash := seedSignupTicket(t, db, seededSignupTicket{codeHash: &codeHash, expiresAt: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)})

	const callers = 8
	start := make(chan struct{})
	type outcome struct {
		counted bool
		err     error
	}
	results := make(chan outcome, callers)
	for range callers {
		go func() {
			<-start
			counted := false
			err := repo.CheckLocked(ctx, ticketHash, func(stored *signupemail.StoredTicket) (bool, error) {
				counted = stored.WrongAttempts < signupemail.MaxWrongCodes
				return counted, nil
			})
			results <- outcome{counted: counted, err: err}
		}()
	}
	close(start)

	counted := 0
	for range callers {
		r := <-results
		require.NoError(t, r.err)
		if r.counted {
			counted++
		}
	}
	require.Equal(t, 5, counted, "exactly five wrong codes are counted")
	attempts, usedAt := signupTicketState(t, db, ticketHash)
	require.Equal(t, 5, attempts, "the stored wrong-attempt count stops at five")
	require.Nil(t, usedAt, "a wrong code does not use the ticket")
}

// B5: eight concurrent claims of one ticket succeed exactly once.
func TestSignupEmailTicketRepository_ClaimConcurrently(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	repo := NewSignupEmailTicketRepository(db)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	codeHash := "b9c6af9a4396b8c92c09cde9ac71d47aade63c73da4847ec3593b85414c8d16d"
	ticketHash := seedSignupTicket(t, db, seededSignupTicket{codeHash: &codeHash, expiresAt: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)})

	const callers = 8
	start := make(chan struct{})
	type outcome struct {
		claimed bool
		err     error
	}
	results := make(chan outcome, callers)
	for range callers {
		go func() {
			<-start
			claimed, err := repo.Claim(ctx, ticketHash, signupTicketNow)
			results <- outcome{claimed: claimed, err: err}
		}()
	}
	close(start)

	claimed := 0
	for range callers {
		r := <-results
		require.NoError(t, r.err)
		if r.claimed {
			claimed++
		}
	}
	require.Equal(t, 1, claimed, "exactly one concurrent claim succeeds")
	_, usedAt := signupTicketState(t, db, ticketHash)
	require.NotNil(t, usedAt, "the claimed ticket is used")
	require.Equal(t, signupTicketNow, *usedAt, "used_at is the claim time")
}

// B5: Claim takes only an unused, unvoided, unexpired ticket; Release makes a
// claimed ticket claimable again.
func TestSignupEmailTicketRepository_ClaimAndRelease(t *testing.T) {
	t.Parallel()

	codeHash := "b9c6af9a4396b8c92c09cde9ac71d47aade63c73da4847ec3593b85414c8d16d"
	earlierUse := time.Date(2026, 12, 1, 9, 55, 0, 0, time.UTC)
	cases := []struct {
		name        string
		row         seededSignupTicket
		release     bool // Release before the claim
		wantClaimed bool
		wantUsedAt  *time.Time
	}{
		{
			name:        "fresh ticket is claimed",
			row:         seededSignupTicket{codeHash: &codeHash, expiresAt: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)},
			wantClaimed: true,
			wantUsedAt:  &signupTicketNow,
		},
		{
			name:        "skipped ticket with four wrong attempts is claimed",
			row:         seededSignupTicket{wrongAttempts: 4, expiresAt: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)},
			wantClaimed: true,
			wantUsedAt:  &signupTicketNow,
		},
		{
			name:        "released ticket is claimed again",
			row:         seededSignupTicket{codeHash: &codeHash, expiresAt: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC), usedAt: &earlierUse},
			release:     true,
			wantClaimed: true,
			wantUsedAt:  &signupTicketNow,
		},
		{
			name:       "used ticket is refused",
			row:        seededSignupTicket{codeHash: &codeHash, expiresAt: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC), usedAt: &earlierUse},
			wantUsedAt: &earlierUse,
		},
		{
			name: "voided ticket is refused",
			row:  seededSignupTicket{codeHash: &codeHash, wrongAttempts: 5, expiresAt: time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)},
		},
		{
			name: "ticket expiring now is refused",
			row:  seededSignupTicket{codeHash: &codeHash, expiresAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)},
		},
		{
			name: "expired ticket is refused",
			row:  seededSignupTicket{codeHash: &codeHash, expiresAt: time.Date(2026, 12, 1, 9, 45, 0, 0, time.UTC)},
		},
	}

	db := testkit.DB(t)
	repo := NewSignupEmailTicketRepository(db)
	ctx := context.Background()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ticketHash := seedSignupTicket(t, db, tc.row)
			if tc.release {
				require.NoError(t, repo.Release(ctx, ticketHash))
			}
			claimed, err := repo.Claim(ctx, ticketHash, signupTicketNow)
			require.NoError(t, err)
			require.Equal(t, tc.wantClaimed, claimed, "Claim result")
			_, usedAt := signupTicketState(t, db, ticketHash)
			require.Equal(t, tc.wantUsedAt, usedAt, "used_at after the claim")
		})
	}

	t.Run("missing ticket is refused", func(t *testing.T) {
		claimed, err := repo.Claim(ctx, testkit.UniqueIDWithPrefix(t, "noticket"), signupTicketNow)
		require.NoError(t, err)
		require.False(t, claimed, "Claim of a missing ticket")
	})
}

// Literal vectors for redeeming a ticket through TicketRedeemer with the
// hash secret below: hex(SHA-256(ticket)), and the keyed hashes of the
// address and the code.
const (
	redeemSecret     = "signup-test-cursor-secret-0123456789"
	redeemTicket     = "dGlja2V0LW9uZS0wMTIzNDU2Nzg5YWJjZGVmZ2hpams"
	redeemTicketHash = "9542e81ae7eb276f7cef6f7c06257dcfbf8ca80bf9f5c4f73821f3f9ec36a205"
	redeemEmail      = "new.member@example.com"
	redeemCode       = "042917"
	redeemCodeHash   = "b9c6af9a4396b8c92c09cde9ac71d47aade63c73da4847ec3593b85414c8d16d"
	redeemWrongCode  = "999999"
)

// seedRedeemTicket writes the redeem ticket, unused, with the code sent and
// wrongAttempts already counted. Each test has its own database clone, so
// the fixed ticket hash does not collide.
func seedRedeemTicket(t *testing.T, db *sql.DB, wrongAttempts int) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO signup_email_tickets (ticket_hash, email_hash, code_hash, wrong_attempts, expires_at)
		VALUES ($1, $2, $3, $4, $5)`,
		redeemTicketHash, "c50e3d5af42bc720ab3adf95eac275a99f8324917ab691c0c7b27297282d77e2",
		redeemCodeHash, wrongAttempts, signupTicketNow.Add(10*time.Minute))
	require.NoError(t, err, "seeding the redeem ticket")
}

// checkOutcome is one TicketRedeemer.Check answer.
type checkOutcome struct {
	verified bool
	err      error
}

// startCheck runs Check in a goroutine and returns the channel its answer
// arrives on.
func startCheck(ctx context.Context, redeemer *signupemail.TicketRedeemer, code string) <-chan checkOutcome {
	done := make(chan checkOutcome, 1)
	go func() {
		verified, err := redeemer.Check(ctx, redeemTicket, redeemEmail, &code)
		done <- checkOutcome{verified: verified, err: err}
	}()
	return done
}

// lockWaiters counts the backends of this test's database that are waiting
// on a lock. It queries through the lock-holding transaction because the
// clone's pool has only three connections, all in use by then, and clears
// the transaction's activity snapshot first so each call sees fresh state.
func lockWaiters(ctx context.Context, t *testing.T, holder *sql.Tx) int {
	t.Helper()
	_, err := holder.ExecContext(ctx, `SELECT pg_stat_clear_snapshot()`)
	require.NoError(t, err)
	var n int
	require.NoError(t, holder.QueryRowContext(ctx, `
		SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n))
	return n
}

// waitForLockWaitersOrAnswer polls until want backends wait on a lock, or
// until answer delivers (a Check that never waited). It returns the answer
// when one arrived first.
func waitForLockWaitersOrAnswer(ctx context.Context, t *testing.T, holder *sql.Tx, want int, answer <-chan checkOutcome) *checkOutcome {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if lockWaiters(ctx, t, holder) >= want {
			return nil
		}
		select {
		case got := <-answer:
			return &got
		case <-ctx.Done():
			t.Fatalf("waiting for %d lock waiters: %v", want, ctx.Err())
			return nil
		case <-ticker.C:
		}
	}
}

// B5 (DoD 5): every code comparison takes an attempt slot under the row
// lock. With four wrong codes counted, a fifth wrong code and then the
// correct code arrive while another transaction holds the ticket row. The
// fifth wrong code voids the ticket, so the correct code queued behind it is
// refused: it must not be compared against a count read before the fifth
// wrong code landed.
func TestTicketRedeemer_CorrectCodeQueuedBehindFifthWrongCodeIsRefused(t *testing.T) {
	db := testkit.DB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	seedRedeemTicket(t, db, 4)
	redeemer := signupemail.NewTicketRedeemer(NewSignupEmailTicketRepository(db), redeemSecret,
		func() time.Time { return signupTicketNow })

	holder, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback() }()
	_, err = holder.ExecContext(ctx,
		`SELECT 1 FROM signup_email_tickets WHERE ticket_hash = $1 FOR UPDATE`, redeemTicketHash)
	require.NoError(t, err, "holding the ticket row lock")

	wrong := startCheck(ctx, redeemer, redeemWrongCode)
	if early := waitForLockWaitersOrAnswer(ctx, t, holder, 1, wrong); early != nil {
		t.Fatalf("the fifth wrong code was answered (%+v) while the ticket row was locked", *early)
	}
	correct := startCheck(ctx, redeemer, redeemCode)
	early := waitForLockWaitersOrAnswer(ctx, t, holder, 2, correct)
	require.NoError(t, holder.Rollback())

	correctGot := early
	if correctGot == nil {
		got := <-correct
		correctGot = &got
	}
	wrongGot := <-wrong
	require.ErrorIs(t, wrongGot.err, signupemail.ErrInvalidCode, "the fifth wrong code")
	require.ErrorIs(t, correctGot.err, signupemail.ErrInvalidTicket,
		"the correct code queued behind the fifth wrong code must find the ticket void")
	require.False(t, correctGot.verified, "a voided ticket never verifies the address")
	attempts, usedAt := signupTicketState(t, db, redeemTicketHash)
	require.Equal(t, 5, attempts, "the stored wrong-attempt count stops at five")
	require.Nil(t, usedAt, "Check never uses the ticket")
}

// B5 (DoD 4, 5): a wrong code that arrives while a concurrent request is
// claiming or voiding the ticket loses the race. Once that request commits,
// the ticket is refused and the wrong code is not counted.
func TestTicketRedeemer_WrongCodeLosingRaceIsRefusedUncounted(t *testing.T) {
	cases := []struct {
		name         string
		concurrent   string
		wantAttempts int
	}{
		{
			name:         "ticket claimed concurrently",
			concurrent:   `UPDATE signup_email_tickets SET used_at = $2 WHERE ticket_hash = $1`,
			wantAttempts: 2,
		},
		{
			name:         "ticket voided concurrently",
			concurrent:   `UPDATE signup_email_tickets SET wrong_attempts = 5 WHERE ticket_hash = $1 AND $2::timestamptz IS NOT NULL`,
			wantAttempts: 5,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testkit.DB(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			seedRedeemTicket(t, db, 2)
			redeemer := signupemail.NewTicketRedeemer(NewSignupEmailTicketRepository(db), redeemSecret,
				func() time.Time { return signupTicketNow })

			holder, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback() }()
			_, err = holder.ExecContext(ctx, tc.concurrent, redeemTicketHash, signupTicketNow)
			require.NoError(t, err, "the concurrent request's update")

			wrong := startCheck(ctx, redeemer, redeemWrongCode)
			if early := waitForLockWaitersOrAnswer(ctx, t, holder, 1, wrong); early != nil {
				t.Fatalf("the wrong code was answered (%+v) while the ticket row was locked", *early)
			}
			require.NoError(t, holder.Commit())

			got := <-wrong
			require.ErrorIs(t, got.err, signupemail.ErrInvalidTicket, "a wrong code that lost the race")
			require.False(t, got.verified)
			attempts, _ := signupTicketState(t, db, redeemTicketHash)
			require.Equal(t, tc.wantAttempts, attempts, "the losing wrong code is not counted")
		})
	}
}
