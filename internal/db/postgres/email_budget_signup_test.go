//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"

	"Coves/internal/core/emailbudget"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// Signup budget keys: opaque per-address keys the service derives. Key A is
// the alice@example.com budget-key test vector.
const (
	signupKeyA = "adff0b31f4c761434e15be4546f95b9082faf5ec7d7f29f14a9eee54f01e0d03"
	signupKeyB = "5b2c0e6f1d9a4b7c8e3f2a1d0c9b8a7f6e5d4c3b2a19087f6e5d4c3b2a190871"
)

// signupBudgetStep is one ReserveSignup or ReleaseSignup call and the error it
// must return (nil = allowed).
type signupBudgetStep struct {
	release bool
	key     string
	at      string
	want    error
}

func reservesAt(key string, want error, instants ...string) []signupBudgetStep {
	out := make([]signupBudgetStep, 0, len(instants))
	for _, at := range instants {
		out = append(out, signupBudgetStep{key: key, at: at, want: want})
	}
	return out
}

// signupWindowSeed is a per-address window row inserted before the steps run.
type signupWindowSeed struct {
	key, kind, start string
	sent             int
}

// emailBudgetCounters lists every non-zero counter in both budget tables:
// "<key> <hour|day> <window start> <sent>" and "instance <day> <sent>". A
// counter at zero and a missing row both mean nothing is counted.
func emailBudgetCounters(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `
		SELECT line FROM (
			SELECT did || ' ' || window_kind || ' ' ||
			       to_char(window_start AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') || ' ' || sent AS line
			FROM email_budget_account_windows WHERE sent <> 0
			UNION ALL
			SELECT 'instance ' || to_char(day, 'YYYY-MM-DD') || ' ' || sent
			FROM email_budget_days WHERE sent <> 0
		) counters ORDER BY line`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		out = append(out, line)
	}
	require.NoError(t, rows.Err())
	return out
}

// B6: ReserveSignup checks the per-address windows before the instance
// total, a refusal writes nothing, and ReleaseSignup undoes exactly one
// reservation. Each scenario runs on its own fresh database.
func TestSignupEmailBudget_ReserveAndRelease(t *testing.T) {
	t.Parallel()

	scenarios := []struct {
		name       string
		dailyLimit int
		seed       []signupWindowSeed
		steps      []signupBudgetStep
		want       []string
	}{
		{
			name:       "an address may reserve 15 a UTC day across hours, the 16th in a new hour is refused",
			dailyLimit: 100,
			steps: concatSignupSteps(
				reservesAt(signupKeyA, nil, "2026-12-01T01:00:00Z", "2026-12-01T01:10:00Z", "2026-12-01T01:20:00Z", "2026-12-01T01:30:00Z"),
				reservesAt(signupKeyA, nil, "2026-12-01T02:00:00Z", "2026-12-01T02:10:00Z", "2026-12-01T02:20:00Z", "2026-12-01T02:30:00Z"),
				reservesAt(signupKeyA, nil, "2026-12-01T03:00:00Z", "2026-12-01T03:10:00Z", "2026-12-01T03:20:00Z", "2026-12-01T03:30:00Z"),
				reservesAt(signupKeyA, nil, "2026-12-01T04:00:00Z", "2026-12-01T04:10:00Z", "2026-12-01T04:20:00Z"),
				reservesAt(signupKeyA, emailbudget.ErrAccountLimitReached, "2026-12-01T05:00:00Z"),
			),
			want: []string{
				signupKeyA + " day 2026-12-01T00:00:00Z 15",
				signupKeyA + " hour 2026-12-01T01:00:00Z 4",
				signupKeyA + " hour 2026-12-01T02:00:00Z 4",
				signupKeyA + " hour 2026-12-01T03:00:00Z 4",
				signupKeyA + " hour 2026-12-01T04:00:00Z 3",
				"instance 2026-12-01 15",
			},
		},
		{
			name:       "an address at its hourly cap is refused for the address even when the instance total is spent",
			dailyLimit: 5,
			steps: concatSignupSteps(
				reservesAt(signupKeyA, nil, "2026-12-01T10:00:00Z", "2026-12-01T10:01:00Z", "2026-12-01T10:02:00Z", "2026-12-01T10:03:00Z", "2026-12-01T10:04:00Z"),
				reservesAt(signupKeyA, emailbudget.ErrAccountLimitReached, "2026-12-01T10:05:00Z"),
			),
			want: []string{
				signupKeyA + " day 2026-12-01T00:00:00Z 5",
				signupKeyA + " hour 2026-12-01T10:00:00Z 5",
				"instance 2026-12-01 5",
			},
		},
		{
			name:       "an address at its hourly cap is refused for the address even when the daily limit is zero",
			dailyLimit: 0,
			seed: []signupWindowSeed{
				{key: signupKeyA, kind: "hour", start: "2026-12-01T10:00:00Z", sent: 5},
				{key: signupKeyA, kind: "day", start: "2026-12-01T00:00:00Z", sent: 5},
			},
			steps: reservesAt(signupKeyA, emailbudget.ErrAccountLimitReached, "2026-12-01T10:30:00Z"),
			want: []string{
				signupKeyA + " day 2026-12-01T00:00:00Z 5",
				signupKeyA + " hour 2026-12-01T10:00:00Z 5",
			},
		},
		{
			name:       "an address under its caps is refused for the instance when the daily limit is zero, writing nothing",
			dailyLimit: 0,
			steps:      reservesAt(signupKeyA, emailbudget.ErrDailyBudgetExhausted, "2026-12-01T10:00:00Z"),
			want:       []string{},
		},
		{
			name:       "an address under its caps is refused once other addresses spent the instance total, writing nothing for it",
			dailyLimit: 2,
			steps: concatSignupSteps(
				reservesAt(signupKeyB, nil, "2026-12-01T10:00:00Z", "2026-12-01T10:00:30Z"),
				reservesAt(signupKeyA, emailbudget.ErrDailyBudgetExhausted, "2026-12-01T10:01:00Z"),
			),
			want: []string{
				signupKeyB + " day 2026-12-01T00:00:00Z 2",
				signupKeyB + " hour 2026-12-01T10:00:00Z 2",
				"instance 2026-12-01 2",
			},
		},
		{
			name:       "a release at the same instant undoes exactly that reservation",
			dailyLimit: 10,
			steps: []signupBudgetStep{
				{key: signupKeyA, at: "2026-12-01T10:00:00Z"},
				{key: signupKeyA, at: "2026-12-01T11:10:00Z"},
				{release: true, key: signupKeyA, at: "2026-12-01T11:10:00Z"},
			},
			want: []string{
				signupKeyA + " day 2026-12-01T00:00:00Z 1",
				signupKeyA + " hour 2026-12-01T10:00:00Z 1",
				"instance 2026-12-01 1",
			},
		},
		{
			name:       "rows hold the supplied key verbatim",
			dailyLimit: 10,
			steps:      reservesAt(signupKeyB, nil, "2026-12-01T10:00:00Z"),
			want: []string{
				signupKeyB + " day 2026-12-01T00:00:00Z 1",
				signupKeyB + " hour 2026-12-01T10:00:00Z 1",
				"instance 2026-12-01 1",
			},
		},
	}

	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			ctx := context.Background()
			for _, seed := range scenario.seed {
				_, err := db.ExecContext(ctx, `
					INSERT INTO email_budget_account_windows (did, window_kind, window_start, sent)
					VALUES ($1, $2, $3, $4)`, seed.key, seed.kind, mustParseInstant(t, seed.start), seed.sent)
				require.NoError(t, err)
			}

			budget := NewSignupEmailBudget(db, scenario.dailyLimit)
			for i, step := range scenario.steps {
				at := mustParseInstant(t, step.at)
				var got error
				op := "reserve"
				if step.release {
					op = "release"
					got = budget.ReleaseSignup(ctx, step.key, at)
				} else {
					got = budget.ReserveSignup(ctx, step.key, at)
				}
				if !errors.Is(got, step.want) {
					t.Fatalf("step %d (%s at %s): got %v, want %s", i+1, op, step.at, got, describeWant(step.want))
				}
			}

			require.Equal(t, scenario.want, emailBudgetCounters(t, db))
		})
	}
}

