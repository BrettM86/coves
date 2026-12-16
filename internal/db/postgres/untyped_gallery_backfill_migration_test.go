//go:build integration

package postgres

import (
	"database/sql"
	"os"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Migration 078 stamps "$type":"social.coves.embed.images" on stored
// imagesWithAttachment galleries that omit the key, then writes the blob
// references (062/065 rules) and removal blocks (065 rules) those galleries
// were missing while their images were invisible to the readers.

const untypedGalleryCountQueryPath = "../../../scripts/sql/count_untyped_embed_galleries.sql"

func untypedGalleryCounts(t *testing.T, db *sql.DB) (posts, comments int) {
	t.Helper()
	query, err := os.ReadFile(untypedGalleryCountQueryPath)
	require.NoError(t, err)
	require.NoError(t, db.QueryRow(string(query)).Scan(&posts, &comments))
	return posts, comments
}

func untypedGalleryMigrationEmbed(galleryTypeMember string, cids []string) string {
	return `{"$type":"social.coves.embed.imagesWithAttachment","images":{` + galleryTypeMember +
		`"images":` + contentBackfillImageEntries(cids) + `},"attachment":` + nestedBackfillQuote() + `}`
}

func untypedGalleryStoredEmbed(t *testing.T, db *sql.DB, table, uri string) string {
	t.Helper()
	require.Contains(t, []string{"posts", "comments"}, table)
	var embed string
	require.NoError(t, db.QueryRow(`SELECT embed::text FROM `+table+` WHERE uri = $1`, uri).Scan(&embed))
	return embed
}

func TestUntypedGalleryBackfill078_StampsTypeAndBackfillsReferences(t *testing.T) {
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
		"078 (untyped gallery backfill) must be rolled back first")

	community := visibilityCommunity(t, db, testkit.UniqueID(t))
	author, commenter := "did:plc:"+testkit.UniqueID(t), "did:plc:"+testkit.UniqueID(t)
	createdAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	nine := contentBackfillCIDs(t, "untyped-nine", 9)

	live := seedVisibilityPost(t, db, community, author, testkit.TID(), "untyped live", createdAt)
	legacy := seedLegacyPost(t, db, community, author, testkit.TID(), "untyped legacy", createdAt)
	comment := seedActorComment(t, db, commenter, live, testkit.TID(), createdAt)
	deleted := seedVisibilityPost(t, db, community, author, testkit.TID(), "untyped deleted", createdAt)
	overLimit := seedVisibilityPost(t, db, community, author, testkit.TID(), "untyped nine", createdAt)
	removed := seedVisibilityPost(t, db, community, author, testkit.TID(), "untyped removed", createdAt)
	removedOverLimit := seedVisibilityPost(t, db, community, author, testkit.TID(), "untyped removed nine", createdAt)
	removedComment := seedActorComment(t, db, commenter, live, testkit.TID(), createdAt)
	deletedComment := seedActorComment(t, db, commenter, live, testkit.TID(), createdAt)
	overLimitComment := seedActorComment(t, db, commenter, live, testkit.TID(), createdAt)
	nullType := seedVisibilityPost(t, db, community, author, testkit.TID(), "null gallery type", createdAt)
	typed := seedVisibilityPost(t, db, community, author, testkit.TID(), "typed composite", createdAt)
	images := seedVisibilityPost(t, db, community, author, testkit.TID(), "images", createdAt)

	twoImages := []string{nestedBackfillFirstCID, nestedBackfillSecondCID}
	oneImage := []string{nestedBackfillFirstCID}
	const stampedType = `"$type":"social.coves.embed.images",`
	untyped := map[string]struct {
		table   string
		gallery []string
	}{
		live:      {"posts", twoImages},
		legacy:    {"posts", oneImage},
		comment:   {"comments", oneImage},
		deleted:   {"posts", oneImage},
		overLimit: {"posts", nine},
		removed:   {"posts", oneImage},
		// Removal blocks never serve anything, so an over-limit gallery still
		// gets the blocks 065 would write, though no references.
		removedOverLimit: {"posts", nine},
		removedComment:   {"comments", twoImages},
		deletedComment:   {"comments", oneImage},
		overLimitComment: {"comments", nine},
	}
	for uri, fixture := range untyped {
		nestedBackfillSetEmbed(t, db, fixture.table, uri, untypedGalleryMigrationEmbed("", fixture.gallery))
	}
	untouched := map[string]string{
		nullType: untypedGalleryMigrationEmbed(`"$type":null,`, oneImage),
		typed:    untypedGalleryMigrationEmbed(stampedType, twoImages),
		images:   contentBackfillImagesEmbed(twoImages),
	}
	for uri, embed := range untouched {
		nestedBackfillSetEmbed(t, db, "posts", uri, embed)
	}
	_, err := db.Exec(`UPDATE posts SET deleted_at = $2 WHERE uri = $1`, deleted, createdAt)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE comments SET deleted_at = $2 WHERE uri = $1`, deletedComment, createdAt)
	require.NoError(t, err)
	removalAction := nestedBackfillRemoval(t, db, removed)
	removedOverLimitAction := nestedBackfillRemoval(t, db, removedOverLimit)
	removedCommentAction := nestedBackfillRemoval(t, db, removedComment)

	untouchedBefore := map[string]string{}
	for uri := range untouched {
		untouchedBefore[uri] = untypedGalleryStoredEmbed(t, db, "posts", uri)
	}
	require.Empty(t, nestedBackfillBlocks(t, db))
	postsUntyped, commentsUntyped := untypedGalleryCounts(t, db)
	assert.Equal(t, 6, postsUntyped, "live, legacy, deleted, nine-image, removed and removed nine-image posts; the null-typed gallery has the key")
	assert.Equal(t, 4, commentsUntyped, "live, removed, deleted and nine-image comments")

	testkit.MigrateUp(t, db)

	for uri, fixture := range untyped {
		assert.JSONEq(t, untypedGalleryMigrationEmbed(stampedType, fixture.gallery), untypedGalleryStoredEmbed(t, db, fixture.table, uri),
			"%s %s gallery must be stamped", fixture.table, uri)
	}
	for uri, before := range untouchedBefore {
		assert.Equal(t, before, untypedGalleryStoredEmbed(t, db, "posts", uri), "%s must be byte-identical", uri)
	}

	assert.ElementsMatch(t, []contentBackfillReference{
		{author, nestedBackfillFirstCID, live, "post_image", true},
		{author, nestedBackfillSecondCID, live, "post_image", true},
		{community, nestedBackfillFirstCID, legacy, "post_image", true},
		{commenter, nestedBackfillFirstCID, comment, "comment_image", true},
		{author, nestedBackfillFirstCID, deleted, "post_image", false},
		{author, nestedBackfillFirstCID, removed, "post_image", true},
		{commenter, nestedBackfillFirstCID, removedComment, "comment_image", true},
		{commenter, nestedBackfillSecondCID, removedComment, "comment_image", true},
		{commenter, nestedBackfillFirstCID, deletedComment, "comment_image", false},
	}, contentBackfillRows(t, db, live, legacy, comment, deleted, overLimit, removed, nullType,
		removedOverLimit, removedComment, deletedComment, overLimitComment))
	authorOwner := sql.NullString{String: author, Valid: true}
	commenterOwner := sql.NullString{String: commenter, Valid: true}
	assert.ElementsMatch(t, []nestedBackfillBlock{
		{authorOwner, nestedBackfillFirstCID, removalAction, true},
		{authorOwner, "bafkreif7w6pamqnqgs5iqd5o45zcksj4sf7ry6s4btznnkblgenzwhmo7e", removedOverLimitAction, true},
		{authorOwner, "bafkreielnhl4gmc3we4aaeee3fpbzw3jckri3fptajlgwd3jyhvlqga3ki", removedOverLimitAction, true},
		{authorOwner, "bafkreifzi2ak326ly3h4bh5qgqerwqvivzg3fekpeiwcalwxfv63iw36em", removedOverLimitAction, true},
		{authorOwner, "bafkreibts4vy2awiqfydadnc522g35b7ow52r2xp7v7jrj2rg5kq6cluqi", removedOverLimitAction, true},
		{authorOwner, "bafkreigxoi3y2f62vcvws5jyemgpihg6cdz6nfbbat66upwh4jphv27ek4", removedOverLimitAction, true},
		{authorOwner, "bafkreibuwwkntmkwqo5s3zjzx4b2ewke5bfvyddagt54lylfljhg3i5xya", removedOverLimitAction, true},
		{authorOwner, "bafkreigruh4lovkijxcvklqkyx5kbxaa3k4bitfvhrxt5pwrxl2cf35bbe", removedOverLimitAction, true},
		{authorOwner, "bafkreihalpxy2gylbvvuofl7bahg5unr2ym36fe25buw6lnyd2xithlrta", removedOverLimitAction, true},
		{authorOwner, "bafkreihrj4ia2upinbp7ej75dvxs4zdhpninlziyxbqzkyq4spauoxa6ha", removedOverLimitAction, true},
		{commenterOwner, nestedBackfillFirstCID, removedCommentAction, true},
		{commenterOwner, nestedBackfillSecondCID, removedCommentAction, true},
	}, nestedBackfillBlocks(t, db))
	postsUntyped, commentsUntyped = untypedGalleryCounts(t, db)
	assert.Equal(t, 0, postsUntyped)
	assert.Equal(t, 0, commentsUntyped)

	// Rolling 078 back and applying it again changes nothing.
	snapshots := map[string]string{}
	for _, table := range []string{"posts", "comments", "blob_references", "moderation_media_blocks"} {
		snapshots[table] = nestedBackfillSnapshot(t, db, table, "")
	}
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
	require.EqualValues(t, 80, testkit.MigrateDownOne(t, db, 80))
	require.EqualValues(t, 79, testkit.MigrateDownOne(t, db, 79))
	require.EqualValues(t, 78, testkit.MigrateDownOne(t, db, 78))
	testkit.MigrateUp(t, db)
	for table, before := range snapshots {
		assert.Equal(t, before, nestedBackfillSnapshot(t, db, table, ""), "%s changed on Down and rerun", table)
	}
}
