//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/emailbudget"
	"Coves/tests/testkit"
)

// budgetSpend is one Spend in a scenario: the account (a label mapped to a
// unique DID), the instant, and the error Spend must return (nil = allowed).
type budgetSpend struct {
	account string
	at      string
	want    error
}

// spendsAt repeats one account's spend at each instant, each expected to
// return want.
func spendsAt(account string, want error, instants ...string) []budgetSpend {
	out := make([]budgetSpend, 0, len(instants))
	for _, at := range instants {
		out = append(out, budgetSpend{account: account, at: at, want: want})
	}
	return out
}

func mustParseInstant(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("bad scenario instant %q: %v", s, err)
	}
	return at
}

// TestEmailBudget_Spend runs each scenario against its own fresh database, so
// the instance-wide daily total one scenario spends never reaches another.
func TestEmailBudget_Spend(t *testing.T) {
	t.Parallel()

	scenarios := []struct {
		name       string
		dailyLimit int
		spends     []budgetSpend
	}{
		{
			name:       "total cap holds for the rest of the UTC day and resets at the next",
			dailyLimit: 2,
			spends: []budgetSpend{
				{account: "a", at: "2026-11-14T10:00:00Z"},
				{account: "b", at: "2026-11-14T10:00:00Z"},
				{account: "c", at: "2026-11-14T10:00:00Z", want: emailbudget.ErrDailyBudgetExhausted},
				{account: "d", at: "2026-11-14T23:59:00Z", want: emailbudget.ErrDailyBudgetExhausted},
				{account: "e", at: "2026-11-15T00:00:00Z"},
			},
		},
		{
			name:       "an offset instant counts toward the UTC day it falls in",
			dailyLimit: 1,
			spends: []budgetSpend{
				{account: "a", at: "2026-11-15T00:01:00Z"},
				{account: "b", at: "2026-11-14T16:02:00-08:00", want: emailbudget.ErrDailyBudgetExhausted},
			},
		},
		{
			name:       "a zero daily limit refuses the first spend",
			dailyLimit: 0,
			spends: []budgetSpend{
				{account: "a", at: "2026-11-14T10:00:00Z", want: emailbudget.ErrDailyBudgetExhausted},
			},
		},
		{
			name:       "per-account hourly cap is the UTC clock hour",
			dailyLimit: 100,
			spends: concatSpends(
				spendsAt("a", nil,
					"2026-11-14T10:00:00Z", "2026-11-14T10:10:00Z", "2026-11-14T10:20:00Z",
					"2026-11-14T10:30:00Z", "2026-11-14T10:50:00Z"),
				[]budgetSpend{
					{account: "a", at: "2026-11-14T10:59:00Z", want: emailbudget.ErrAccountLimitReached},
					{account: "b", at: "2026-11-14T10:59:00Z"},
					{account: "a", at: "2026-11-14T11:00:00Z"},
				},
			),
		},
		{
			name:       "per-account daily cap is the UTC calendar day",
			dailyLimit: 100,
			spends: concatSpends(
				spendsAt("c", nil,
					"2026-11-14T01:00:00Z", "2026-11-14T01:10:00Z", "2026-11-14T01:20:00Z",
					"2026-11-14T01:30:00Z", "2026-11-14T01:40:00Z"),
				spendsAt("c", nil,
					"2026-11-14T02:00:00Z", "2026-11-14T02:10:00Z", "2026-11-14T02:20:00Z",
					"2026-11-14T02:30:00Z", "2026-11-14T02:40:00Z"),
				spendsAt("c", nil,
					"2026-11-14T03:00:00Z", "2026-11-14T03:10:00Z", "2026-11-14T03:20:00Z",
					"2026-11-14T03:30:00Z", "2026-11-14T03:40:00Z"),
				[]budgetSpend{
					{account: "c", at: "2026-11-14T04:00:00Z", want: emailbudget.ErrAccountLimitReached},
					{account: "c", at: "2026-11-15T00:00:00Z"},
				},
			),
		},
		{
			name:       "a refused spend consumes nothing from the daily total",
			dailyLimit: 6,
			spends: concatSpends(
				spendsAt("d", nil,
					"2026-11-14T10:00:00Z", "2026-11-14T10:01:00Z", "2026-11-14T10:02:00Z",
					"2026-11-14T10:03:00Z", "2026-11-14T10:04:00Z"),
				[]budgetSpend{
					{account: "d", at: "2026-11-14T10:05:00Z", want: emailbudget.ErrAccountLimitReached},
					{account: "e", at: "2026-11-14T10:06:00Z"},
					{account: "f", at: "2026-11-14T10:07:00Z", want: emailbudget.ErrDailyBudgetExhausted},
				},
			),
		},
	}

	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			budget := NewEmailBudget(testkit.DB(t), scenario.dailyLimit)
			ctx := context.Background()

			dids := map[string]string{}
			for i, spend := range scenario.spends {
				did, ok := dids[spend.account]
				if !ok {
					did = "did:plc:" + testkit.UniqueIDWithPrefix(t, "budget"+spend.account)
					dids[spend.account] = did
				}
				got := budget.Spend(ctx, did, mustParseInstant(t, spend.at))
				if !errors.Is(got, spend.want) {
					t.Fatalf("spend %d (account %s at %s): got %v, want %s",
						i+1, spend.account, spend.at, got, describeWant(spend.want))
				}
			}
		})
	}
}

