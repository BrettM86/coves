//go:build integration

package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"Coves/internal/core/discover"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The hosted floor as the repository serves it: at least one post from a
// Coves-hosted community in every ten Discover Hot emissions. The selection
// rule itself is proven in internal/core/discover; these tests own what only
// the repository can get wrong — the hosted facts frozen into a snapshot, the
// emission counter carried through a checkpoint, and the counter surviving
// pages, replays and the hydration refill.

// discoverHotFloorFlags is one stored candidate's hosted-floor facts.
type discoverHotFloorFlags struct {
	Hosted   bool
	Eligible bool
}

// loadDiscoverHotFloorFlags returns the hosted-floor facts of every candidate
// of a snapshot, as a cursor page loads them.
func loadDiscoverHotFloorFlags(t *testing.T, db *sql.DB, snapshotID int64) map[string]discoverHotFloorFlags {
	t.Helper()

	candidates, err := loadDiscoverHotCandidates(context.Background(), db, snapshotID)
	require.NoError(t, err)
	flags := make(map[string]discoverHotFloorFlags, len(candidates))
	for _, candidate := range candidates {
		flags[candidate.URI] = discoverHotFloorFlags{Hosted: candidate.Hosted, Eligible: candidate.HostedFloorEligible}
	}
	return flags
}

