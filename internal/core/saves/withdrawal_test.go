package saves

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// Expiry, an outage, refresh rejection or no grant at all pauses uncertain
// access, offers reconnect and backs off; none of them is a withdrawal. A
// healthy peer keeps sync running but authorizes only its own viewer. Only a
// confirmed revocation of all access disconnects here. The store owns the
// ordinary session deadline, independent of how long checks have failed.
func TestWithdrawalAssessmentSeparatesPauseFromDisconnect(t *testing.T) {
	now := time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		enrollment Enrollment
		want       Assessment
	}{
		{
			"expired grant pauses",
			Enrollment{Grants: []Grant{{"web", GrantExpired}}, FailedChecks: 1},
			Assessment{Outcome: OutcomePaused, ReconnectSessions: []string{"web"}, NoUsableGrantSince: now, RetryAfter: time.Minute},
		},
		{
			"provider outage pauses",
			Enrollment{Grants: []Grant{{"web", GrantProviderUnavailable}}, FailedChecks: 2},
			Assessment{Outcome: OutcomePaused, ReconnectSessions: []string{"web"}, NoUsableGrantSince: now, RetryAfter: 2 * time.Minute},
		},
		{
			"refresh rejection pauses",
			Enrollment{Grants: []Grant{{"web", GrantRefreshRejected}}, FailedChecks: 3},
			Assessment{Outcome: OutcomePaused, ReconnectSessions: []string{"web"}, NoUsableGrantSince: now, RetryAfter: 4 * time.Minute},
		},
		{
			"no grants keeps the interval and caps backoff",
			Enrollment{NoUsableGrantSince: now.Add(-29 * 24 * time.Hour), FailedChecks: 7},
			Assessment{Outcome: OutcomePaused, NoUsableGrantSince: now.Add(-29 * 24 * time.Hour), RetryAfter: time.Hour},
		},
		{
			"a prolonged outage is not evidence of session expiry",
			Enrollment{Grants: []Grant{{"web", GrantProviderUnavailable}}, NoUsableGrantSince: now.Add(-30 * 24 * time.Hour), FailedChecks: 20},
			Assessment{Outcome: OutcomePaused, ReconnectSessions: []string{"web"}, NoUsableGrantSince: now.Add(-30 * 24 * time.Hour), RetryAfter: time.Hour},
		},
		{
			"healthy peer syncs but authorizes only its own viewer",
			Enrollment{Grants: []Grant{{"web", GrantExpired}, {"phone", GrantUsable}}, FailedChecks: 1},
			Assessment{Outcome: OutcomeActive, SyncSession: "phone", ViewerSessions: []string{"phone"}, ReconnectSessions: []string{"web"}, RetryAfter: time.Minute},
		},
		{
			"confirmed revocation of all access disconnects despite a usable grant",
			Enrollment{Grants: []Grant{{"phone", GrantUsable}}, AllAccessRevoked: true},
			Assessment{Outcome: OutcomeDisconnect},
		},
		{
			"recovery ends the interval",
			Enrollment{Grants: []Grant{{"web", GrantUsable}}, NoUsableGrantSince: now.Add(-29 * 24 * time.Hour)},
			Assessment{Outcome: OutcomeActive, SyncSession: "web", ViewerSessions: []string{"web"}},
		},
		{
			"the next loss starts a fresh interval",
			Enrollment{Grants: []Grant{{"web", GrantExpired}}, FailedChecks: 1},
			Assessment{Outcome: OutcomePaused, ReconnectSessions: []string{"web"}, NoUsableGrantSince: now, RetryAfter: time.Minute},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Assess(tc.enrollment, now))
		})
	}
}

// Retries double from one minute and never wait more than an hour.
func TestWithdrawalBackoffDoublesToAnHour(t *testing.T) {
	for attempt, want := range map[int]time.Duration{
		1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 6: 32 * time.Minute, 7: time.Hour, 40: time.Hour,
	} {
		assert.Equal(t, want, Backoff(attempt), "attempt %d", attempt)
	}
}
