//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/stretchr/testify/require"
)

func requireNotificationSQLState(t *testing.T, err error, code string) {
	t.Helper()
	_ = requireNotificationSQLError(t, err, code)
}

func requireNotificationSQLError(t *testing.T, err error, code string) *pq.Error {
	t.Helper()
	require.Error(t, err)
	var databaseError *pq.Error
	require.ErrorAs(t, err, &databaseError)
	require.Equal(t, pqerror.Code(code), databaseError.Code)
	return databaseError
}

type migrationNotification struct {
	recipientDID string
	reason       string
	recordURI    any
	recordCID    any
	actorDID     any
	subjectURI   any
	rootPostURI  any
}

func insertMigrationNotification(db *sql.DB, notification migrationNotification) error {
	_, err := db.Exec(`INSERT INTO notifications
		(recipient_did, reason, record_uri, record_cid, actor_did, subject_uri, root_post_uri)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, notification.recipientDID, notification.reason,
		notification.recordURI, notification.recordCID, notification.actorDID,
		notification.subjectURI, notification.rootPostURI)
	return err
}

func TestNotificationMigration053_ActivationSingleton(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM notification_activation`).Scan(&count))
	require.Equal(t, 1, count, "a migrated clone starts with one activation row")

	_, err := db.Exec(`INSERT INTO notification_activation (activated_at) VALUES (NOW())`)
	requireNotificationSQLState(t, err, "23505")
	_, err = db.Exec(`INSERT INTO notification_activation (singleton, activated_at) VALUES (false, NOW())`)
	requireNotificationSQLState(t, err, "23514")
}

func TestNotificationMigration053_DownAndUpRoundTrip(t *testing.T) {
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
		"054 (upvote history index) must be rolled back before testing 053's Down section")
	require.EqualValues(t, 53, testkit.MigrateDownOne(t, db, 53),
		"this must exercise 053's Down section, not an earlier migration")
	for _, table := range []string{"notifications", "notification_state", "notification_activation"} {
		var relation sql.NullString
		require.NoError(t, db.QueryRow(`SELECT to_regclass($1)`, table).Scan(&relation))
		require.Falsef(t, relation.Valid, "%s must be gone after 053 Down", table)
	}
	testkit.MigrateUp(t, db)
	for _, table := range []string{"notifications", "notification_state", "notification_activation"} {
		var relation sql.NullString
		require.NoError(t, db.QueryRow(`SELECT to_regclass($1)`, table).Scan(&relation))
		require.Truef(t, relation.Valid, "%s must be recreated by 053 Up", table)
	}
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM notification_activation`).Scan(&count))
	require.Equal(t, 1, count, "053 Up must seed exactly one activation row again")
}

func TestNotificationMigration055_DownAndUpRoundTrip(t *testing.T) {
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
		"this must exercise 055's Down section, not an earlier migration")
	var relation sql.NullString
	require.NoError(t, db.QueryRow(`SELECT to_regclass('notification_public_post_withdrawals')`).Scan(&relation))
	require.False(t, relation.Valid, "055 Down must drop notification_public_post_withdrawals")

	testkit.MigrateUp(t, db)
	require.NoError(t, db.QueryRow(`SELECT to_regclass('notification_public_post_withdrawals')`).Scan(&relation))
	require.True(t, relation.Valid, "055 Up must recreate notification_public_post_withdrawals")

	postURI := "at://did:plc:withdrawalmigration/social.coves.community.postv2/one"
	_, err := db.Exec(`INSERT INTO notification_public_post_withdrawals (post_uri, kind, community_rev)
		VALUES ($1, 'authorDelete', NULL)`, postURI)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO notification_public_post_withdrawals (post_uri, kind, community_rev)
		VALUES ($1, 'communityWithdrawal', 'rev-one')`, postURI)
	require.NoError(t, err, "both withdrawal kinds must coexist for the same post URI")

	for _, invalid := range []struct {
		name         string
		kind         string
		communityRev any
	}{
		{"unknown kind", "other", nil},
		{"author delete with rev", "authorDelete", "rev-two"},
		{"community withdrawal without rev", "communityWithdrawal", nil},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			_, err := db.Exec(`INSERT INTO notification_public_post_withdrawals (post_uri, kind, community_rev)
				VALUES ($1, $2, $3)`, postURI, invalid.kind, invalid.communityRev)
			requireNotificationSQLState(t, err, "23514")
		})
	}
	_, err = db.Exec(`INSERT INTO notification_public_post_withdrawals (post_uri, kind, community_rev)
		VALUES ($1, 'authorDelete', NULL)`, postURI)
	requireNotificationSQLState(t, err, "23505")
}

