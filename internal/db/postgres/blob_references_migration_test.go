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

func TestBlobReferencesMigration061_DownAndUpRoundTrip(t *testing.T) {
	db := testkit.DB(t)
	assertBlobReferencesMigration061(t, db)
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
	var relation sql.NullString
	require.NoError(t, db.QueryRow(`SELECT to_regclass('blob_references')`).Scan(&relation))
	require.False(t, relation.Valid)
	testkit.MigrateUp(t, db)
	assertBlobReferencesMigration061(t, db)
}

func assertBlobReferencesMigration061(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	var relation sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, `SELECT to_regclass('blob_references')`).Scan(&relation))
	require.True(t, relation.Valid, "migration 061 must create blob_references")

	const (
		owner      = "did:plc:blobmigrationowner"
		otherOwner = "did:plc:blobmigrationother"
		uri        = "at://did:plc:blobmigrationowner/social.coves.community.postv2/one"
		otherURI   = "at://did:plc:blobmigrationowner/social.coves.community.postv2/two"
		cid        = "bafyreib6tbnql2ux3whnfysbzabthaj2vvck53nimhbi5g5a7jgvgr5eqm"
		otherCID   = "bafyreigj3fwnwjuzr35k2kuzmb5dixxczrzjhqkr5srlqplsh6gq3bj3si"
	)
	for _, kind := range []string{"post_image", "comment_image", "external_thumb", "video_thumb", "avatar", "banner"} {
		t.Run(kind, func(t *testing.T) {
			var active bool
			var err error
			if kind == "post_image" {
				err = db.QueryRowContext(ctx, `INSERT INTO blob_references (owner_did, blob_cid, subject_uri, kind)
					VALUES ($1, $2, $3, $4) RETURNING active`, owner, cid, uri, kind).Scan(&active)
			} else {
				err = db.QueryRowContext(ctx, `INSERT INTO blob_references (owner_did, blob_cid, subject_uri, kind, active)
					VALUES ($1, $2, $3, $4, true) RETURNING active`, owner, otherCID, uri, kind).Scan(&active)
			}
			require.NoError(t, err)
			require.True(t, active)
		})
	}
	insert := func(ownerDID, blobCID, subjectURI, kind string) error {
		_, err := db.ExecContext(ctx, `INSERT INTO blob_references (owner_did, blob_cid, subject_uri, kind)
			VALUES ($1, $2, $3, $4)`, ownerDID, blobCID, subjectURI, kind)
		return err
	}
	for _, tc := range []struct {
		name       string
		ownerDID   string
		subjectURI string
		kind       string
	}{
		{"different owner", otherOwner, uri, "post_image"},
		{"different subject", owner, otherURI, "post_image"},
		{"different kind", owner, uri, "comment_image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, insert(tc.ownerDID, cid, tc.subjectURI, tc.kind))
		})
	}
	for _, tc := range []struct {
		name string
		kind string
		code pqerror.Code
	}{
		{"unknown kind", "unknown", "23514"},
		{"duplicate key", "post_image", "23505"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := insert(owner, cid, uri, tc.kind)
			require.Error(t, err)
			var databaseError *pq.Error
			require.ErrorAs(t, err, &databaseError)
			require.Equal(t, tc.code, databaseError.Code)
		})
	}

	var ownerCIDIndex, cidIndex bool
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT COALESCE(bool_or(i.indnkeyatts >= 2 AND first.attname = 'owner_did' AND second.attname = 'blob_cid'), false),
		       COALESCE(bool_or(first.attname = 'blob_cid'), false)
		FROM pg_index i
		JOIN pg_class table_class ON table_class.oid = i.indrelid
		JOIN pg_namespace namespace ON namespace.oid = table_class.relnamespace
		JOIN pg_attribute first ON first.attrelid = i.indrelid AND first.attnum = i.indkey[0]
		LEFT JOIN pg_attribute second ON second.attrelid = i.indrelid AND second.attnum = i.indkey[1]
		WHERE namespace.nspname = current_schema() AND table_class.relname = 'blob_references'
		  AND i.indisvalid AND i.indisready AND i.indnkeyatts > 0
	`).Scan(&ownerCIDIndex, &cidIndex))
	require.True(t, ownerCIDIndex, "an index must lead with owner_did, blob_cid")
	require.True(t, cidIndex, "an index must lead with blob_cid")
}
