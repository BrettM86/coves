//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/users"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// insertSeenPost records that viewerDID saw postURI at the time the SQL
// expression firstSeenAt evaluates to (e.g. "now() - interval '192 hours'").
func insertSeenPost(t *testing.T, db *sql.DB, viewerDID, postURI, firstSeenAt string) {
	t.Helper()

	_, err := db.ExecContext(context.Background(),
		`INSERT INTO feed_seen_posts (viewer_did, post_uri, first_seen_at) VALUES ($1, $2, `+firstSeenAt+`)`,
		viewerDID, postURI)
	require.NoErrorf(t, err, "seeding seen row (%s, %s)", viewerDID, postURI)
}

type seenRow struct {
	viewerDID string
	postURI   string
}

// seenRowsOf returns the seen rows of the given viewers, ordered by viewer
// then post.
func seenRowsOf(t *testing.T, db *sql.DB, viewerDIDs ...string) []seenRow {
	t.Helper()

	rows, err := db.QueryContext(context.Background(), `
		SELECT viewer_did, post_uri FROM feed_seen_posts
		WHERE viewer_did = ANY($1)
		ORDER BY viewer_did, post_uri
	`, pq.Array(viewerDIDs))
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	result := []seenRow{}
	for rows.Next() {
		var row seenRow
		require.NoError(t, rows.Scan(&row.viewerDID, &row.postURI))
		result = append(result, row)
	}
	require.NoError(t, rows.Err())
	return result
}

func seenRowCountOf(t *testing.T, db *sql.DB, viewerDID string) int {
	t.Helper()

	var count int
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM feed_seen_posts WHERE viewer_did = $1`, viewerDID).Scan(&count))
	return count
}

func feedSeenPostsExists(t *testing.T, db *sql.DB) bool {
	t.Helper()

	var exists bool
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT to_regclass('public.feed_seen_posts') IS NOT NULL`).Scan(&exists))
	return exists
}

