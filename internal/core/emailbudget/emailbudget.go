// Package emailbudget limits how many emails the AppView asks the PDS to send.
package emailbudget

import (
	"context"
	"errors"
	"time"
)

// Per-account caps on AppView-triggered emails.
const (
	PerAccountHourlyLimit = 5
	PerAccountDailyLimit  = 15
)

var (
	// ErrDailyBudgetExhausted means the instance-wide daily email budget is spent.
	ErrDailyBudgetExhausted = errors.New("daily email budget exhausted")

	// ErrAccountLimitReached means this account has reached its email cap.
	ErrAccountLimitReached = errors.New("account email limit reached")
)

// Budget records one AppView-triggered email for a DID, or refuses it.
type Budget interface {
	Spend(ctx context.Context, did string, now time.Time) error
}

// SignupBudget reserves and releases sign-up verification emails keyed by a
// caller-supplied key (a keyed hash of the address, never the address).
// ReserveSignup checks the per-key caps first (ErrAccountLimitReached), then
// the instance daily budget (ErrDailyBudgetExhausted); a refusal records
// nothing. ReleaseSignup gives back exactly what one ReserveSignup at the same
// now took.
type SignupBudget interface {
	ReserveSignup(ctx context.Context, emailKey string, now time.Time) error
	ReleaseSignup(ctx context.Context, emailKey string, now time.Time) error
}
