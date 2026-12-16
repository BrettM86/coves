//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// Migration 049 adds the read-path indexes and drops the ones that duplicate a
// UNIQUE constraint's index. Both directions must leave every constraint that
// actually enforces something in place.
func TestMigration049ReadPathIndexes(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	added := []string{"idx_posts_created", "idx_posts_score", "idx_comments_root_rkey", "idx_subscriptions_record_uri"}
	dropped := []string{
		"idx_posts_uri", "idx_votes_uri", "idx_votes_voter_subject", "idx_comments_uri",
		"idx_comments_uri_lookup", "idx_subscriptions_user_community", "idx_subscriptions_user",
	}
	// The constraint indexes that make the dropped ones redundant.
	kept := []string{
		"posts_uri_key", "votes_uri_key", "unique_voter_subject_active", "comments_uri_key",
		"community_subscriptions_user_did_community_did_key",
	}

	for _, name := range append(added, kept...) {
		require.Truef(t, indexExists(t, db, name), "after 049 Up, %s must exist", name)
	}
	for _, name := range dropped {
		require.Falsef(t, indexExists(t, db, name), "after 049 Up, redundant %s must be gone", name)
	}
	assertReadPathIndexDefinitions(t, db, "after 049 Up")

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
		"050 (moderation state) must be rolled back before testing 049")
	require.EqualValues(t, 49, testkit.MigrateDownOne(t, db, 49),
		"this test must exercise migration 049's Down section")
	for _, name := range append(dropped, kept...) {
		require.Truef(t, indexExists(t, db, name), "after 049 Down, %s must exist", name)
	}
	for _, name := range added {
		require.Falsef(t, indexExists(t, db, name), "after 049 Down, %s must be gone", name)
	}

	testkit.MigrateUp(t, db)
	for _, name := range append(added, kept...) {
		require.Truef(t, indexExists(t, db, name), "after reapplying 049, %s must exist", name)
	}
	assertReadPathIndexDefinitions(t, db, "after reapplying 049")
}

// assertReadPathIndexDefinitions checks that each index 049 builds is valid
// and has the intended column order and partial predicate. A CONCURRENTLY
// build that is interrupted leaves an INVALID index behind under the same
// name, which the planner never uses, so existence alone proves nothing.
func assertReadPathIndexDefinitions(t *testing.T, db *sql.DB, stage string) {
	t.Helper()
	expectedDefinitions := map[string]string{
		"idx_posts_created": "CREATE INDEX idx_posts_created ON public.posts USING btree " +
			"(created_at DESC, uri DESC) WHERE (deleted_at IS NULL)",
		"idx_posts_score": "CREATE INDEX idx_posts_score ON public.posts USING btree " +
			"(score DESC, created_at DESC, uri DESC) WHERE (deleted_at IS NULL)",
		"idx_comments_root_rkey": "CREATE INDEX idx_comments_root_rkey ON public.comments USING btree " +
			"(root_uri, rkey)",
		"idx_subscriptions_record_uri": "CREATE INDEX idx_subscriptions_record_uri ON public.community_subscriptions USING btree " +
			"(record_uri)",
	}
	for name, expectedDefinition := range expectedDefinitions {
		var valid bool
		var definition string
		err := db.QueryRowContext(context.Background(), `
			SELECT i.indisvalid, pg_get_indexdef(i.indexrelid)
			FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = $1
		`, name).Scan(&valid, &definition)
		require.NoErrorf(t, err, "%s: reading %s from pg_index", stage, name)
		require.Truef(t, valid, "%s: %s must be a valid index (indisvalid)", stage, name)
		require.Equalf(t, expectedDefinition, definition, "%s: %s definition", stage, name)
	}
}

func indexExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var exists bool
	err := db.QueryRowContext(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1)`, name).Scan(&exists)
	require.NoError(t, err)
	return exists
}