func TestNotificationMigration053_ReasonShapeChecks(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	recipientDID := "did:plc:notificationcheck" + testkit.UniqueID(t)
	createTestUser(t, db, "notificationcheck"+testkit.UniqueID(t)+".test", recipientDID)
	actorDID := "did:plc:notificationactor" + testkit.UniqueID(t)
	rootPostURI := "at://" + recipientDID + "/social.coves.community.post/root"
	valid := []migrationNotification{
		{recipientDID, "postReply", "at://" + actorDID + "/social.coves.community.comment/postreply", "bafyreply", actorDID, rootPostURI, rootPostURI},
		{recipientDID, "commentReply", "at://" + actorDID + "/social.coves.community.comment/commentreply", "bafyreply", actorDID, rootPostURI, rootPostURI},
		{recipientDID, "mention", "at://" + actorDID + "/social.coves.community.comment/mention", "bafymention", actorDID, nil, rootPostURI},
		{recipientDID, "upvote", nil, nil, nil, rootPostURI, rootPostURI},
	}
	for _, notification := range valid {
		require.NoErrorf(t, insertMigrationNotification(db, notification), "%s valid shape", notification.reason)
	}

	for _, example := range []struct {
		name   string
		valid  migrationNotification
		change func(*migrationNotification)
	}{
		{"upvote with actor", valid[3], func(row *migrationNotification) { row.actorDID = actorDID }},
		{"mention with subject", valid[2], func(row *migrationNotification) { row.subjectURI = rootPostURI }},
		{"postReply without CID", valid[0], func(row *migrationNotification) { row.recordCID = nil }},
		{"commentReply without CID", valid[1], func(row *migrationNotification) { row.recordCID = nil }},
	} {
		t.Run(example.name, func(t *testing.T) {
			invalid := example.valid
			example.change(&invalid)
			requireNotificationSQLState(t, insertMigrationNotification(db, invalid), "23514")
		})
	}
}

func TestNotificationMigration053_UniqueIndexes(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	suffix := testkit.UniqueID(t)
	recipientDID := "did:plc:notificationunique" + suffix
	otherRecipientDID := "did:plc:notificationother" + suffix
	createTestUser(t, db, "notificationunique"+suffix+".test", recipientDID)
	createTestUser(t, db, "notificationother"+suffix+".test", otherRecipientDID)
	rootPostURI := "at://" + recipientDID + "/social.coves.community.post/root"
	reply := migrationNotification{
		recipientDID, "postReply", "at://did:plc:replyauthor/social.coves.community.comment/reply", "bafyreply",
		"did:plc:replyauthor", rootPostURI, rootPostURI,
	}
	require.NoError(t, insertMigrationNotification(db, reply))
	require.Equal(t, "uq_notifications_record",
		requireNotificationSQLError(t, insertMigrationNotification(db, reply), "23505").Constraint)

	differentReason := reply
	differentReason.reason = "commentReply"
	require.NoError(t, insertMigrationNotification(db, differentReason), "record URI is reusable under another reason")
	differentRecipient := reply
	differentRecipient.recipientDID = otherRecipientDID
	require.NoError(t, insertMigrationNotification(db, differentRecipient), "record URI and reason are reusable for another recipient")

	group := migrationNotification{recipientDID, "upvote", nil, nil, nil, rootPostURI, rootPostURI}
	require.NoError(t, insertMigrationNotification(db, group))
	require.Equal(t, "uq_notifications_upvote_group",
		requireNotificationSQLError(t, insertMigrationNotification(db, group), "23505").Constraint)
}

func TestNotificationMigration053_RecipientForeignKeys(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	missingDID := "did:plc:notificationmissing" + testkit.UniqueID(t)
	rootPostURI := "at://" + missingDID + "/social.coves.community.post/root"
	requireNotificationSQLState(t, insertMigrationNotification(db,
		migrationNotification{missingDID, "upvote", nil, nil, nil, rootPostURI, rootPostURI}), "23503")
	_, err := db.Exec(`INSERT INTO notification_state (did) VALUES ($1)`, missingDID)
	requireNotificationSQLState(t, err, "23503")
}

