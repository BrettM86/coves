//go:build integration

package jetstream

import (
	"errors"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/moderation"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerBanPreviewMembership(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := t.Context()
	const (
		community = "did:plc:community"
		custom    = "did:plc:custom"
		alice     = "did:plc:alice"
		bridge    = "https://tdpl.io"
	)
	trust := NewBridgeTrust([]string{bridge})
	seedVerifiedActor(t, db, custom, "writer.example.org", "https://PeopleAndPlanet.ID.:8443")
	seedVerifiedActor(t, db, "did:plc:second", "second.example.org", "https://peopleandplanet.id")
	seedVerifiedActor(t, db, "did:plc:misleading", "also.peopleandplanet.id", "https://elsewhere.test")
	seedVerifiedActor(t, db, "did:plc:subdomain", "user.example.org", "https://sub.peopleandplanet.id")
	seedVerifiedActor(t, db, alice, "alice.tdpl.io", bridge)
	seedVerifiedActor(t, db, "did:plc:bob", "bob.tdpl.io", bridge)
	seedVerifiedActor(t, db, "did:plc:carol", "carol.tdpl.io", bridge)
	insertBridgedCommunityOnPDS(t, db, community, "group.tdpl.io", alice, bridge)
	seedVerifiedActor(t, db, community, "group.tdpl.io", bridge)
	_, err := db.ExecContext(ctx, `UPDATE users SET index_source='author_hydration' WHERE did=$1`, community)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE users SET display_name='lemmy.ml',
		description='https://peopleandplanet.id/me' WHERE did='did:plc:misleading'`)
	require.NoError(t, err)
	setOrigin := func(did, host string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `UPDATE users SET origin=$2, origin_username=handle WHERE did=$1`, did, host)
		require.NoError(t, err)
	}
	setOrigin(alice, "lemmy.ml")
	setOrigin("did:plc:bob", "lemmy.world")
	setOrigin("did:plc:carol", "sub.lemmy.ml")

	check := func(current *BridgeTrust, host, actor, wantHost string, pdsCount, activityPubCount int, warning bool) {
		t.Helper()
		got, err := postgres.PreviewServerBan(ctx, db, current, host, actor)
		require.NoError(t, err)
		assert.Equal(t, wantHost, got.Hostname)
		assert.Equal(t, moderation.ScopeInstance, got.Scope)
		assert.Equal(t, pdsCount+activityPubCount, got.KnownAccountCount)
		assert.Equal(t, pdsCount, got.PDSAccountCount)
		assert.Equal(t, activityPubCount, got.ActivityPubAccountCount)
		assert.Equal(t, warning, got.SharedBridge)
	}
	check(trust, "", custom, "peopleandplanet.id", 2, 0, false)
	check(trust, "peopleandplanet.id", "", "peopleandplanet.id", 2, 0, false)
	check(trust, "tdpl.io", "", "tdpl.io", 3, 0, true)
	check(trust, "", alice, "lemmy.ml", 0, 1, false)
	check(trust, "lemmy.world", "", "lemmy.world", 0, 1, false)

	noTrust := NewBridgeTrust(nil)
	check(noTrust, "lemmy.ml", "", "lemmy.ml", 0, 0, false)
	check(noTrust, "", alice, "tdpl.io", 3, 0, false)
	_, err = postgres.PreviewServerBan(ctx, db, trust, "", "did:plc:unknown")
	assert.Error(t, err, "an unknown actor has no verified PDS")

	_, err = postgres.PreviewServerBan(ctx, db, trust, "", community)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject, "a hydrated community is not an account")

	// A handle-only change leaves the stored origin and trusted PDS in place.
	seedVerifiedActor(t, db, alice, "alice.example.org", bridge)
	_, err = postgres.PreviewServerBan(ctx, db, trust, "", alice)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject)
	check(trust, "lemmy.ml", "", "lemmy.ml", 0, 0, false)
	check(trust, "tdpl.io", "", "tdpl.io", 3, 0, true)

	seedVerifiedActor(t, db, alice, "alice.tdpl.io", bridge)
	setOrigin(alice, "")
	_, err = postgres.PreviewServerBan(ctx, db, trust, "", alice)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject, "a bridge account without an origin must not select the shared PDS")
	setOrigin(alice, "lemmy.world")
	check(trust, "lemmy.ml", "", "lemmy.ml", 0, 0, false)
	check(trust, "", alice, "lemmy.world", 0, 2, false)

	// Account activity makes a community DID eligible unless the community
	// itself is trusted. Use a distinct users handle to distinguish the checks.
	seedVerifiedActor(t, db, community, "writer.example.net", bridge)
	_, err = db.ExecContext(ctx, `UPDATE users SET index_source='account' WHERE did=$1`, community)
	require.NoError(t, err)
	setOrigin(community, "lemmy.world")
	check(trust, "tdpl.io", "", "tdpl.io", 3, 0, true)
	check(trust, "lemmy.world", "", "lemmy.world", 0, 2, false)
	_, err = postgres.PreviewServerBan(ctx, db, trust, "", community)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject)
	check(noTrust, "tdpl.io", "", "tdpl.io", 4, 0, false)
	_, err = postgres.PreviewServerBan(ctx, db, noTrust, "", community)
	assert.NoError(t, err)

	// A hydration row can outlive the community and its authored content.
	_, err = db.ExecContext(ctx, `DELETE FROM communities WHERE did=$1`, community)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE users SET index_source='author_hydration' WHERE did=$1`, community)
	require.NoError(t, err)
	check(trust, "tdpl.io", "", "tdpl.io", 3, 0, true)
	_, err = postgres.PreviewServerBan(ctx, db, trust, "", community)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject)

	_, err = db.ExecContext(ctx, `INSERT INTO deleted_accounts (did) VALUES ($1)`, alice)
	require.NoError(t, err)
	check(trust, "lemmy.world", "", "lemmy.world", 0, 1, false)
	_, err = postgres.PreviewServerBan(ctx, db, trust, "", alice)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject)
}