// B8: the build freezes "hosted" (a non-NULL credential, even an empty one)
// and "floor eligible" (hosted and score >= 0) per candidate, and a later
// change to which communities hold credentials does not reach a snapshot that
// is reused or paged.
func TestDiscoverRepo_HotSnapshotFreezesHostedFloorFlags(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	const authorDID = "did:plc:hotfloorflagsauthor"
	createdAt := time.Now().Add(-4 * time.Hour).Truncate(time.Second)

	hosted := emptyCiphertextCommunity(t, db, "hotfloorflagshosted")
	plain := uncredentialedCommunity(t, db, "hotfloorflagsplain")
	hostedZero := fixtures.Post(t, db, hosted, authorDID, "hosted, score 0", 0, createdAt)
	hostedNegative := fixtures.Post(t, db, hosted, authorDID, "hosted, score -1", -1, createdAt)
	plainZero := fixtures.Post(t, db, plain, authorDID, "not hosted, score 0", 0, createdAt)

	want := map[string]discoverHotFloorFlags{
		hostedZero:     {Hosted: true, Eligible: true},
		hostedNegative: {Hosted: true, Eligible: false},
		plainZero:      {Hosted: false, Eligible: false},
	}

	repository := NewDiscoverRepository(db, "hot-floor-flags-secret").(*postgresDiscoverRepo)
	_, cursor := readDiscoverHotRoot(t, repository, "", 1)
	require.NotNil(t, cursor)
	snapshot := readPersistedDiscoverHotSnapshot(t, db, "")
	assert.Equal(t, want, loadDiscoverHotFloorFlags(t, db, snapshot.id),
		"the build must store hosted = credential present and eligible = hosted with score >= 0")

	_, err := db.ExecContext(ctx, `UPDATE communities SET pds_refresh_token_encrypted = NULL WHERE did = $1`, hosted)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE communities SET pds_refresh_token_encrypted = $2 WHERE did = $1`,
		plain, []byte("a stored refresh token"))
	require.NoError(t, err)

	readDiscoverHotRoot(t, repository, "", 1)
	require.Equal(t, 1, countDiscoverHotSnapshots(t, db, ""),
		"the second first page must reuse the snapshot built thirty seconds or less ago")
	_, _, err = getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{Limit: 1, Cursor: cursor})
	require.NoError(t, err)

	assert.Equal(t, want, loadDiscoverHotFloorFlags(t, db, snapshot.id),
		"a reused or paged snapshot must keep the hosted facts frozen at its build")
}

// B9: the checkpoint carries PostsSinceHosted, and the counter is part of the
// checkpoint's identity.
func TestDiscoverRepo_HotCheckpointRoundTripsPostsSinceHosted(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	var snapshotID int64
	require.NoError(t, db.QueryRowContext(ctx, `
		INSERT INTO discover_hot_snapshots (
			algorithm_version, viewer_scope, ranking_time, expires_at
		) VALUES ($1, $2, NOW(), NOW() + INTERVAL '5 minutes')
		RETURNING id
	`, discoverHotAlgorithmVersion, discoverHotViewerScope("")).Scan(&snapshotID))

	state := func(postsSinceHosted int) discover.DiscoverHotSelectionState {
		return discover.DiscoverHotSelectionState{
			CommunityPositions: map[string]int{"did:plc:hotfloorcheckpointa": 2, "did:plc:hotfloorcheckpointb": 1},
			RecentCommunities:  []string{"did:plc:hotfloorcheckpointa", "did:plc:hotfloorcheckpointb", "did:plc:hotfloorcheckpointa"},
			PostsSinceHosted:   postsSinceHosted,
		}
	}

	repository := NewDiscoverRepository(db, "hot-floor-checkpoint-secret").(*postgresDiscoverRepo)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()

	sevenID, err := repository.storeDiscoverHotCheckpoint(ctx, tx, snapshotID, state(7))
	require.NoError(t, err)
	threeID, err := repository.storeDiscoverHotCheckpoint(ctx, tx, snapshotID, state(3))
	require.NoError(t, err)
	sevenAgainID, err := repository.storeDiscoverHotCheckpoint(ctx, tx, snapshotID, state(7))
	require.NoError(t, err)

	assert.NotEqual(t, sevenID, threeID, "states differing only in PostsSinceHosted are distinct checkpoints")
	assert.Equal(t, sevenID, sevenAgainID, "the same state must deduplicate to one checkpoint")

	loadedSeven, _, err := loadDiscoverHotCheckpoint(ctx, tx, snapshotID, sevenID, "")
	require.NoError(t, err)
	assert.Equal(t, state(7), loadedSeven)
	loadedThree, _, err := loadDiscoverHotCheckpoint(ctx, tx, snapshotID, threeID, "")
	require.NoError(t, err)
	assert.Equal(t, state(3), loadedThree)
}

// B10 acceptance: twelve higher-ranked non-hosted posts and one low-ranked
// hosted post, read four at a time. The hosted post is the tenth post served,
// for an anonymous and a signed-in viewer, and replaying the cursor that
// fetched page 3 serves page 3 again.
func TestDiscoverRepo_HotHostedPostFillsTheTenthSlotAcrossPages(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	const authorDID = "did:plc:hotfloorpageauthor"
	// Equal timestamps give every post the same age and the same away credit,
	// so score alone orders them: 1200, 1100, ..., 100 all outrank a score-0
	// post with the largest hosted bonus.
	createdAt := time.Now().Add(-4 * time.Hour).Truncate(time.Second)
	nonHosted := make([]string, 12)
	for i := range nonHosted {
		community := uncredentialedCommunity(t, db, fmt.Sprintf("hotfloorpage%02d", i))
		nonHosted[i] = fixtures.Post(t, db, community, authorDID,
			fmt.Sprintf("hot floor page post %d", i), 1200-100*i, createdAt)
	}
	hostedPost := fixtures.Post(t, db, hostedCommunity(t, db, "hotfloorpagehosted"), authorDID,
		"hot floor page hosted post", 0, createdAt)

	wantPages := [][]string{
		{nonHosted[0], nonHosted[1], nonHosted[2], nonHosted[3]},
		{nonHosted[4], nonHosted[5], nonHosted[6], nonHosted[7]},
		{nonHosted[8], hostedPost, nonHosted[9], nonHosted[10]},
		{nonHosted[11]},
	}

	repository := NewDiscoverRepository(db, "hot-floor-page-secret").(*postgresDiscoverRepo)
	for _, viewer := range []struct {
		name      string
		viewerDID string
	}{
		{name: "anonymous", viewerDID: ""},
		{name: "signed in", viewerDID: "did:plc:" + testkit.UniqueIDWithPrefix(t, "hotfloorpagev")},
	} {
		t.Run(viewer.name, func(t *testing.T) {
			var cursor *string
			for page, want := range wantPages {
				feed, next, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
					ViewerDID: viewer.viewerDID,
					Limit:     4,
					Cursor:    cursor,
				})
				require.NoError(t, err)
				require.Equalf(t, want, discoverURIs(feed), "page %d", page+1)

				if page == 2 {
					replay, _, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
						ViewerDID: viewer.viewerDID,
						Limit:     4,
						Cursor:    cursor,
					})
					require.NoError(t, err)
					assert.Equal(t, want, discoverURIs(replay),
						"replaying the cursor that fetched page 3 must serve the identical page")
				}

				if page == len(wantPages)-1 {
					assert.Nil(t, next, "the last page has no cursor")
				} else {
					require.NotNilf(t, next, "page %d must return a cursor", page+1)
				}
				cursor = next
			}
		})
	}
}

// B13: at the floor boundary the forced hosted post H1 disappears between
// revalidation and hydration. The refill restarts from the input checkpoint,
// still owes the floor, and forces the next hosted post H2 into H1's slot even
// though a non-hosted head outranks H2. The returned checkpoint counts only
// what was emitted, so the next hosted post is forced ten positions after H2.
func TestDiscoverRepo_HotHostedFloorRefillsWhenForcedPostDisappearsBeforeHydration(t *testing.T) {
	db := testkit.DB(t)
	ctx := context.Background()
	const (
		authorDID = "did:plc:hotfloorraceauthor"
		lockClass = 1_126_644_103
		lockID    = 1
	)
	// One community per post and equal timestamps. Scores are far enough apart
	// that the hosted bonus (< 3.0 in the numerator) cannot reorder them:
	// every non-hosted post (1.9e9 down to 1e8) outranks H1 (1e6), which
	// outranks H2 (1e4), which outranks H3 (100).
	createdAt := time.Now().Add(-4 * time.Hour).Truncate(time.Second)
	nonHosted := make([]string, 19)
	for i := range nonHosted {
		community := uncredentialedCommunity(t, db, fmt.Sprintf("hotfloorrace%02d", i))
		nonHosted[i] = fixtures.Post(t, db, community, authorDID,
			fmt.Sprintf("hot floor race post %d", i), 1_900_000_000-100_000_000*i, createdAt)
	}
	vanishedH1 := fixtures.Post(t, db, hostedCommunity(t, db, "hotfloorraceh1"), authorDID, "hot floor race H1", 1_000_000, createdAt)
	h2 := fixtures.Post(t, db, hostedCommunity(t, db, "hotfloorraceh2"), authorDID, "hot floor race H2", 10_000, createdAt)
	h3 := fixtures.Post(t, db, hostedCommunity(t, db, "hotfloorraceh3"), authorDID, "hot floor race H3", 100, createdAt)

	repository := NewDiscoverRepository(db, "hot-floor-race-secret").(*postgresDiscoverRepo)
	repository.discoverHotWorkDeadline = 10 * time.Second
	firstPage, inputCursor, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{Limit: 9})
	require.NoError(t, err)
	require.Equal(t, nonHosted[:9], discoverURIs(firstPage), "nine non-hosted posts bring the counter to the floor")
	require.NotNil(t, inputCursor)

	gate := installDiscoverHotHydrationGate(t, db, vanishedH1, lockClass, lockID)

	type pageResult struct {
		feed   []*discoverHotTestItem
		cursor *string
		err    error
	}
	results := make(chan pageResult, 1)
	go func() {
		feed, cursor, requestErr := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
			Limit:  2,
			Cursor: inputCursor,
		})
		results <- pageResult{feed: feed, cursor: cursor, err: requestErr}
	}()

	waitForDiscoverHotAdvisoryLock(t, db, gate.holderPID)
	mutation, err := db.ExecContext(ctx, `
		UPDATE discover_hot_hydration_posts
		SET deleted_at = clock_timestamp()
		WHERE uri = $1
	`, vanishedH1)
	require.NoError(t, err)
	mutated, err := mutation.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, mutated)
	gate.release(t)

	secondPage := <-results
	require.NoError(t, secondPage.err)
	assert.Equal(t, []string{h2, nonHosted[9]}, discoverURIs(secondPage.feed),
		"the refill must force H2 into the vanished H1's tenth slot")
	require.NotNil(t, secondPage.cursor)

	finalPage, finalCursor, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
		Limit:  20,
		Cursor: secondPage.cursor,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{
		nonHosted[10], nonHosted[11], nonHosted[12], nonHosted[13],
		nonHosted[14], nonHosted[15], nonHosted[16], nonHosted[17],
		h3, nonHosted[18],
	}, discoverURIs(finalPage),
		"the checkpoint must count from the emitted H2, forcing H3 ten positions later")
	assert.Nil(t, finalCursor)
}

// Migration 103: rows written before it read as not hosted with a zero
// counter, eligibility requires hosted, the counter is never negative, and
// Down removes the three columns.
func TestMigration103DiscoverHotHostedFloor(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()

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
		"103 (discover hot hosted floor) must be the migration rolled back")
	assert.Empty(t, discoverHotHostedFloorColumns(t, db), "Down must drop the hosted-floor columns")

	var snapshotID int64
	require.NoError(t, db.QueryRowContext(ctx, `
		INSERT INTO discover_hot_snapshots (
			algorithm_version, viewer_scope, ranking_time, expires_at
		) VALUES ($1, $2, NOW(), NOW() + INTERVAL '5 minutes')
		RETURNING id
	`, discoverHotAlgorithmVersion, "hosted-floor-migration").Scan(&snapshotID))
	_, err := db.ExecContext(ctx, `
		INSERT INTO discover_hot_candidates (snapshot_id, uri, community_did, base_rank, created_at)
		VALUES ($1, 'at://did:plc:hotfloormigration/social.coves.community.post/old', 'did:plc:hotfloormigration', 1, NOW())
	`, snapshotID)
	require.NoError(t, err)
	oldDigest := sha256.Sum256([]byte("hosted-floor-migration-old"))
	_, err = db.ExecContext(ctx, `
		INSERT INTO discover_hot_checkpoints (snapshot_id, state_digest, community_positions, recent_communities)
		VALUES ($1, $2, '{}'::jsonb, $3)
	`, snapshotID, oldDigest[:], pq.Array([]string{}))
	require.NoError(t, err)

	testkit.MigrateUp(t, db)

	var hosted, eligible bool
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT hosted, hosted_floor_eligible FROM discover_hot_candidates WHERE snapshot_id = $1
	`, snapshotID).Scan(&hosted, &eligible))
	assert.False(t, hosted, "a pre-103 candidate reads as not hosted")
	assert.False(t, eligible, "a pre-103 candidate reads as not floor eligible")
	var postsSinceHosted int
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT posts_since_hosted FROM discover_hot_checkpoints WHERE snapshot_id = $1
	`, snapshotID).Scan(&postsSinceHosted))
	assert.Equal(t, 0, postsSinceHosted, "a pre-103 checkpoint reads a zero counter")

	_, err = db.ExecContext(ctx, `
		INSERT INTO discover_hot_candidates (snapshot_id, uri, community_did, base_rank, created_at, hosted, hosted_floor_eligible)
		VALUES ($1, 'at://did:plc:hotfloormigration/social.coves.community.post/bad', 'did:plc:hotfloormigration', 1, NOW(), false, true)
	`, snapshotID)
	assert.Error(t, err, "a candidate cannot be floor eligible without being hosted")

	negativeDigest := sha256.Sum256([]byte("hosted-floor-migration-negative"))
	_, err = db.ExecContext(ctx, `
		INSERT INTO discover_hot_checkpoints (snapshot_id, state_digest, community_positions, recent_communities, posts_since_hosted)
		VALUES ($1, $2, '{}'::jsonb, $3, -1)
	`, snapshotID, negativeDigest[:], pq.Array([]string{}))
	assert.Error(t, err, "a checkpoint counter cannot be negative")
}

// discoverHotHostedFloorColumns returns which of migration 103's columns exist.
func discoverHotHostedFloorColumns(t *testing.T, db *sql.DB) []string {
	t.Helper()

	var columns []string
	require.NoError(t, db.QueryRowContext(context.Background(), `
		SELECT coalesce(array_agg(table_name || '.' || column_name ORDER BY table_name, column_name), '{}')
		FROM information_schema.columns
		WHERE table_schema = 'public'
			AND (table_name, column_name) IN (
				('discover_hot_candidates', 'hosted'),
				('discover_hot_candidates', 'hosted_floor_eligible'),
				('discover_hot_checkpoints', 'posts_since_hosted')
			)
	`).Scan(pq.Array(&columns)))
	return columns
}