func concatSpends(groups ...[]budgetSpend) []budgetSpend {
	var out []budgetSpend
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

func describeWant(want error) string {
	if want == nil {
		return "nil (allowed)"
	}
	return fmt.Sprintf("%v", want)
}

// concurrentSpendPool is the connection pool size the concurrency test gives
// its database, so every goroutine can hold its own transaction at once.
const concurrentSpendPool = 20

// TestEmailBudget_ConcurrentSpend releases 20 spends at once against a fresh
// database and checks that exactly the capped number succeed. Not parallel:
// it opens a 20-connection pool, well past the per-test connection budget.
func TestEmailBudget_ConcurrentSpend(t *testing.T) {
	const spenders = 20

	scenarios := []struct {
		name        string
		dailyLimit  int
		oneAccount  bool
		at          string
		wantAllowed int
		wantRefused int
		refusal     error
	}{
		{
			name:        "instance daily total admits exactly its limit across distinct accounts",
			dailyLimit:  5,
			at:          "2026-11-14T10:00:00Z",
			wantAllowed: 5,
			wantRefused: 15,
			refusal:     emailbudget.ErrDailyBudgetExhausted,
		},
		{
			name:        "per-account hourly cap admits exactly five spends for one account",
			dailyLimit:  100,
			oneAccount:  true,
			at:          "2026-11-14T10:00:00Z",
			wantAllowed: 5,
			wantRefused: 15,
			refusal:     emailbudget.ErrAccountLimitReached,
		},
	}

	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			db := testkit.DB(t)
			db.SetMaxOpenConns(concurrentSpendPool)
			db.SetMaxIdleConns(concurrentSpendPool)
			t.Logf("max open connections: %d", db.Stats().MaxOpenConnections)

			budget := NewEmailBudget(db, scenario.dailyLimit)
			ctx := context.Background()
			at := mustParseInstant(t, scenario.at)

			sharedDID := "did:plc:" + testkit.UniqueIDWithPrefix(t, "budgetcc")
			dids := make([]string, spenders)
			for i := range dids {
				if scenario.oneAccount {
					dids[i] = sharedDID
				} else {
					dids[i] = "did:plc:" + testkit.UniqueIDWithPrefix(t, "budgetcc")
				}
			}

			start := make(chan struct{})
			var ready, done sync.WaitGroup
			results := make([]error, spenders)
			for i := 0; i < spenders; i++ {
				ready.Add(1)
				done.Add(1)
				go func(i int) {
					defer done.Done()
					ready.Done()
					<-start
					results[i] = budget.Spend(ctx, dids[i], at)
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
				case errors.Is(err, scenario.refusal):
					refused++
				default:
					t.Errorf("spend %d: got %v, want nil or %v", i+1, err, scenario.refusal)
				}
			}
			if allowed != scenario.wantAllowed || refused != scenario.wantRefused {
				t.Fatalf("got %d allowed and %d refused, want %d allowed and %d refused",
					allowed, refused, scenario.wantAllowed, scenario.wantRefused)
			}
			t.Logf("open connections after the burst: %d", db.Stats().OpenConnections)

			afterDID := sharedDID
			if !scenario.oneAccount {
				afterDID = "did:plc:" + testkit.UniqueIDWithPrefix(t, "budgetcc")
			}
			if err := budget.Spend(ctx, afterDID, at); !errors.Is(err, scenario.refusal) {
				t.Fatalf("spend after the burst: got %v, want %v", err, scenario.refusal)
			}
		})
	}
}
