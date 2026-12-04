//go:build e2e

package e2e

import (
	"context"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestE2E_CheckHandleAvailability is the acceptance contract for
// social.coves.actor.checkHandleAvailability: an account that exists only on
// this instance's PDS, and never signed in to Coves, is reported taken, and a
// handle nobody holds is reported available.
func TestE2E_CheckHandleAvailability(t *testing.T) {
	appView := testkit.NewAppView(t, testkit.WithAppViewClientIP(testkit.SyntheticClientIP("check-handle-availability")))
	pds := testkit.NewPDS(t)

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	taken := testkit.UniqueID(t) + ".coves.social"
	pds.CreateAccount(t, testkit.WithHandle(taken))

	var takenAnswer map[string]any
	require.NoError(t, appView.Query(ctx, "social.coves.actor.checkHandleAvailability",
		url.Values{"handle": {taken}}, &takenAnswer), "checkHandleAvailability for %s", taken)
	assert.Equal(t, false, takenAnswer["available"], "a PDS-only account's handle must be unavailable: %v", takenAnswer)
	assert.Equal(t, "taken", takenAnswer["reason"], "a PDS-only account's handle must be reported taken: %v", takenAnswer)

	fresh := testkit.UniqueID(t) + ".coves.social"
	var freshAnswer map[string]any
	require.NoError(t, appView.Query(ctx, "social.coves.actor.checkHandleAvailability",
		url.Values{"handle": {fresh}}, &freshAnswer), "checkHandleAvailability for %s", fresh)
	assert.Equal(t, map[string]any{"available": true}, freshAnswer, "a handle nobody holds must be available")
}