func TestMigration101FeedSeenPosts(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()

	t.Run("primary key is (viewer_did, post_uri)", func(t *testing.T) {
		var columns []string
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT array_agg(a.attname::text ORDER BY k.ordinality)
			FROM pg_index i
			JOIN unnest(i.indkey) WITH ORDINALITY AS k(attnum, ordinality) ON true
			JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
			WHERE i.indrelid = to_regclass('public.feed_seen_posts') AND i.indisprimary
		`).Scan(pq.Array(&columns)))
		assert.Equal(t, []string{"viewer_did", "post_uri"}, columns)
	})

	t.Run("an index covers first_seen_at alone", func(t *testing.T) {
		var count int
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT count(*)
			FROM pg_index i
			JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
			WHERE i.indrelid = to_regclass('public.feed_seen_posts')
			  AND i.indnatts = 1
			  AND a.attname = 'first_seen_at'
		`).Scan(&count))
		assert.Equal(t, 1, count, "feed_seen_posts needs one index whose only column is first_seen_at")
	})

	t.Run("a duplicate insert keeps the original first_seen_at", func(t *testing.T) {
		viewerDID := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seendup")
		postURI := "at://did:plc:" + testkit.UniqueIDWithPrefix(t, "seenauth") + "/social.coves.community.post/" + testkit.TID()
		_, err := db.ExecContext(ctx, `
			INSERT INTO feed_seen_posts (viewer_did, post_uri, first_seen_at)
			VALUES ($1, $2, '2026-11-01T00:00:00Z')
		`, viewerDID, postURI)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `
			INSERT INTO feed_seen_posts (viewer_did, post_uri, first_seen_at)
			VALUES ($1, $2, '2026-11-05T00:00:00Z')
			ON CONFLICT DO NOTHING
		`, viewerDID, postURI)
		require.NoError(t, err)

		var firstSeen string
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT to_char(first_seen_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS')
			FROM feed_seen_posts WHERE viewer_did = $1 AND post_uri = $2
		`, viewerDID, postURI).Scan(&firstSeen))
		assert.Equal(t, "2026-11-01T00:00:00", firstSeen)
	})

	t.Run("down drops the table and up restores it", func(t *testing.T) {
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
		require.EqualValues(t, 103, testkit.MigrateDownOne(t, db, 103))
		require.EqualValues(t, 102, testkit.MigrateDownOne(t, db, 102))
		require.EqualValues(t, 101, testkit.MigrateDownOne(t, db, 101))
		assert.False(t, feedSeenPostsExists(t, db), "goose Down of 101 must drop feed_seen_posts")

		testkit.MigrateUp(t, db)
		assert.True(t, feedSeenPostsExists(t, db), "MigrateUp must recreate feed_seen_posts")
	})
}

func TestFeedSeenRepository_SweepExpiredSeenPosts_DeletesOnlyRowsOlderThanSevenDays(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	viewerA := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenva")
	viewerB := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenvb")
	postP := "at://did:plc:" + testkit.UniqueIDWithPrefix(t, "seenap") + "/social.coves.community.post/" + testkit.TID()
	postQ := "at://did:plc:" + testkit.UniqueIDWithPrefix(t, "seenaq") + "/social.coves.community.post/" + testkit.TID()

	insertSeenPost(t, db, viewerA, postP, "now() - interval '192 hours'")
	insertSeenPost(t, db, viewerB, postQ, "now() - interval '168 hours 1 minute'")
	insertSeenPost(t, db, viewerB, postP, "now() - interval '144 hours'")

	removed, err := NewFeedSeenRepository(db).SweepExpiredSeenPosts(context.Background())
	require.NoError(t, err)
	assert.EqualValues(t, 2, removed)
	assert.Equal(t, []seenRow{{viewerDID: viewerB, postURI: postP}}, seenRowsOf(t, db, viewerA, viewerB),
		"only the 6-day-old row may survive")
}

func TestFeedSeenRepository_SweepExpiredSeenPosts_DeletesAtMostOneBatchPerCall(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	viewer := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenbatch")
	_, err := db.ExecContext(ctx, `
		INSERT INTO feed_seen_posts (viewer_did, post_uri, first_seen_at)
		SELECT $1, 'at://did:plc:seenbatchauthor/social.coves.community.post/' || g, now() - interval '200 hours'
		FROM generate_series(1, 10001) AS g
	`, viewer)
	require.NoError(t, err)

	repo := NewFeedSeenRepository(db)
	removed, err := repo.SweepExpiredSeenPosts(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 10000, removed)
	assert.Equal(t, 1, seenRowCountOf(t, db, viewer))

	removed, err = repo.SweepExpiredSeenPosts(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 1, removed)
	assert.Equal(t, 0, seenRowCountOf(t, db, viewer))
}

func TestUserRepo_Delete_RemovesOnlyTheErasedViewersSeenRows(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	repo := NewUserRepository(db)

	viewerA := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenerasea")
	viewerB := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenkeepb")
	for _, did := range []string{viewerA, viewerB} {
		_, err := repo.Create(ctx, &users.User{DID: did, Handle: testkit.UniqueIDWithPrefix(t, "seenh") + ".test", PDSURL: "https://test.pds"})
		require.NoError(t, err)
	}
	postP := "at://did:plc:" + testkit.UniqueIDWithPrefix(t, "seenap") + "/social.coves.community.post/" + testkit.TID()
	postQ := "at://did:plc:" + testkit.UniqueIDWithPrefix(t, "seenaq") + "/social.coves.community.post/" + testkit.TID()
	insertSeenPost(t, db, viewerA, postP, "now()")
	insertSeenPost(t, db, viewerA, postQ, "now()")
	insertSeenPost(t, db, viewerB, postP, "now()")

	require.NoError(t, repo.Delete(ctx, viewerA))

	assert.Equal(t, 0, seenRowCountOf(t, db, viewerA), "erasing A must delete all of A's seen rows")
	assert.Equal(t, []seenRow{{viewerDID: viewerB, postURI: postP}}, seenRowsOf(t, db, viewerB),
		"erasing A must keep B's seen rows")
}

func TestUserRepo_Delete_KeepsOtherViewersSeenRowsForDeletedPostAndAuthor(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	repo := NewUserRepository(db)

	communityName := testkit.UniqueIDWithPrefix(t, "seencomm")
	communityDID, err := fixtures.Community(ctx, db, communityName, "owner"+communityName)
	require.NoError(t, err)

	viewerB := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenviewer")
	authorC := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenauthor")
	for _, did := range []string{viewerB, authorC} {
		_, err := repo.Create(ctx, &users.User{DID: did, Handle: testkit.UniqueIDWithPrefix(t, "seenh") + ".test", PDSURL: "https://test.pds"})
		require.NoError(t, err)
	}
	postP := seedErasurePost(t, db, communityDID, authorC, "seen", recountCounts{}, 0, 0, 0)
	insertSeenPost(t, db, viewerB, postP, "now()")

	require.NoError(t, NewPostRepository(db).SoftDelete(ctx, postP))
	assert.Equal(t, []seenRow{{viewerDID: viewerB, postURI: postP}}, seenRowsOf(t, db, viewerB),
		"deleting the post must keep other viewers' seen rows for it")

	require.NoError(t, repo.Delete(ctx, authorC))
	assert.Equal(t, []seenRow{{viewerDID: viewerB, postURI: postP}}, seenRowsOf(t, db, viewerB),
		"erasing the post's author must keep other viewers' seen rows for it")
}

// seedIndexedSeenPost inserts a community, an author and one indexed post by
// that author, and returns the post's at-uri.
func seedIndexedSeenPost(t *testing.T, db *sql.DB, name string) string {
	t.Helper()

	ctx := context.Background()
	communityName := testkit.UniqueIDWithPrefix(t, "seenst"+name)
	communityDID, err := fixtures.Community(ctx, db, communityName, "owner"+communityName)
	require.NoError(t, err)
	authorDID := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenstauth")
	_, err = NewUserRepository(db).Create(ctx, &users.User{DID: authorDID, Handle: testkit.UniqueIDWithPrefix(t, "seenh") + ".test", PDSURL: "https://test.pds"})
	require.NoError(t, err)
	return seedErasurePost(t, db, communityDID, authorDID, "seenstore"+name, recountCounts{}, 0, 0, 0)
}

func seenFirstSeenAt(t *testing.T, db *sql.DB, viewerDID, postURI string) string {
	t.Helper()

	var firstSeen string
	require.NoError(t, db.QueryRowContext(context.Background(), `
		SELECT to_char(first_seen_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS')
		FROM feed_seen_posts WHERE viewer_did = $1 AND post_uri = $2
	`, viewerDID, postURI).Scan(&firstSeen))
	return firstSeen
}

// B8: only indexed posts are stored, and storing a post again keeps its
// original first_seen_at.
func TestFeedSeenRepository_StoreSeenPosts_StoresOnlyIndexedPostsAndKeepsFirstSeenAt(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	repo := NewFeedSeenRepository(db)
	viewer := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenstv")
	indexedPost := seedIndexedSeenPost(t, db, "p1")
	unindexedPost := "at://did:plc:" + testkit.UniqueIDWithPrefix(t, "seenstun") + "/social.coves.community.post/" + testkit.TID()

	require.NoError(t, repo.StoreSeenPosts(ctx, viewer, []string{indexedPost, unindexedPost}))
	require.Equal(t, []seenRow{{viewerDID: viewer, postURI: indexedPost}}, seenRowsOf(t, db, viewer),
		"only the indexed post may be stored")

	_, err := db.ExecContext(ctx, `
		UPDATE feed_seen_posts SET first_seen_at = '2026-11-01T00:00:00Z'
		WHERE viewer_did = $1 AND post_uri = $2
	`, viewer, indexedPost)
	require.NoError(t, err)

	require.NoError(t, repo.StoreSeenPosts(ctx, viewer, []string{indexedPost}))
	assert.Equal(t, []seenRow{{viewerDID: viewer, postURI: indexedPost}}, seenRowsOf(t, db, viewer))
	assert.Equal(t, "2026-11-01T00:00:00", seenFirstSeenAt(t, db, viewer, indexedPost),
		"a second store must keep the original first_seen_at")
}

// B9(a): a viewer with a committed erasure marker gets no seen rows, while an
// unmarked viewer storing the same post does.
func TestFeedSeenRepository_StoreSeenPosts_WritesNothingForAnErasedViewer(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	repo := NewFeedSeenRepository(db)
	erasedViewer := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenerased")
	liveViewer := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenlive")
	post := seedIndexedSeenPost(t, db, "er")
	_, err := db.ExecContext(ctx, `INSERT INTO deleted_accounts (did) VALUES ($1)`, erasedViewer)
	require.NoError(t, err)

	require.NoError(t, repo.StoreSeenPosts(ctx, erasedViewer, []string{post}))
	require.NoError(t, repo.StoreSeenPosts(ctx, liveViewer, []string{post}))

	assert.Equal(t, []seenRow{{viewerDID: liveViewer, postURI: post}}, seenRowsOf(t, db, liveViewer),
		"an unmarked viewer's seen post must be stored")
	assert.Equal(t, 0, seenRowCountOf(t, db, erasedViewer), "an erased viewer must get no seen rows")
}

// B9(b): a store racing the viewer's erasure waits on the shared erasure
// lock, then sees the committed marker and writes nothing.
func TestFeedSeenRepository_StoreSeenPosts_WaitsForViewerErasure(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	repo := NewFeedSeenRepository(db)
	viewer := "did:plc:" + testkit.UniqueIDWithPrefix(t, "seenrace")
	post := seedIndexedSeenPost(t, db, "rc")

	// The fixture transaction stands in for account erasure: it holds the
	// viewer's exclusive erasure lock and writes the marker, uncommitted.
	erasure, erasureProcessID := notificationRaceTransaction(t, db, ctx)
	_, err := erasure.ExecContext(ctx, "SELECT pg_advisory_xact_lock("+ErasureLockKeySQL+")", viewer)
	require.NoError(t, err)
	_, err = erasure.ExecContext(ctx, `INSERT INTO deleted_accounts (did) VALUES ($1)`, viewer)
	require.NoError(t, err)

	results := make(chan error, 1)
	go func() {
		results <- repo.StoreSeenPosts(ctx, viewer, []string{post})
	}()

	returnedBeforeErasure := false
	var result error
	testkit.WaitFor(t, 3*time.Second, func() (bool, error) {
		select {
		case result = <-results:
			returnedBeforeErasure = true
			return true, nil
		default:
		}
		var waiting bool
		err := db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_locks waiter
				WHERE waiter.locktype = 'advisory' AND NOT waiter.granted AND waiter.mode = 'ShareLock'
					AND waiter.database = (SELECT oid FROM pg_database WHERE datname = current_database())
					AND $1 = ANY(pg_blocking_pids(waiter.pid)))`, erasureProcessID).Scan(&waiting)
		return waiting, err
	}, testkit.WithDescription("StoreSeenPosts waiting on the viewer's shared erasure lock, or returning"))
	assert.False(t, returnedBeforeErasure, "StoreSeenPosts must wait on the viewer's shared erasure lock")

	require.NoError(t, erasure.Commit())
	if !returnedBeforeErasure {
		select {
		case result = <-results:
		case <-ctx.Done():
			require.FailNow(t, "StoreSeenPosts did not return after the erasure committed", ctx.Err().Error())
		}
	}
	require.NoError(t, result)
	assert.Equal(t, 0, seenRowCountOf(t, db, viewer), "no seen row may outlive the viewer's erasure")
}
