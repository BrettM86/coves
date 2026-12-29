//go:build integration

package jetstream

import (
	"testing"

	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

func TestServerBanBridgeConfiguration(t *testing.T) {
	t.Parallel()
	db, ctx := testkit.DB(t), t.Context()
	local, other := fixtures.InstanceDID(), "did:web:other.test"
	const endpoint = "https://pds.bridge.co.uk:443/"
	bridges := NewBridgeTrust([]string{endpoint}).ServerBanDomains()
	for _, authority := range []string{local, other} {
		require.NoError(t, postgres.ConfigureServerBanBridges(ctx, db, authority, bridges))
		fixtures.ServerBan(t, db, authority, "activitypub", "lemmy.ml")
	}
	check := func(authority string, want bool) {
		t.Helper()
		banned, err := postgres.ServerBan(ctx, db, authority, "did:plc:alice")
		require.NoError(t, err)
		require.Equal(t, want, banned)
	}
	seedVerifiedActor(t, db, "did:plc:alice", "alice.example.org", "https://native.example")
	check(local, false)
	_, err := db.ExecContext(ctx, "UPDATE users SET origin='lemmy.ml', origin_username='alice' WHERE did='did:plc:alice'")
	require.NoError(t, err)
	check(local, false)
	seedVerifiedActor(t, db, "did:plc:alice", "alice.other.co.uk", endpoint)
	check(local, false)
	seedVerifiedActor(t, db, "did:plc:alice", "alice.bridge.co.uk", "https://sub.pds.bridge.co.uk")
	check(local, false)
	seedVerifiedActor(t, db, "did:plc:alice", "alice.bridge.co.uk", "https://pds.bridge.co.uk")
	check(local, true)
	require.NoError(t, postgres.ConfigureServerBanBridges(ctx, db, local, nil))
	check(local, false)
	check(other, true)
}
