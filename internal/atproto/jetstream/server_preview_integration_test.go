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

	check := func(current *BridgeTrust, kind, host, actor, wantHost string, count int, warning bool) {
		t.Helper()
		got, err := postgres.PreviewServerBan(ctx, db, current, kind, host, actor)
		require.NoError(t, err)
		assert.Equal(t, wantHost, got.Hostname)
		assert.Equal(t, count, got.KnownAccountCount)
		assert.Equal(t, warning, got.SharedBridge)
	}
	check(trust, "pds", "", custom, "peopleandplanet.id", 2, false)
	check(trust, "pds", "peopleandplanet.id", "", "peopleandplanet.id", 2, false)
	check(trust, "pds", "tdpl.io", "", "tdpl.io", 3, true)
	check(trust, "activitypub", "", alice, "lemmy.ml", 1, false)
	check(trust, "activitypub", "lemmy.world", "", "lemmy.world", 1, false)

	noTrust := NewBridgeTrust(nil)
	check(noTrust, "activitypub", "lemmy.ml", "", "lemmy.ml", 0, false)
	check(noTrust, "pds", "", alice, "tdpl.io", 3, false)
	_, err = postgres.PreviewServerBan(ctx, db, noTrust, "activitypub", "", alice)
	assert.Error(t, err, "a stale origin cannot supply a target after bridge trust is withdrawn")
	_, err = postgres.PreviewServerBan(ctx, db, trust, "activitypub", "", custom)
	assert.Error(t, err, "a native account has no ActivityPub target")
	_, err = postgres.PreviewServerBan(ctx, db, trust, "pds", "", "did:plc:unknown")
	assert.Error(t, err, "an unknown actor has no verified PDS")

	_, err = postgres.PreviewServerBan(ctx, db, trust, "pds", "", community)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject, "a hydrated community is not an account")

	// A handle-only change leaves the stored origin and trusted PDS in place.
	seedVerifiedActor(t, db, alice, "alice.example.org", bridge)
	_, err = postgres.PreviewServerBan(ctx, db, trust, "activitypub", "", alice)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject)
	check(trust, "activitypub", "lemmy.ml", "", "lemmy.ml", 0, false)
	check(trust, "pds", "", alice, "tdpl.io", 3, true)

	seedVerifiedActor(t, db, alice, "alice.tdpl.io", bridge)
	setOrigin(alice, "lemmy.world")
	check(trust, "activitypub", "lemmy.ml", "", "lemmy.ml", 0, false)
	check(trust, "activitypub", "", alice, "lemmy.world", 2, false)

	// Account activity makes a community DID eligible unless the community
	// itself is trusted. Use a distinct users handle to distinguish the checks.
	seedVerifiedActor(t, db, community, "writer.example.net", bridge)
	_, err = db.ExecContext(ctx, `UPDATE users SET index_source='account' WHERE did=$1`, community)
	require.NoError(t, err)
	check(trust, "pds", "tdpl.io", "", "tdpl.io", 3, true)
	_, err = postgres.PreviewServerBan(ctx, db, trust, "pds", "", community)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject)
	check(noTrust, "pds", "tdpl.io", "", "tdpl.io", 4, false)
	_, err = postgres.PreviewServerBan(ctx, db, noTrust, "pds", "", community)
	assert.NoError(t, err)

	// A hydration row can outlive the community and its authored content.
	_, err = db.ExecContext(ctx, `DELETE FROM communities WHERE did=$1`, community)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE users SET index_source='author_hydration' WHERE did=$1`, community)
	require.NoError(t, err)
	check(trust, "pds", "tdpl.io", "", "tdpl.io", 3, true)
	_, err = postgres.PreviewServerBan(ctx, db, trust, "pds", "", community)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject)

	_, err = db.ExecContext(ctx, `INSERT INTO deleted_accounts (did) VALUES ($1)`, alice)
	require.NoError(t, err)
	check(trust, "activitypub", "lemmy.world", "", "lemmy.world", 1, false)
	_, err = postgres.PreviewServerBan(ctx, db, trust, "activitypub", "", alice)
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

	check := func(kind, host string, count int) {
		t.Helper()
		got, err := postgres.PreviewServerBan(ctx, db, trust, kind, host, "")
		require.NoError(t, err)
		assert.Equal(t, count, got.KnownAccountCount, host)
	}
	fresh.set(false, errors.New("temporary resolution failure"), nil)
	_, err = consumer.RefreshUserHandle(ctx, did)
	require.ErrorIs(t, err, ErrIdentityResolveFailed)
	check("pds", "tdpl.io", 1)
	check("activitypub", "lemmy.ml", 1)

	fresh.set(false, nil, &identity.Identity{DID: did, Handle: "alice.example.org", PDSURL: "https://new.test"})
	_, err = consumer.RefreshUserHandle(ctx, did)
	require.NoError(t, err)
	check("pds", "tdpl.io", 0)
	check("activitypub", "lemmy.ml", 0)
	check("pds", "new.test", 1)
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
	_, err = postgres.PreviewServerBan(ctx, db, trust, "activitypub", "", did)
	assert.ErrorIs(t, err, moderation.ErrInvalidSubject)
	origin, err := postgres.PreviewServerBan(ctx, db, trust, "activitypub", "lemmy.ml", "")
	require.NoError(t, err)
	assert.Zero(t, origin.KnownAccountCount)
	host, err := postgres.PreviewServerBan(ctx, db, trust, "pds", "", did)
	require.NoError(t, err)
	assert.Equal(t, "bridge.test", host.Hostname)
	assert.Equal(t, 1, host.KnownAccountCount)
}
