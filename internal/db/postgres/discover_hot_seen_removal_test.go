//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedSeenRemovalPosts seeds one visible post per entry of hoursOld, each in
// its own community so diversity never reorders or drops one, and returns the
// URIs in the order given.
func seedSeenRemovalPosts(t *testing.T, db *sql.DB, label string, hoursOld []int) []string {
	t.Helper()

	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	result := make([]string, len(hoursOld))
	for i, hours := range hoursOld {
		name := fmt.Sprintf("%s-%02d", testkit.UniqueIDWithPrefix(t, label), i)
		communityDID, err := fixtures.Community(ctx, db, name, name+".test")
		require.NoError(t, err)
		result[i] = fixtures.Post(t, db, communityDID, "did:plc:seenremovalauthor",
			fmt.Sprintf("Seen removal post %d", i), 100, now.Add(-time.Duration(hours)*time.Hour))
	}
	return result
}

// storedDiscoverHotURIs returns the candidate URIs stored in the newest
// snapshot of a viewer's scope ("" for anonymous).
func storedDiscoverHotURIs(t *testing.T, db *sql.DB, viewerDID string) []string {
	t.Helper()

	snapshot := readPersistedDiscoverHotSnapshot(t, db, viewerDID)
	uris := make([]string, 0, len(snapshot.baseRanks))
	for uri := range snapshot.baseRanks {
		uris = append(uris, uri)
	}
	return uris
}

func seenRemovalViewer(t *testing.T, prefix string) string {
	t.Helper()
	return "did:plc:" + testkit.UniqueIDWithPrefix(t, prefix)
}

// B1 + B2: the build drops the viewer's seen posts from the newest N
// candidates (seen posts still count toward N, so the 6th, older post does not
// backfill), and the stored-candidate cap is checked after removal.
func TestDiscoverRepo_HotBuildRemovesViewerSeenCandidates(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name                 string
		storedCandidateLimit int
	}{
		{name: "default stored-candidate cap"},
		{name: "stored-candidate cap fits only the unseen candidates", storedCandidateLimit: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db := testkit.DB(t)
			// posts[0..4] are the newest five; posts[5] is older than all of them.
			posts := seedSeenRemovalPosts(t, db, "seenbuild", []int{2, 3, 4, 5, 6, 10})
			viewer := seenRemovalViewer(t, "seenbuildv")
			insertSeenPost(t, db, viewer, posts[1], "now()")
			insertSeenPost(t, db, viewer, posts[3], "now()")

			repository := NewDiscoverRepository(db, "seen-removal-build-secret").(*postgresDiscoverRepo)
			repository.discoverHotCandidateLimit = 5
			repository.discoverHotStoredCandidateLimit = tc.storedCandidateLimit

			feed, cursor, err := getDiscoverHotViaGenerator(context.Background(), repository, discoverHotTestRequest{
				ViewerDID: viewer,
				Limit:     25,
			})
			require.NoError(t, err, "the build must remove seen candidates before checking the stored-candidate cap")

			unseen := []string{posts[0], posts[2], posts[4]}
			assert.ElementsMatch(t, unseen, storedDiscoverHotURIs(t, db, viewer),
				"the snapshot must store exactly the unseen newest-five candidates")
			assert.ElementsMatch(t, unseen, discoverURIs(feed),
				"the first page must serve exactly the unseen candidates")
			assert.Nil(t, cursor)
		})
	}
}

// B3: a viewer who has seen every visible post gets an empty first page, not
// an error.
func TestDiscoverRepo_HotFirstPageIsEmptyWhenViewerHasSeenEverything(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	posts := seedSeenRemovalPosts(t, db, "seenall", []int{2, 3, 4})
	viewer := seenRemovalViewer(t, "seenallv")
	for _, uri := range posts {
		insertSeenPost(t, db, viewer, uri, "now()")
	}

	repository := NewDiscoverRepository(db, "seen-removal-all-secret").(*postgresDiscoverRepo)
	feed, cursor, err := getDiscoverHotViaGenerator(context.Background(), repository, discoverHotTestRequest{
		ViewerDID: viewer,
		Limit:     25,
	})
	require.NoError(t, err, "an all-seen first page is empty, not unavailable")
	assert.Empty(t, discoverURIs(feed))
	assert.Nil(t, cursor)
}

