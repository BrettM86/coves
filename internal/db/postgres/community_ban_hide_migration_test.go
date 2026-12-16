//go:build integration

package postgres_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/atproto/jetstream"
	"Coves/internal/core/communities"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Migration 069 adds the index-time ban hide markers without rewriting a row:
// comments and votes that existed before it stay visible and counted even when
// their author is under an active community ban, because nobody classified them
// at index time. The ban history the classification reads is initialized from
// the bans already in community_bans, so a comment the banned author writes
// after the migration is hidden.
func TestMigration069PreservesExistingRowsAndInitializesBanHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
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
		"069 (ban hide markers) must be rolled back to seed rows at version 68")

	testID := testkit.UniqueID(t)
	communityDID, err := fixtures.Community(ctx, db, "bh8-"+testID, "bh8owner-"+testID+".test")
	require.NoError(t, err)
	authorDID := "did:plc:bh8author" + testID
	fixtures.User(t, db, "bh8author-"+testID+".test", authorDID)
	postURI := fixtures.Post(t, db, communityDID, "did:plc:bh8poster"+testID, "post in C", 0,
		time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	const postCID = "bafytest" // fixtures.Post's CID

	commentURI := "at://" + authorDID + "/" + jetstream.CommentCollection + "/bh8existing"
	_, err = db.Exec(`
		INSERT INTO comments (uri, cid, rkey, commenter_did, root_uri, root_cid,
		                      parent_uri, parent_cid, content, created_at)
		VALUES ($1, 'bafyreibh8existing', 'bh8existing', $2, $3, $4, $3, $4, 'written before 069', $5)`,
		commentURI, authorDID, postURI, postCID, time.Date(2026, 3, 1, 1, 0, 0, 0, time.UTC))
	require.NoError(t, err, "seeding A's existing comment")
	voteURI := "at://" + authorDID + "/social.coves.feed.vote/bh8existingvote"
	_, err = db.Exec(`
		INSERT INTO votes (uri, cid, rkey, voter_did, subject_uri, subject_cid, direction, created_at, indexed_at)
		VALUES ($1, 'bafyreibh8vote', 'bh8existingvote', $2, $3, $4, 'up', $5, NOW())`,
		voteURI, authorDID, postURI, postCID, time.Date(2026, 3, 1, 1, 0, 0, 0, time.UTC))
	require.NoError(t, err, "seeding A's existing vote")
	_, err = db.Exec(`UPDATE posts SET upvote_count = 1, downvote_count = 0, score = 1, comment_count = 1 WHERE uri = $1`,
		postURI)
	require.NoError(t, err, "setting the post's counts to include A's comment and vote")
	_, err = db.Exec(`
		INSERT INTO community_bans (community_did, subject_did, record_key, record_cid, reason)
		VALUES ($1, $2, $3, 'bafyreibh8ban', 'spam')`,
		communityDID, authorDID, communities.BanRecordKey(authorDID))
	require.NoError(t, err, "seeding A's active ban in C")

	testkit.MigrateUp(t, db)

	var commentReason, voteReason sql.NullString
	require.NoError(t, db.QueryRow(`SELECT hide_reason FROM comments WHERE uri = $1`, commentURI).Scan(&commentReason))
	assert.Equal(t, sql.NullString{}, commentReason, "a comment that predates 069 is not hidden")
	require.NoError(t, db.QueryRow(`SELECT hide_reason FROM votes WHERE uri = $1`, voteURI).Scan(&voteReason))
	assert.Equal(t, sql.NullString{}, voteReason, "a vote that predates 069 is not hidden")

	var upvotes, downvotes, score, commentCount int
	require.NoError(t, db.QueryRow(`SELECT upvote_count, downvote_count, score, comment_count FROM posts WHERE uri = $1`,
		postURI).Scan(&upvotes, &downvotes, &score, &commentCount))
	assert.Equal(t, []int{1, 0, 1, 1}, []int{upvotes, downvotes, score, commentCount},
		"post upvote_count, downvote_count, score, comment_count unchanged by 069")

	consumer := jetstream.NewCommentEventConsumer(postgres.NewCommentRepository(db), db)
	newCommentURI := "at://" + authorDID + "/" + jetstream.CommentCollection + "/bh8new"
	require.NoError(t, consumer.HandleEvent(ctx, &jetstream.JetstreamEvent{
		Kind:   "commit",
		Did:    authorDID,
		TimeUS: time.Now().UnixMicro(),
		Commit: &jetstream.CommitEvent{
			Rev:        testkit.TID(),
			Operation:  "create",
			Collection: jetstream.CommentCollection,
			RKey:       "bh8new",
			CID:        "bafyreibh8new",
			Record: map[string]interface{}{
				"$type":   jetstream.CommentCollection,
				"content": "written after 069",
				"reply": map[string]interface{}{
					"root":   map[string]interface{}{"uri": postURI, "cid": postCID},
					"parent": map[string]interface{}{"uri": postURI, "cid": postCID},
				},
				"createdAt": "2026-03-01T02:00:00Z",
			},
		},
	}), "A's new comment on the C post")

	var newReason sql.NullString
	require.NoError(t, db.QueryRow(`SELECT hide_reason FROM comments WHERE uri = $1`, newCommentURI).Scan(&newReason))
	assert.Equal(t, sql.NullString{String: "community_ban", Valid: true}, newReason,
		"a comment indexed after 069 under a ban that predates it is hidden")
}
