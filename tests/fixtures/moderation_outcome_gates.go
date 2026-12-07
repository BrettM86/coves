//go:build integration

package fixtures

import (
	"testing"

	"Coves/internal/core/notifications"
)

// ModerationOutcomeGates are the moderation outcome notification gates of the
// instance the tests run as (InstanceDID), trusting no bridge host.
func ModerationOutcomeGates(t testing.TB) notifications.ModerationOutcomeGates {
	t.Helper()
	gates, err := notifications.NewModerationOutcomeGates(InstanceDID(), notifications.TrustNoBridgeHosts{})
	if err != nil {
		t.Fatalf("building moderation outcome gates: %v", err)
	}
	return gates
}