func TestServerBanPreviewIdentityRefresh(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := t.Context()
	const did = "did:plc:previewmove"
	const bridge = "https://tdpl.io"
	seedVerifiedActor(t, db, did, "alice.tdpl.io", bridge)
	_, err := db.ExecContext(ctx, `UPDATE users SET origin='lemmy.ml', origin_username='alice' WHERE did=$1`, did)
	require.NoError(t, err)
	trust := NewBridgeTrust([]string{bridge})
	cached := &mockIdentityResolverForUser{}
	fresh := &scriptedRefreshResolver{}
	service := users.NewUserService(postgres.NewUserRepository(db), cached, untrustedPDS, nil, "")
	consumer := NewUserEventConsumer(service, cached, WithUserBridgeTrust(trust),
		WithUserUncachedIdentityResolver(fresh),
		WithUserIdentityRefreshLock(NewPostgresIdentityRefreshLock(db, 5*time.Second)))

	check := func(host string, pdsCount, activityPubCount int) {
		t.Helper()
		got, err := postgres.PreviewServerBan(ctx, db, trust, host, "")
		require.NoError(t, err)
		assert.Equal(t, pdsCount+activityPubCount, got.KnownAccountCount, host)
		assert.Equal(t, pdsCount, got.PDSAccountCount, host)
		assert.Equal(t, activityPubCount, got.ActivityPubAccountCount, host)
	}
	fresh.set(false, errors.New("temporary resolution failure"), nil)
	_, err = consumer.RefreshUserHandle(ctx, did)
	require.ErrorIs(t, err, ErrIdentityResolveFailed)
	check("tdpl.io", 1, 0)
	check("lemmy.ml", 0, 1)

	fresh.set(false, nil, &identity.Identity{DID: did, Handle: "alice.example.org", PDSURL: "https://new.test"})
	_, err = consumer.RefreshUserHandle(ctx, did)
	require.NoError(t, err)
	check("tdpl.io", 0, 0)
	check("lemmy.ml", 0, 0)
	check("new.test", 1, 0)
}