func concatSignupSteps(groups ...[]signupBudgetStep) []signupBudgetStep {
	var out []signupBudgetStep
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// B6: eight simultaneous reservations for one address admit exactly the
// hourly cap. Not parallel: it opens a wide connection pool.
func TestSignupEmailBudget_ConcurrentReserve(t *testing.T) {
	const reservers = 8

	db := testkit.DB(t)
	db.SetMaxOpenConns(concurrentSpendPool)
	db.SetMaxIdleConns(concurrentSpendPool)
	budget := NewSignupEmailBudget(db, 100)
	ctx := context.Background()
	at := mustParseInstant(t, "2026-12-01T10:00:00Z")

	start := make(chan struct{})
	var ready, done sync.WaitGroup
	results := make([]error, reservers)
	for i := 0; i < reservers; i++ {
		ready.Add(1)
		done.Add(1)
		go func(i int) {
			defer done.Done()
			ready.Done()
			<-start
			results[i] = budget.ReserveSignup(ctx, signupKeyA, at)
		}(i)
	}
	ready.Wait()
	close(start)
	done.Wait()

	allowed, refused := 0, 0
	for i, err := range results {
		switch {
		case err == nil:
			allowed++
		case errors.Is(err, emailbudget.ErrAccountLimitReached):
			refused++
		default:
			t.Errorf("reservation %d: got %v, want nil or %v", i+1, err, emailbudget.ErrAccountLimitReached)
		}
	}
	require.Equal(t, 5, allowed, "allowed reservations")
	require.Equal(t, 3, refused, "refused reservations")
	require.Equal(t, []string{
		signupKeyA + " day 2026-12-01T00:00:00Z 5",
		signupKeyA + " hour 2026-12-01T10:00:00Z 5",
		"instance 2026-12-01 5",
	}, emailBudgetCounters(t, db))
}

// B6 guard: the existing Spend keeps its landed order — a zero daily limit
// refuses before the account windows are consulted.
func TestEmailBudget_SpendZeroLimitBeforeAccountCap(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()
	did := "did:plc:" + testkit.UniqueIDWithPrefix(t, "budgetzero")
	_, err := db.ExecContext(ctx, `
		INSERT INTO email_budget_account_windows (did, window_kind, window_start, sent)
		VALUES ($1, 'hour', '2026-12-01T10:00:00Z', 5), ($1, 'day', '2026-12-01T00:00:00Z', 5)`, did)
	require.NoError(t, err)

	got := NewEmailBudget(db, 0).Spend(ctx, did, mustParseInstant(t, "2026-12-01T10:30:00Z"))
	require.ErrorIs(t, got, emailbudget.ErrDailyBudgetExhausted)
}