// B6: a first page that reuses a snapshot built before the viewer reported a
// post seen still excludes that post.
func TestDiscoverRepo_HotReusedSnapshotFirstPageExcludesNewlySeenPost(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	posts := seedSeenRemovalPosts(t, db, "seenreuse", []int{2, 3, 4})
	viewer := seenRemovalViewer(t, "seenreusev")
	repository := NewDiscoverRepository(db, "seen-removal-reuse-secret").(*postgresDiscoverRepo)

	first, _ := readDiscoverHotRoot(t, repository, viewer, 25)
	require.ElementsMatch(t, posts, first)
	seenPost := posts[1]

	require.NoError(t, NewFeedSeenRepository(db).StoreSeenPosts(ctx, viewer, []string{seenPost}))

	second, cursor := readDiscoverHotRoot(t, repository, viewer, 25)
	assert.Equal(t, 1, countDiscoverHotSnapshots(t, db, viewer),
		"the second first page must reuse the snapshot built thirty seconds or less ago")
	assert.ElementsMatch(t, []string{posts[0], posts[2]}, second,
		"a reused snapshot's first page must exclude a post seen after the build")
	assert.Nil(t, cursor)
}

// B7 [GUARD]: one viewer's seen rows remove nothing for another viewer or for
// anonymous readers.
func TestDiscoverRepo_HotSeenRowsAreIsolatedToTheirViewer(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	posts := seedSeenRemovalPosts(t, db, "seeniso", []int{2, 3, 4})
	viewerA := seenRemovalViewer(t, "seenisoa")
	viewerB := seenRemovalViewer(t, "seenisob")
	insertSeenPost(t, db, viewerA, posts[0], "now()")
	insertSeenPost(t, db, viewerA, posts[2], "now()")

	repository := NewDiscoverRepository(db, "seen-removal-isolation-secret").(*postgresDiscoverRepo)
	for _, reader := range []struct {
		name      string
		viewerDID string
	}{
		{name: "another signed-in viewer", viewerDID: viewerB},
		{name: "anonymous", viewerDID: ""},
	} {
		served, _ := readDiscoverHotRoot(t, repository, reader.viewerDID, 25)
		assert.ElementsMatch(t, posts, served, "%s must be served the posts viewer A has seen", reader.name)
		assert.ElementsMatch(t, posts, storedDiscoverHotURIs(t, db, reader.viewerDID),
			"%s's snapshot must store the posts viewer A has seen", reader.name)
	}
}

// B4 [GUARD]: replaying a cursor returns the identical page even after the
// viewer reports posts from that page and the next one seen, because those
// rows postdate the cursor's checkpoint.
func TestDiscoverRepo_HotCursorReplayIgnoresPostsSeenAfterCheckpoint(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	// One post per community and equal scores, so the order is newest first:
	// page 1 = posts[0..1], page 2 = posts[2..3], page 3 = posts[4..5].
	posts := seedSeenRemovalPosts(t, db, "seenreplay", []int{2, 4, 6, 8, 10, 12, 14})
	viewer := seenRemovalViewer(t, "seenreplayv")
	seedZeroCreditDiscoverHotSession(t, db, viewer)
	repository := NewDiscoverRepository(db, "seen-removal-replay-secret").(*postgresDiscoverRepo)

	first, cursor := readDiscoverHotRoot(t, repository, viewer, 2)
	require.Equal(t, []string{posts[0], posts[1]}, first)
	require.NotNil(t, cursor)

	secondFeed, _, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
		ViewerDID: viewer,
		Limit:     2,
		Cursor:    cursor,
	})
	require.NoError(t, err)
	require.Equal(t, []string{posts[2], posts[3]}, discoverURIs(secondFeed))

	require.NoError(t, NewFeedSeenRepository(db).StoreSeenPosts(ctx, viewer, []string{posts[3], posts[4]}))

	replayFeed, _, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
		ViewerDID: viewer,
		Limit:     2,
		Cursor:    cursor,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{posts[2], posts[3]}, discoverURIs(replayFeed),
		"a replayed cursor must serve the identical page despite posts seen after its checkpoint")
}

