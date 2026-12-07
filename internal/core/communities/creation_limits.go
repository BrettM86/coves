package communities

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// CreationLimitCode names which community creation limit refused a create.
type CreationLimitCode string

const (
	// CreationLimitAccountWeekly is the per-account limit over a rolling 7 days.
	CreationLimitAccountWeekly CreationLimitCode = "account-weekly"
	// CreationLimitInstanceHourly is the instance-wide limit over a rolling hour.
	CreationLimitInstanceHourly CreationLimitCode = "instance-hourly"
)

// creationLimitWindow is the rolling window the per-account limit counts over.
// It must equal the interval in the postgres recentCommunityCreatesSQL.
const creationLimitWindow = 168 * time.Hour

// CreationLimitError is returned when a community create is refused by a
// creation limit.
type CreationLimitError struct {
	Code  CreationLimitCode
	Limit int
}

// Error describes the limit that was reached for the user. The per-account
// limit counts started creates, including pending and failed ones, so the
// message names creations rather than communities made.
func (e *CreationLimitError) Error() string {
	switch e.Code {
	case CreationLimitAccountWeekly:
		return fmt.Sprintf("this account has reached the limit of %d community creations per account in 7 days, which counts unfinished creates; "+
			"if an earlier create failed, retry it with the same name to finish it, or try again later", e.Limit)
	case CreationLimitInstanceHourly:
		return fmt.Sprintf("this instance allows %d new communities per hour; try again later", e.Limit)
	default:
		return fmt.Sprintf("a community creation limit of %d was reached; try again later", e.Limit)
	}
}

// CreationLimits caps how many communities may be created: per creating
// account over a rolling 7 days, and instance-wide over a rolling hour. A
// limit of zero or less is not enforced, so the zero value enforces none.
type CreationLimits struct {
	PerAccountPerWeek int
	InstancePerHour   int
}

// WithCreationLimits sets the community creation limits a new create is
// checked against.
func WithCreationLimits(limits CreationLimits) PDSClientOption {
	return func(c *pdsClientConfig) { c.creationLimits = limits }
}

// WithCreationLimitExemption sets the instance admins the creation limits do
// not apply to.
func WithCreationLimitExemption(admins InstanceAdminChecker) PDSClientOption {
	return func(c *pdsClientConfig) { c.creationLimitExemption = admins }
}

// CreationLimits returns the configured creation limits.
func (s *communityService) CreationLimits() CreationLimits { return s.creationLimits }

// CreationLimitExemption returns the instance-admin checker exempt from the
// creation limits.
func (s *communityService) CreationLimitExemption() InstanceAdminChecker {
	return s.creationLimitExemption
}

// saveNewProvisioningAccount saves the provisioning account of a new create,
// reserving it under the creation limits unless neither limit is enforced or
// the creator is an instance admin. A refusal is a *CreationLimitError.
func (s *communityService) saveNewProvisioningAccount(ctx context.Context, account *ProvisioningAccount) error {
	exempt := s.creationLimitExemption != nil && s.creationLimitExemption.IsInstanceAdmin(account.CreatedByDID)
	unlimited := s.creationLimits.PerAccountPerWeek <= 0 && s.creationLimits.InstancePerHour <= 0
	if exempt || unlimited {
		return s.repo.SaveProvisioningAccount(ctx, account)
	}
	err := s.repo.ReserveProvisioningAccount(ctx, account, s.creationLimits)
	var limitErr *CreationLimitError
	if errors.As(err, &limitErr) {
		level := slog.LevelInfo
		if limitErr.Code == CreationLimitInstanceHourly {
			level = slog.LevelWarn
		}
		slog.Log(ctx, level, "community creation refused by a creation limit",
			"limit_code", string(limitErr.Code), "limit", limitErr.Limit, "creator_did", account.CreatedByDID)
	}
	return err
}

// CreationAllowance is how many community creations an account has left under
// the per-account limit. When Limited is false the limit does not apply and the
// other fields are zero. NextAvailableAt is when one more create becomes
// available, and is nil when the account has no creates in the window.
type CreationAllowance struct {
	Limited         bool
	Limit           int
	Remaining       int
	NextAvailableAt *time.Time
}

// CreationAllowance reports the viewer's community creation allowance from the
// same creates the per-account limit counts. An instance admin, or any viewer
// on an instance with no per-account limit, gets a zero CreationAllowance
// (Limited false).
func (s *communityService) CreationAllowance(ctx context.Context, viewerDID string) (CreationAllowance, error) {
	limit := s.creationLimits.PerAccountPerWeek
	exempt := s.creationLimitExemption != nil && s.creationLimitExemption.IsInstanceAdmin(viewerDID)
	if exempt || limit <= 0 {
		return CreationAllowance{}, nil
	}

	createTimes, err := s.repo.ListRecentCommunityCreateTimes(ctx, viewerDID, s.instanceDID)
	if err != nil {
		return CreationAllowance{}, fmt.Errorf("failed to read recent community creates: %w", err)
	}

	count := len(createTimes)
	allowance := CreationAllowance{Limited: true, Limit: limit, Remaining: max(0, limit-count)}
	if count > 0 {
		// Under the limit, the next create frees up when the oldest leaves
		// the window. At or over it, when enough of the oldest have left to
		// bring the count one below the limit.
		next := createTimes[max(0, count-limit)].Add(creationLimitWindow)
		allowance.NextAvailableAt = &next
	}
	return allowance, nil
}
