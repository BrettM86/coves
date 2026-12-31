// Package saves holds the private saves lifecycle decisions.
package saves

import "time"

// GrantStatus is the latest check outcome of one saves grant.
type GrantStatus string

const (
	GrantUsable              GrantStatus = "usable"
	GrantExpired             GrantStatus = "expired"
	GrantProviderUnavailable GrantStatus = "provider_unavailable"
	GrantRefreshRejected     GrantStatus = "refresh_rejected"
)

// Grant is one ordinary session's saves grant and its latest status.
type Grant struct {
	SessionID string
	Status    GrantStatus
}

// Enrollment is what is known about one owner's enrollment on one origin.
type Enrollment struct {
	Grants []Grant
	// AllAccessRevoked is a provider-confirmed revocation of all saves
	// access or deletion of the Space.
	AllAccessRevoked bool
	// NoUsableGrantSince starts the current interval without a usable grant;
	// zero when a grant was usable.
	NoUsableGrantSince time.Time
	// FailedChecks counts consecutive checks that found a grant unusable.
	FailedChecks int
}

// Outcome is what to do with an enrollment.
type Outcome string

const (
	OutcomeActive     Outcome = "active"
	OutcomePaused     Outcome = "paused"
	OutcomeDisconnect Outcome = "disconnect"
)

// Assessment is the decision for one enrollment at one time.
type Assessment struct {
	Outcome            Outcome
	SyncSession        string
	ViewerSessions     []string
	ReconnectSessions  []string
	NoUsableGrantSince time.Time
	RetryAfter         time.Duration
}

// Assess classifies an enrollment at now.
func Assess(e Enrollment, now time.Time) Assessment {
	if e.AllAccessRevoked {
		return Assessment{Outcome: OutcomeDisconnect}
	}
	a := Assessment{Outcome: OutcomeActive}
	for _, grant := range e.Grants {
		if grant.Status != GrantUsable || grant.SessionID == "" {
			a.ReconnectSessions = append(a.ReconnectSessions, grant.SessionID)
			continue
		}
		a.ViewerSessions = append(a.ViewerSessions, grant.SessionID)
		if a.SyncSession == "" {
			a.SyncSession = grant.SessionID
		}
	}
	if a.SyncSession == "" {
		a.Outcome = OutcomePaused
		a.NoUsableGrantSince = e.NoUsableGrantSince
		if a.NoUsableGrantSince.IsZero() {
			a.NoUsableGrantSince = now
		}
	}
	if a.Outcome == OutcomePaused || len(a.ReconnectSessions) > 0 {
		a.RetryAfter = Backoff(e.FailedChecks)
	}
	return a
}

// Backoff is the delay before retry number attempt.
func Backoff(attempt int) time.Duration {
	if attempt >= 7 {
		return time.Hour
	}
	return time.Minute << (max(1, attempt) - 1)
}

// Erasure is one queued local erasure of a retired enrollment generation.
type Erasure struct {
	ID          string
	OwnerDID    string
	Origin      string
	Generation  int64
	RequestedAt time.Time
	Attempts    int
	RetryAt     time.Time
}