func TestNotificationMigration053_ErasedRecipientCannotReceiveNotifications(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	recipientDID := "did:plc:notificationerased" + testkit.UniqueID(t)
	createTestUser(t, db, "notificationerased"+testkit.UniqueID(t)+".test", recipientDID)
	require.NoError(t, NewUserRepository(db).Delete(context.Background(), recipientDID))
	rootPostURI := "at://" + recipientDID + "/social.coves.community.post/root"
	requireNotificationSQLState(t, insertMigrationNotification(db,
		migrationNotification{recipientDID, "upvote", nil, nil, nil, rootPostURI, rootPostURI}), "23503")
}

// Migration 093 admits the communityReport group: one row per (recipient,
// community), subject at://<community DID>, no record, actor or root post.
func TestNotificationMigration093_CommunityReportGroupShape(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	suffix := testkit.UniqueID(t)
	recipientDID := "did:plc:notificationreport" + suffix
	createTestUser(t, db, "notificationreport"+suffix+".test", recipientDID)
	group := migrationNotification{
		recipientDID: recipientDID, reason: "communityReport",
		subjectURI: "at://did:plc:notificationreportcommunity" + suffix,
	}
	require.NoError(t, insertMigrationNotification(db, group),
		"a communityReport group with only a community subject is a valid row")

	withActor := group
	withActor.subjectURI = "at://did:plc:notificationreportother" + suffix
	withActor.actorDID = "did:plc:notificationreportactor" + suffix
	requireNotificationSQLState(t, insertMigrationNotification(db, withActor), "23514")

	requireNotificationSQLState(t, insertMigrationNotification(db, group), "23505")
}

func TestNotificationMigration093_DownAndUpRoundTrip(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	suffix := testkit.UniqueID(t)
	recipientDID := "did:plc:notificationreportrt" + suffix
	createTestUser(t, db, "notificationreportrt"+suffix+".test", recipientDID)
	group := migrationNotification{
		recipientDID: recipientDID, reason: "communityReport",
		subjectURI: "at://did:plc:notificationreportrtcommunity" + suffix,
	}
	require.NoError(t, insertMigrationNotification(db, group), "093 accepts a communityReport group")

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
		"093 (community report notifications) is the migration rolled back")
	var remaining int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE reason = 'communityReport'`).Scan(&remaining))
	require.Equal(t, 0, remaining, "093's down removes communityReport rows before restoring the reason check")
	requireNotificationSQLState(t, insertMigrationNotification(db, group), "23514")

	testkit.MigrateUp(t, db)
	require.NoError(t, insertMigrationNotification(db, group), "093 re-applied accepts a communityReport group again")
}

// moderationOutcomeNotification is a contentLabeled or appealResolved row as
// migration 107 admits it: subject_cid, event_id and appeal_outcome beside
// the 053 shape.
type moderationOutcomeNotification struct {
	migrationNotification
	subjectCID    any
	eventID       any
	appealOutcome any
}

func insertModerationOutcomeNotification(db *sql.DB, notification moderationOutcomeNotification) error {
	_, err := db.Exec(`INSERT INTO notifications
		(recipient_did, reason, record_uri, record_cid, actor_did, subject_uri, subject_cid, root_post_uri, event_id, appeal_outcome)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, notification.recipientDID, notification.reason,
		notification.recordURI, notification.recordCID, notification.actorDID, notification.subjectURI,
		notification.subjectCID, notification.rootPostURI, notification.eventID, notification.appealOutcome)
	return err
}