// Hosted floor + B4: replaying the cursor that fetched the page holding the
// forced hosted post serves that page again, even after the viewer reports its
// posts and the next page's post seen, because those rows postdate the
// cursor's checkpoint and the checkpoint carries the floor counter.
func TestDiscoverRepo_HotCursorReplayKeepsHostedFloorSlotAfterPostsSeen(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	// One post per community and equal scores, so the order is newest first:
	// posts[0..11]. The hosted post is 48 hours old with score 0, ranking below
	// all twelve, so only the floor places it tenth.
	posts := seedSeenRemovalPosts(t, db, "seenfloor", []int{2, 4, 6, 8, 10, 12, 14, 16, 18, 20, 22, 24})
	hostedPost := fixtures.Post(t, db, hostedCommunity(t, db, "seenfloorhosted"), "did:plc:seenremovalauthor",
		"Seen removal hosted post", 0, time.Now().Truncate(time.Second).Add(-48*time.Hour))
	viewer := seenRemovalViewer(t, "seenfloorv")
	seedZeroCreditDiscoverHotSession(t, db, viewer)
	repository := NewDiscoverRepository(db, "seen-removal-floor-replay-secret").(*postgresDiscoverRepo)

	first, cursor := readDiscoverHotRoot(t, repository, viewer, 4)
	require.Equal(t, []string{posts[0], posts[1], posts[2], posts[3]}, first)
	require.NotNil(t, cursor)

	secondFeed, inputCursor, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
		ViewerDID: viewer,
		Limit:     4,
		Cursor:    cursor,
	})
	require.NoError(t, err)
	require.Equal(t, []string{posts[4], posts[5], posts[6], posts[7]}, discoverURIs(secondFeed))
	require.NotNil(t, inputCursor)

	thirdFeed, _, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
		ViewerDID: viewer,
		Limit:     4,
		Cursor:    inputCursor,
	})
	require.NoError(t, err)
	require.Equal(t, []string{posts[8], hostedPost, posts[9], posts[10]}, discoverURIs(thirdFeed),
		"the hosted post is forced into the tenth slot")

	require.NoError(t, NewFeedSeenRepository(db).StoreSeenPosts(ctx, viewer,
		[]string{posts[8], hostedPost, posts[10], posts[11]}))

	replayFeed, _, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
		ViewerDID: viewer,
		Limit:     4,
		Cursor:    inputCursor,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{posts[8], hostedPost, posts[9], posts[10]}, discoverURIs(replayFeed),
		"a replayed cursor must serve the identical floor page despite posts seen after its checkpoint")
}

// B5: a cursor page excludes exactly the viewer's seen rows with
// first_seen_at strictly before the input checkpoint's created_at — not the
// snapshot's ranking time, not <=, and not later rows.
func TestDiscoverRepo_HotCursorPageExcludesPostsSeenBeforeCheckpoint(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	// Newest first: page 1 = posts[0..1]; from the cursor the next in line are
	// posts[2], posts[3], posts[4], posts[5].
	posts := seedSeenRemovalPosts(t, db, "seenbound", []int{2, 4, 6, 8, 10, 12, 14})
	viewer := seenRemovalViewer(t, "seenboundv")
	seedZeroCreditDiscoverHotSession(t, db, viewer)
	repository := NewDiscoverRepository(db, "seen-removal-bound-secret").(*postgresDiscoverRepo)

	first, cursor := readDiscoverHotRoot(t, repository, viewer, 2)
	require.Equal(t, []string{posts[0], posts[1]}, first)
	require.NotNil(t, cursor)

	snapshot := readPersistedDiscoverHotSnapshot(t, db, viewer)
	var (
		checkpointID int64
		rankingTime  time.Time
		checkpointAt time.Time
	)
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT c.id, s.ranking_time, c.created_at
		FROM discover_hot_checkpoints c
		JOIN discover_hot_snapshots s ON s.id = c.snapshot_id
		WHERE c.snapshot_id = $1
		ORDER BY c.id
	`, snapshot.id).Scan(&checkpointID, &rankingTime, &checkpointAt))
	require.True(t, rankingTime.Before(checkpointAt),
		"the snapshot's ranking time (%s) must precede the checkpoint's created_at (%s)", rankingTime, checkpointAt)

	persisted := fmt.Sprintf(`(SELECT %%s FROM discover_hot_checkpoints c
		JOIN discover_hot_snapshots s ON s.id = c.snapshot_id WHERE c.id = %d)`, checkpointID)
	// X: seen between the snapshot's ranking time and the checkpoint.
	insertSeenPost(t, db, viewer, posts[2], fmt.Sprintf(persisted, "s.ranking_time + (c.created_at - s.ranking_time) / 2"))
	// Y: seen after the checkpoint.
	insertSeenPost(t, db, viewer, posts[3], fmt.Sprintf(persisted, "c.created_at + interval '1 second'"))
	// B: seen exactly at the checkpoint.
	insertSeenPost(t, db, viewer, posts[4], fmt.Sprintf(persisted, "c.created_at"))

	var midpoint time.Time
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT first_seen_at FROM feed_seen_posts WHERE viewer_did = $1 AND post_uri = $2`,
		viewer, posts[2]).Scan(&midpoint))
	require.True(t, rankingTime.Before(midpoint) && midpoint.Before(checkpointAt),
		"X's first_seen_at (%s) must lie strictly between ranking time (%s) and checkpoint (%s)",
		midpoint, rankingTime, checkpointAt)

	feed, _, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
		ViewerDID: viewer,
		Limit:     2,
		Cursor:    cursor,
	})
	require.NoError(t, err)
	served := discoverURIs(feed)
	assert.NotContains(t, served, posts[2],
		"a post seen before the input checkpoint was created must not be served from that cursor")
	assert.Equal(t, []string{posts[3], posts[4]}, served,
		"the page must refill to the limit with the post seen after the checkpoint and the one seen exactly at it")
}