func TestServerBanPreviewUnpairedBridge(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), testkit.DB(t)
	const did = "did:plc:legacybridge"
	seedVerifiedActor(t, db, did, "legacy.bridge.test", bridgedTestPDS)
	_, err := db.ExecContext(ctx, "UPDATE users SET origin='lemmy.ml',origin_username='legacy' WHERE did=$1", did)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE account_identities SET paired=false,version=DEFAULT WHERE did=$1", did)
	require.NoError(t, err)
	trust := NewBridgeTrust([]string{bridgedTestPDS})
	_, err = postgres.PreviewServerBan(ctx, db, trust, "", did)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject)
	origin, err := postgres.PreviewServerBan(ctx, db, trust, "lemmy.ml", "")
	require.NoError(t, err)
	assert.Zero(t, origin.KnownAccountCount)
	assert.Zero(t, origin.PDSAccountCount)
	assert.Zero(t, origin.ActivityPubAccountCount)
	host, err := postgres.PreviewServerBan(ctx, db, trust, "bridge.test", "")
	require.NoError(t, err)
	assert.Equal(t, "bridge.test", host.Hostname)
	assert.Equal(t, 1, host.KnownAccountCount)
	assert.Equal(t, 1, host.PDSAccountCount)
	assert.Zero(t, host.ActivityPubAccountCount)
	assert.True(t, host.SharedBridge)
}

func TestServerBanPreviewHostnameCountsDistinctAccounts(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), testkit.DB(t)
	const (
		bridge     = "https://tdpl.io"
		overlap    = "did:plc:overlap"
		pdsOnly    = "did:plc:pdsonly"
		originOnly = "did:plc:originonly"
		community  = "did:plc:previewcommunity"
	)
	trust := NewBridgeTrust([]string{bridge, bridgedTestPDS, "https://unused.bridge.test"})
	seedVerifiedActor(t, db, overlap, "overlap.tdpl.io", bridge)
	seedVerifiedActor(t, db, pdsOnly, "pdsonly.tdpl.io", bridge)
	seedVerifiedActor(t, db, originOnly, "originonly.bridge.test", bridgedTestPDS)
	seedVerifiedActor(t, db, "did:plc:subdomaincontrol", "subdomain.example.org", "https://sub.tdpl.io")
	seedVerifiedActor(t, db, "did:plc:untrustedclaim", "untrusted.example.org", "https://native.example.org")
	insertBridgedCommunityOnPDS(t, db, community, "group.tdpl.io", overlap, bridge)
	seedVerifiedActor(t, db, community, "group.tdpl.io", bridge)
	_, err := db.ExecContext(ctx, `UPDATE users SET origin='tdpl.io', origin_username=handle
		WHERE did IN ($1, $2, $3, $4)`, overlap, originOnly, community, "did:plc:untrustedclaim")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE users SET origin='other.example.org', origin_username=handle WHERE did=$1`, pdsOnly)
	require.NoError(t, err)

	got, err := postgres.PreviewServerBan(ctx, db, trust, "tdpl.io", "")
	require.NoError(t, err)
	assert.Equal(t, "tdpl.io", got.Hostname)
	assert.Equal(t, moderation.ScopeInstance, got.Scope)
	assert.Equal(t, 3, got.KnownAccountCount, "the account matching both routes is counted only once")
	assert.Equal(t, 2, got.PDSAccountCount, "exact PDS hostname, excluding the trusted community")
	assert.Equal(t, 2, got.ActivityPubAccountCount, "only verified trusted origins, excluding the community")
	assert.True(t, got.SharedBridge)

	// Warnings describe configured infrastructure, even without indexed accounts.
	empty, err := postgres.PreviewServerBan(ctx, db, trust, "unused.bridge.test", "")
	require.NoError(t, err)
	assert.Zero(t, empty.KnownAccountCount)
	assert.Zero(t, empty.PDSAccountCount)
	assert.Zero(t, empty.ActivityPubAccountCount)
	assert.True(t, empty.SharedBridge)
}