// Migration 107 admits contentLabeled and appealResolved: a subject and its
// CID, no record or actor, an event id, and an appeal outcome only on
// appealResolved.
func TestNotificationMigration107_ModerationOutcomeShape(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	suffix := testkit.UniqueID(t)
	recipientDID := "did:plc:notificationoutcome" + suffix
	createTestUser(t, db, "notificationoutcome"+suffix+".test", recipientDID)
	subjectURI := "at://" + recipientDID + "/social.coves.community.comment/labelled"
	rootPostURI := "at://" + recipientDID + "/social.coves.community.postv2/root"
	labeled := moderationOutcomeNotification{
		migrationNotification: migrationNotification{recipientDID: recipientDID, reason: "contentLabeled", subjectURI: subjectURI, rootPostURI: rootPostURI},
		subjectCID:            "bafylabelledcid",
		eventID:               "3moderationaction" + suffix,
	}
	granted := moderationOutcomeNotification{
		migrationNotification: migrationNotification{recipientDID: recipientDID, reason: "appealResolved", subjectURI: subjectURI},
		subjectCID:            "bafylabelledcid", eventID: "4101", appealOutcome: "granted",
	}
	denied := moderationOutcomeNotification{
		migrationNotification: migrationNotification{recipientDID: recipientDID, reason: "appealResolved", subjectURI: subjectURI, rootPostURI: rootPostURI},
		subjectCID:            "bafylabelledcid", eventID: "4102", appealOutcome: "denied",
	}
	for _, notification := range []moderationOutcomeNotification{labeled, granted, denied} {
		require.NoErrorf(t, insertModerationOutcomeNotification(db, notification), "%s %v valid shape", notification.reason, notification.appealOutcome)
	}

	for _, example := range []struct {
		name   string
		valid  moderationOutcomeNotification
		change func(*moderationOutcomeNotification)
	}{
		{"appealResolved without appeal outcome", granted, func(row *moderationOutcomeNotification) { row.appealOutcome = nil }},
		{"appealResolved with an unknown appeal outcome", granted, func(row *moderationOutcomeNotification) { row.appealOutcome = "withdrawn" }},
		{"contentLabeled with appeal outcome", labeled, func(row *moderationOutcomeNotification) { row.appealOutcome = "granted" }},
		{"contentLabeled without event id", labeled, func(row *moderationOutcomeNotification) { row.eventID = nil }},
		{"appealResolved without event id", granted, func(row *moderationOutcomeNotification) { row.eventID = nil }},
		{"contentLabeled without subject", labeled, func(row *moderationOutcomeNotification) { row.subjectURI = nil }},
		{"contentLabeled without subject CID", labeled, func(row *moderationOutcomeNotification) { row.subjectCID = nil }},
		{"appealResolved without subject CID", granted, func(row *moderationOutcomeNotification) { row.subjectCID = nil }},
		{"appealResolved with actor", granted, func(row *moderationOutcomeNotification) { row.actorDID = "did:plc:notificationoutcomeactor" + suffix }},
		{"upvote with event id", moderationOutcomeNotification{
			migrationNotification: migrationNotification{recipientDID: recipientDID, reason: "upvote", subjectURI: rootPostURI, rootPostURI: rootPostURI},
		}, func(row *moderationOutcomeNotification) { row.eventID = "4103" }},
		{"upvote with subject CID", moderationOutcomeNotification{
			migrationNotification: migrationNotification{recipientDID: recipientDID, reason: "upvote", subjectURI: rootPostURI, rootPostURI: rootPostURI},
		}, func(row *moderationOutcomeNotification) { row.subjectCID = "bafyupvotecid" }},
	} {
		t.Run(example.name, func(t *testing.T) {
			invalid := example.valid
			example.change(&invalid)
			invalid.eventID = uniqueOutcomeEventID(invalid.eventID, example.name)
			requireNotificationSQLState(t, insertModerationOutcomeNotification(db, invalid), "23514")
		})
	}
}

// uniqueOutcomeEventID keeps a rejected row's event id from colliding with a
// stored one, so the check constraint, not the unique index, rejects it.
func uniqueOutcomeEventID(eventID any, name string) any {
	if eventID == nil {
		return nil
	}
	return eventID.(string) + "-" + name
}

func TestNotificationMigration107_ModerationEventUniqueIndex(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	suffix := testkit.UniqueID(t)
	recipientDID := "did:plc:notificationevent" + suffix
	otherRecipientDID := "did:plc:notificationeventother" + suffix
	createTestUser(t, db, "notificationevent"+suffix+".test", recipientDID)
	createTestUser(t, db, "notificationeventother"+suffix+".test", otherRecipientDID)
	subjectURI := "at://" + recipientDID + "/social.coves.community.postv2/labelled"
	granted := moderationOutcomeNotification{
		migrationNotification: migrationNotification{recipientDID: recipientDID, reason: "appealResolved", subjectURI: subjectURI},
		subjectCID:            "bafylabelledcid", eventID: "4201", appealOutcome: "granted",
	}
	require.NoError(t, insertModerationOutcomeNotification(db, granted))

	duplicate := granted
	duplicate.recipientDID = otherRecipientDID
	require.Equal(t, "uq_notifications_moderation_event",
		requireNotificationSQLError(t, insertModerationOutcomeNotification(db, duplicate), "23505").Constraint,
		"one appealResolved per appeal, whoever the recipient")

	labeled := moderationOutcomeNotification{
		migrationNotification: migrationNotification{recipientDID: recipientDID, reason: "contentLabeled", subjectURI: subjectURI},
		subjectCID:            "bafylabelledcid", eventID: "4201",
	}
	require.NoError(t, insertModerationOutcomeNotification(db, labeled), "the same event id is reusable under the other reason")
}
