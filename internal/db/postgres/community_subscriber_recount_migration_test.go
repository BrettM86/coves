//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/communities"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMigration045RecountsAndMaintainsCommunitySubscribers verifies both the
// one-time repair and the ongoing relationship-backed database invariant.
func TestMigration045RecountsAndMaintainsCommunitySubscribers(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")
	require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "124 (users search indexes) must be rolled back first")

	require.EqualValues(t, 123, testkit.MigrateDownOne(t, db, 123), "123 (comments search_vector index) must be rolled back first")
	require.EqualValues(t, 122, testkit.MigrateDownOne(t, db, 122), "122 (comments search_vector) must be rolled back first")
	require.EqualValues(t, 121, testkit.MigrateDownOne(t, db, 121), "121 (communities unhosted_at) must be rolled back first")
	require.EqualValues(t, 120, testkit.MigrateDownOne(t, db, 120), "120 (community hosting records) must be rolled back first")
	require.EqualValues(t, 119, testkit.MigrateDownOne(t, db, 119), "119 (community label appeals) must be rolled back first")
	require.EqualValues(t, 118, testkit.MigrateDownOne(t, db, 118), "118 (community content label records) must be rolled back first")
	require.EqualValues(t, 117, testkit.MigrateDownOne(t, db, 117), "117 (comment removal notification facts) must be rolled back first")
	require.EqualValues(t, 116, testkit.MigrateDownOne(t, db, 116), "116 (moderation outcome notifications) must be rolled back first")
	require.EqualValues(t, 115, testkit.MigrateDownOne(t, db, 115), "115 (mobile OAuth codes) must be rolled back first")
	require.EqualValues(t, 114, testkit.MigrateDownOne(t, db, 114), "114 (user verifications) must be rolled back first")
	require.EqualValues(t, 113, testkit.MigrateDownOne(t, db, 113), "113 (signup email tickets) must be rolled back first")
	require.EqualValues(t, 112, testkit.MigrateDownOne(t, db, 112),
		"112 (users first sign-in state) must be rolled back first")
	require.EqualValues(t, 111, testkit.MigrateDownOne(t, db, 111),
		"111 (users coves profile record seen) must be rolled back first")
	require.EqualValues(t, 110, testkit.MigrateDownOne(t, db, 110),
		"110 (signup terms and email budget) must be rolled back first")
	require.EqualValues(t, 109, testkit.MigrateDownOne(t, db, 109), "109 (suggestion blank checks) must be rolled back first")
	require.EqualValues(t, 108, testkit.MigrateDownOne(t, db, 108), "108 (community display-name index) must be rolled back first")
	require.EqualValues(t, 107, testkit.MigrateDownOne(t, db, 107),
		"107 (moderation outcome notifications) must be rolled back first")
	require.EqualValues(t, 106, testkit.MigrateDownOne(t, db, 106), "106 (appeal outcomes) must be rolled back first")
	require.EqualValues(t, 105, testkit.MigrateDownOne(t, db, 105),
		"105 (automatic moderation actions) must be rolled back first")
	require.EqualValues(t, 104, testkit.MigrateDownOne(t, db, 104),
		"104 (admin report appeals) must be rolled back first")
	require.EqualValues(t, 103, testkit.MigrateDownOne(t, db, 103),
		"103 (discover hot hosted floor) must be rolled back first")
	require.EqualValues(t, 102, testkit.MigrateDownOne(t, db, 102),
		"102 (discover hot viewer sessions) must be rolled back first")
	require.EqualValues(t, 101, testkit.MigrateDownOne(t, db, 101),
		"101 (feed seen posts) must be rolled back first")
	require.EqualValues(t, 100, testkit.MigrateDownOne(t, db, 100),
		"100 (classification partial results) must be rolled back first")
	require.EqualValues(t, 99, testkit.MigrateDownOne(t, db, 99),
		"099 (classification deferral backoff) must be rolled back first")
	require.EqualValues(t, 98, testkit.MigrateDownOne(t, db, 98),
		"098 (classification score alerts) must be rolled back first")
	require.EqualValues(t, 97, testkit.MigrateDownOne(t, db, 97),
		"097 (classification verdicts) must be rolled back first")
	require.EqualValues(t, 96, testkit.MigrateDownOne(t, db, 96),
		"096 (classification image batches) must be rolled back first")
	require.EqualValues(t, 95, testkit.MigrateDownOne(t, db, 95),
		"095 (classification queue) must be rolled back first")
	require.EqualValues(t, 94, testkit.MigrateDownOne(t, db, 94),
		"094 (community nsfw flag events) must be rolled back first")
	require.EqualValues(t, 93, testkit.MigrateDownOne(t, db, 93),
		"093 (community report notifications) must be rolled back first")
	require.EqualValues(t, 92, testkit.MigrateDownOne(t, db, 92),
		"092 (community report dismissals) must be rolled back first")
	require.EqualValues(t, 91, testkit.MigrateDownOne(t, db, 91),
		"091 (moderation action role) must be rolled back first")
	require.EqualValues(t, 90, testkit.MigrateDownOne(t, db, 90),
		"090 (community ban actions) must be rolled back first")
	require.EqualValues(t, 89, testkit.MigrateDownOne(t, db, 89),
		"089 (community comment actions) must be rolled back first")
	require.EqualValues(t, 88, testkit.MigrateDownOne(t, db, 88),
		"088 (community post actions) must be rolled back first")
	require.EqualValues(t, 87, testkit.MigrateDownOne(t, db, 87),
		"087 (community post removal reasons) must be rolled back first")
	require.EqualValues(t, 86, testkit.MigrateDownOne(t, db, 86),
		"086 (community role record deletes) must be rolled back first")
	require.EqualValues(t, 85, testkit.MigrateDownOne(t, db, 85),
		"085 (community role invitations) must be rolled back first")
	require.EqualValues(t, 84, testkit.MigrateDownOne(t, db, 84),
		"084 (community write intents) must be rolled back first")
	require.EqualValues(t, 83, testkit.MigrateDownOne(t, db, 83),
		"083 (community subject versions) must be rolled back first")
	require.EqualValues(t, 82, testkit.MigrateDownOne(t, db, 82),
		"082 (community roles) must be rolled back first")
	require.EqualValues(t, 81, testkit.MigrateDownOne(t, db, 81),
		"081 (community subscription favorite) must be rolled back first")
	require.EqualValues(t, 80, testkit.MigrateDownOne(t, db, 80),
		"080 (moderation community record writes) must be rolled back first")
	require.EqualValues(t, 79, testkit.MigrateDownOne(t, db, 79),
		"079 (community provisioning accounts) must be rolled back first")
	require.EqualValues(t, 78, testkit.MigrateDownOne(t, db, 78),
		"078 (untyped gallery $type stamp) must be rolled back first")
	require.EqualValues(t, 77, testkit.MigrateDownOne(t, db, 77),
		"077 (Bluesky profile import dismissal) must be rolled back first")
	require.EqualValues(t, 76, testkit.MigrateDownOne(t, db, 76),
		"076 (account status rechecks) must be rolled back first")
	require.EqualValues(t, 75, testkit.MigrateDownOne(t, db, 75),
		"075 (moderation subject kind) must be rolled back first")
	require.EqualValues(t, 74, testkit.MigrateDownOne(t, db, 74),
		"074 (account status restrictions) must be rolled back first")
	require.EqualValues(t, 73, testkit.MigrateDownOne(t, db, 73),
		"073 (account ban hide reason) must be rolled back first")
	require.EqualValues(t, 72, testkit.MigrateDownOne(t, db, 72),
		"072 (account moderation subjects) must be rolled back first")
	require.EqualValues(t, 71, testkit.MigrateDownOne(t, db, 71),
		"071 (labels) must be rolled back first")
	require.EqualValues(t, 70, testkit.MigrateDownOne(t, db, 70),
		"070 (pending ban-check indexes) must be rolled back first")
	require.EqualValues(t, 69, testkit.MigrateDownOne(t, db, 69),
		"069 (ban hide markers) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 68, testkit.MigrateDownOne(t, db, 68),
		"068 (community ban index) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 67, testkit.MigrateDownOne(t, db, 67),
		"067 (community comment removals) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 66, testkit.MigrateDownOne(t, db, 66))
	require.EqualValues(t, 65, testkit.MigrateDownOne(t, db, 65))
	require.EqualValues(t, 64, testkit.MigrateDownOne(t, db, 64))
	require.EqualValues(t, 63, testkit.MigrateDownOne(t, db, 63))
	require.EqualValues(t, 62, testkit.MigrateDownOne(t, db, 62))
	require.EqualValues(t, 61, testkit.MigrateDownOne(t, db, 61))
	require.EqualValues(t, 60, testkit.MigrateDownOne(t, db, 60),
		"060 (users bio renamed to description) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 59, testkit.MigrateDownOne(t, db, 59),
		"059 (users origin username index) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 58, testkit.MigrateDownOne(t, db, 58),
		"058 (communities origin display) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 57, testkit.MigrateDownOne(t, db, 57),
		"057 (users profile origin) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 56, testkit.MigrateDownOne(t, db, 56),
		"056 (moderation content snapshots) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 55, testkit.MigrateDownOne(t, db, 55),
		"055 (notification public post withdrawals) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 54, testkit.MigrateDownOne(t, db, 54),
		"054 (upvote history index) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 53, testkit.MigrateDownOne(t, db, 53),
		"053 (notifications) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 52, testkit.MigrateDownOne(t, db, 52),
		"052 (moderation CDN purge targets) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 51, testkit.MigrateDownOne(t, db, 51),
		"051 (moderation action log indexes) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 50, testkit.MigrateDownOne(t, db, 50),
		"050 (moderation state) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 49, testkit.MigrateDownOne(t, db, 49),
		"049 (read-path indexes) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 48, testkit.MigrateDownOne(t, db, 48),
		"048 (Discover Hot snapshot tables) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 47, testkit.MigrateDownOne(t, db, 47),
		"047 (web OAuth binding) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 46, testkit.MigrateDownOne(t, db, 46),
		"046 (drop encryption_keys) sits on top of 045 and must be rolled back first")
	require.EqualValues(t, 45, testkit.MigrateDownOne(t, db, 45),
		"this test seeds the record-asserted state migration 045 repairs")

	ctx := context.Background()
	repo := NewCommunityRepository(db, credentialciphertest.Fixed())

	// Down uses IF EXISTS throughout, so a misnamed object would roll back
	// "successfully" and leave the trigger live. Prove it is actually gone.
	require.False(t, subscriberTriggerExists(t, db),
		"045 Down must remove the subscriber-count trigger")
	// Seed with SQL limited to columns that exist at 044: the production
	// Create writes columns added by later migrations.
	seedCommunity := func(name string) *communities.Community {
		t.Helper()
		did := "did:plc:m45" + name
		_, err := db.ExecContext(ctx, `
			INSERT INTO communities (
				did, handle, name, owner_did, created_by_did, hosted_by_did,
				visibility, created_at, updated_at
			) VALUES ($1, $2, $3, $1, $4, $5, $6, NOW(), NOW())
		`, did, "c-m45-"+name+".coves.local", "m45-"+name,
			"did:plc:m45creator", "did:web:coves.local", "public")
		require.NoError(t, err)
		return &communities.Community{DID: did}
	}

	withRelationships := seedCommunity(testkit.UniqueIDWithPrefix(t, "relationships"))
	for i, subscriberDID := range []string{"did:plc:m45subscriberone", "did:plc:m45subscribertwo"} {
		// Raw SQL: the repository writes columns added after migration 044.
		_, err := db.ExecContext(ctx, `
			INSERT INTO community_subscriptions (user_did, community_did, subscribed_at, content_visibility)
			VALUES ($1, $2, $3, 3)
		`, subscriberDID, withRelationships.DID, time.Now().Add(time.Duration(i)*time.Second))
		require.NoError(t, err)
	}

	withoutRelationships := seedCommunity(testkit.UniqueIDWithPrefix(t, "empty"))
	// The original column definition was nullable. The recount must clear a
	// NULL before SET NOT NULL runs, or the migration fails on real data.
	withNull := seedCommunity(testkit.UniqueIDWithPrefix(t, "null"))
	_, err := db.ExecContext(ctx, `
		UPDATE communities
		SET subscriber_count = CASE did WHEN $1 THEN 2000000000 WHEN $2 THEN 91 WHEN $3 THEN NULL END
		WHERE did IN ($1, $2, $3)
	`, withRelationships.DID, withoutRelationships.DID, withNull.DID)
	require.NoError(t, err)

	testkit.MigrateUp(t, db)
	require.True(t, subscriberTriggerExists(t, db))

	recountedNull, err := repo.GetByDID(ctx, withNull.DID)
	require.NoError(t, err)
	assert.Zero(t, recountedNull.SubscriberCount,
		"a NULL count must be recounted to zero before the column becomes NOT NULL")

	recounted, err := repo.GetByDID(ctx, withRelationships.DID)
	require.NoError(t, err)
	assert.Equal(t, 2, recounted.SubscriberCount,
		"the materialized count must be rebuilt from indexed subscription relationships")

	recountedEmpty, err := repo.GetByDID(ctx, withoutRelationships.DID)
	require.NoError(t, err)
	assert.Zero(t, recountedEmpty.SubscriberCount,
		"a record-asserted count with no supporting relationships must be cleared")

	lateSubscriberDID := "did:plc:m45late" + testkit.UniqueID(t)
	_, err = db.ExecContext(ctx, `
		INSERT INTO community_subscriptions (user_did, community_did, subscribed_at)
		VALUES ($1, $2, NOW())
	`, lateSubscriberDID, withRelationships.DID)
	require.NoError(t, err)

	afterInsert, err := repo.GetByDID(ctx, withRelationships.DID)
	require.NoError(t, err)
	assert.Equal(t, 3, afterInsert.SubscriberCount,
		"future relationship inserts must advance the materialized count")
	untouched, err := repo.GetByDID(ctx, withoutRelationships.DID)
	require.NoError(t, err)
	assert.Zero(t, untouched.SubscriberCount,
		"an insert for one community moved another community's count")

	// UPDATE OF community_did fires whenever the column is in the SET list.
	// Re-pointing to the same community must not move anything; re-pointing
	// to a different one must move both.
	_, err = db.ExecContext(ctx, `
		UPDATE community_subscriptions SET community_did = community_did
		WHERE user_did = $1 AND community_did = $2
	`, lateSubscriberDID, withRelationships.DID)
	require.NoError(t, err)
	sameTarget, err := repo.GetByDID(ctx, withRelationships.DID)
	require.NoError(t, err)
	assert.Equal(t, 3, sameTarget.SubscriberCount,
		"an UPDATE that leaves community_did unchanged must not move the count")

	_, err = db.ExecContext(ctx, `
		UPDATE community_subscriptions SET community_did = $3
		WHERE user_did = $1 AND community_did = $2
	`, lateSubscriberDID, withRelationships.DID, withoutRelationships.DID)
	require.NoError(t, err)
	movedFrom, err := repo.GetByDID(ctx, withRelationships.DID)
	require.NoError(t, err)
	movedTo, err := repo.GetByDID(ctx, withoutRelationships.DID)
	require.NoError(t, err)
	assert.Equal(t, 2, movedFrom.SubscriberCount, "re-pointing a subscription must decrement the old community")
	assert.Equal(t, 1, movedTo.SubscriberCount, "re-pointing a subscription must increment the new community")
	_, err = db.ExecContext(ctx, `
		UPDATE community_subscriptions SET community_did = $3
		WHERE user_did = $1 AND community_did = $2
	`, lateSubscriberDID, withoutRelationships.DID, withRelationships.DID)
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `
		DELETE FROM community_subscriptions
		WHERE user_did = $1 AND community_did = $2
	`, lateSubscriberDID, withRelationships.DID)
	require.NoError(t, err)

	afterDelete, err := repo.GetByDID(ctx, withRelationships.DID)
	require.NoError(t, err)
	assert.Equal(t, 2, afterDelete.SubscriberCount,
		"future relationship deletes must reduce the materialized count")

	// The constraints are the only loud part of the migration; prove they exist.
	_, err = db.ExecContext(ctx, `UPDATE communities SET subscriber_count = -1 WHERE did = $1`, withRelationships.DID)
	require.Error(t, err, "a negative subscriber count must be rejected by the CHECK constraint")
	_, err = db.ExecContext(ctx, `UPDATE communities SET subscriber_count = NULL WHERE did = $1`, withRelationships.DID)
	require.Error(t, err, "a NULL subscriber count must be rejected by NOT NULL")
}

func subscriberTriggerExists(t *testing.T, db interface {
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
},
) bool {
	t.Helper()
	var exists bool
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'maintain_community_subscriber_count')`,
	).Scan(&exists))
	return exists
}
