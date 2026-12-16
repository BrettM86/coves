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

// The popularity key for community List (sort popular or empty) and Search
// (sort popular, and relevance inside a tier) is the combined subscriber count
// — the native Coves subscriber_count plus bridged_subscriber_count, summed as
// bigint — then the home instance's stored post count,
// COALESCE(bridged_post_count, 0). Coves-native visible posts (what PostCount
// serves) are not a sort key. The served SubscriberCount stays the native
// count.

// popularSumCommunity describes one fixture row. Native subscribers, member
// count and bridged stats are written by plain SQL after creation: the sort
// reads the stored counters, and B3 needs values no fixture could reach by
// seeding subscription rows.
type popularSumCommunity struct {
	name               string
	description        string
	nativeSubscribers  int64
	bridgedSubscribers int64
	visiblePosts       int
	bridgedPosts       *int // nil leaves bridged_post_count NULL
	memberCount        int
}

func intPtr(v int) *int { return &v }

// seedPopularSumCommunities inserts the rows in slice order, so ascending id
// follows slice order, and returns them by name.
func seedPopularSumCommunities(t *testing.T, db *sql.DB, repo communities.Repository, rows []popularSumCommunity) map[string]*communities.Community {
	t.Helper()
	ctx := context.Background()
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	seeded := map[string]*communities.Community{}
	for i, row := range rows {
		stored := seedListableCommunity(t, db, repo, row.name, "public", 0, row.visiblePosts, base.Add(time.Duration(i)*time.Hour))

		var bridgedPosts sql.NullInt64
		if row.bridgedPosts != nil {
			bridgedPosts = sql.NullInt64{Int64: int64(*row.bridgedPosts), Valid: true}
		}
		_, err := db.ExecContext(ctx, `
			UPDATE communities SET
				subscriber_count = $2,
				bridged_subscriber_count = $3,
				bridged_post_count = $4,
				member_count = $5,
				description = NULLIF($6, '')
			WHERE did = $1`,
			stored.DID, row.nativeSubscribers, row.bridgedSubscribers, bridgedPosts, row.memberCount, row.description)
		require.NoErrorf(t, err, "setting counters for %s", row.name)
		seeded[row.name] = stored
	}
	return seeded
}

// searchRelevanceScore is the Search relevance column for one community, used
// to prove a fixture's similarity premise.
func searchRelevanceScore(t *testing.T, db *sql.DB, did, query string) float64 {
	t.Helper()
	var score float64
	err := db.QueryRowContext(context.Background(), `
		SELECT GREATEST(similarity(name, $2), similarity(COALESCE(display_name, ''), $2))
			+ similarity(COALESCE(description, ''), $2)
		FROM communities WHERE did = $1`, did, query).Scan(&score)
	require.NoError(t, err)
	return score
}

func listPopularSum(t *testing.T, repo communities.Repository, sort string, limit, offset int) []*communities.Community {
	t.Helper()
	listed, err := repo.List(context.Background(), communities.ListCommunitiesRequest{Limit: limit, Offset: offset, Sort: sort})
	require.NoError(t, err)
	return listed
}

func searchPopularSum(t *testing.T, repo communities.Repository, query, sort string) []*communities.Community {
	t.Helper()
	found, _, err := repo.Search(context.Background(), communities.SearchCommunitiesRequest{Query: query, Sort: sort, Limit: 10})
	require.NoError(t, err)
	return found
}

func communityByName(rows []*communities.Community, name string) *communities.Community {
	for _, c := range rows {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// B1: a community with few native subscribers and many bridged ones outranks a
// community with more native subscribers but a smaller sum, under popular and
// under the empty-sort fallback, and still serves its native count.
func TestCommunityRepo_PopularSumListAcceptance(t *testing.T) {
	t.Parallel()

	for _, sort := range []string{"popular", ""} {
		t.Run("sort="+sort, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			repo := NewCommunityRepository(db, credentialciphertest.Fixed())
			seedPopularSumCommunities(t, db, repo, []popularSumCommunity{
				{name: "nativeheavy", nativeSubscribers: 10},
				{name: "bridgedheavy", nativeSubscribers: 2, bridgedSubscribers: 500},
			})

			listed := listPopularSum(t, repo, sort, 10, 0)
			assert.Equal(t, []string{"bridgedheavy", "nativeheavy"}, namesOf(listed),
				"popular must rank by native + bridged subscribers (502 > 10)")

			bridged := communityByName(listed, "bridgedheavy")
			require.NotNil(t, bridged)
			assert.Equal(t, 2, bridged.SubscriberCount, "SubscriberCount must stay the native Coves count")
		})
	}
}

// B2: equal subscriber sums built from different components, and equal
// bridged posts, fall through to id. The native-count order (5, 3, 0) and the
// visible Coves post order (5, 2, 0) are the reverse of insertion order, so a
// sort that still reads either first produces the wrong order. Offset pages
// must concatenate to the full order.
func TestCommunityRepo_PopularSumListTieFallsThroughToID(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	repo := NewCommunityRepository(db, credentialciphertest.Fixed())
	seeded := seedPopularSumCommunities(t, db, repo, []popularSumCommunity{
		{name: "tieallbridged", nativeSubscribers: 0, bridgedSubscribers: 5, bridgedPosts: intPtr(2)},
		{name: "tiemixed", nativeSubscribers: 3, bridgedSubscribers: 2, visiblePosts: 2, bridgedPosts: intPtr(2)},
		{name: "tieallnative", nativeSubscribers: 5, bridgedSubscribers: 0, visiblePosts: 5, bridgedPosts: intPtr(2)},
	})

	// Premise: insertion order is ascending id order.
	require.Less(t, seeded["tieallbridged"].ID, seeded["tiemixed"].ID)
	require.Less(t, seeded["tiemixed"].ID, seeded["tieallnative"].ID)
	expected := []string{"tieallbridged", "tiemixed", "tieallnative"}

	full := listPopularSum(t, repo, "popular", 10, 0)
	assert.Equal(t, expected, namesOf(full), "equal subscriber sums and equal bridged posts must fall through to ascending id")
	if assert.Len(t, full, 3) {
		assert.Equal(t, []int{seeded["tieallbridged"].ID, seeded["tiemixed"].ID, seeded["tieallnative"].ID},
			[]int{full[0].ID, full[1].ID, full[2].ID})
	}

	var limitOne []string
	for offset := 0; offset < 3; offset++ {
		limitOne = append(limitOne, namesOf(listPopularSum(t, repo, "popular", 1, offset))...)
	}
	assert.Equal(t, expected, limitOne, "limit 1 pages must concatenate to the full order")

	var limitTwo []string
	for offset := 0; offset < 3; offset += 2 {
		limitTwo = append(limitTwo, namesOf(listPopularSum(t, repo, "popular", 2, offset))...)
	}
	assert.Equal(t, expected, limitTwo, "limit 2 pages must concatenate to the full order")
}

// B3: the subscriber sum is computed as bigint, so a sum past the int4 range
// ranks correctly instead of failing.
func TestCommunityRepo_PopularSumOverflow(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		run  func(t *testing.T, repo communities.Repository) []*communities.Community
	}{
		{"List popular", func(t *testing.T, repo communities.Repository) []*communities.Community {
			return listPopularSum(t, repo, "popular", 10, 0)
		}},
		{"Search popular", func(t *testing.T, repo communities.Repository) []*communities.Community {
			return searchPopularSum(t, repo, "overflow", communities.SearchSortPopular)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			repo := NewCommunityRepository(db, credentialciphertest.Fixed())
			seedPopularSumCommunities(t, db, repo, []popularSumCommunity{
				{name: "overflowcap", nativeSubscribers: 2_147_000_000},
				{name: "overflowsum", nativeSubscribers: 2_100_000_000, bridgedSubscribers: 100_000_000},
			})

			assert.Equal(t, []string{"overflowsum", "overflowcap"}, namesOf(tc.run(t, repo)),
				"2,200,000,000 combined subscribers must rank above 2,147,000,000")
		})
	}
}

// B4a: inside one relevance tier the larger subscriber sum ranks first, even
// though the other match has higher similarity, more posts and more members.
func TestCommunityRepo_PopularSumSearchRelevanceSameTier(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	repo := NewCommunityRepository(db, credentialciphertest.Fixed())
	seeded := seedPopularSumCommunities(t, db, repo, []popularSumCommunity{
		{name: "chessclub", nativeSubscribers: 50, visiblePosts: 5, memberCount: 100},
		{name: "chessplayersunited", nativeSubscribers: 1, bridgedSubscribers: 100},
	})

	// Premise: similarity favors the lower-sum match, so only the sum puts the
	// other first.
	require.Greater(t,
		searchRelevanceScore(t, db, seeded["chessclub"].DID, "chess"),
		searchRelevanceScore(t, db, seeded["chessplayersunited"].DID, "chess"))

	found := searchPopularSum(t, repo, "chess", communities.SearchSortRelevance)
	assert.Equal(t, []string{"chessplayersunited", "chessclub"}, namesOf(found),
		"inside a tier, 101 combined subscribers must rank above 50")
	if united := communityByName(found, "chessplayersunited"); assert.NotNil(t, united) {
		assert.Equal(t, 1, united.SubscriberCount, "SubscriberCount must stay the native Coves count")
	}
}

// B4b: the relevance tier still outranks the subscriber sum, while popular
// ignores tiers and ranks by the sum.
func TestCommunityRepo_PopularSumSearchTierVersusPopular(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	repo := NewCommunityRepository(db, credentialciphertest.Fixed())
	seedPopularSumCommunities(t, db, repo, []popularSumCommunity{
		{name: "chess", nativeSubscribers: 10},
		{name: "boardgames", description: "we play chess here", nativeSubscribers: 2, bridgedSubscribers: 500},
	})

	relevance := searchPopularSum(t, repo, "chess", communities.SearchSortRelevance)
	assert.Equal(t, []string{"chess", "boardgames"}, namesOf(relevance),
		"an exact name match must outrank a description-only match with a larger sum")

	popular := searchPopularSum(t, repo, "chess", communities.SearchSortPopular)
	assert.Equal(t, []string{"boardgames", "chess"}, namesOf(popular),
		"popular must rank by native + bridged subscribers (502 > 10)")
	if boardgames := communityByName(popular, "boardgames"); assert.NotNil(t, boardgames) {
		assert.Equal(t, 2, boardgames.SubscriberCount, "SubscriberCount must stay the native Coves count")
	}
}

// B4c: equal subscriber sums and equal posts fall through to the later keys
// (similarity under relevance, member_count under popular), which favor
// chessclub. The native counts favor the other community, so a sort that still
// reads the native count first gets the order wrong.
func TestCommunityRepo_PopularSumSearchEqualSumsUseLaterKeys(t *testing.T) {
	t.Parallel()

	for _, sort := range []string{communities.SearchSortRelevance, communities.SearchSortPopular} {
		t.Run("sort="+sort, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			repo := NewCommunityRepository(db, credentialciphertest.Fixed())
			seeded := seedPopularSumCommunities(t, db, repo, []popularSumCommunity{
				{name: "chessclub", nativeSubscribers: 2, bridgedSubscribers: 8, memberCount: 50},
				{name: "chessclubhouses", nativeSubscribers: 10, memberCount: 5},
			})
			require.Greater(t,
				searchRelevanceScore(t, db, seeded["chessclub"].DID, "chess"),
				searchRelevanceScore(t, db, seeded["chessclubhouses"].DID, "chess"),
				"premise: similarity favors chessclub")

			found := searchPopularSum(t, repo, "chess", sort)
			assert.Equal(t, []string{"chessclub", "chessclubhouses"}, namesOf(found),
				"equal sums (10 = 10) and equal posts must fall through to the later keys")
			if club := communityByName(found, "chessclub"); assert.NotNil(t, club) {
				assert.Equal(t, 2, club.SubscriberCount, "SubscriberCount must stay the native Coves count")
			}
		})
	}
}

// B5: equal subscriber sums are broken by bridged posts alone; a NULL
// bridged_post_count counts as 0, and Coves-native visible posts do not enter
// the order. Visible posts and every other key (native count, similarity,
// member_count, id) favor the reverse order. chessking has one more combined
// subscriber than the tied three and no bridged posts, so it ranks first only
// while combined subscribers come before bridged posts.
func TestCommunityRepo_PopularSumPostsTieBreak(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		run  func(t *testing.T, repo communities.Repository) []*communities.Community
	}{
		{"List popular", func(t *testing.T, repo communities.Repository) []*communities.Community {
			return listPopularSum(t, repo, "popular", 10, 0)
		}},
		{"List empty sort", func(t *testing.T, repo communities.Repository) []*communities.Community {
			return listPopularSum(t, repo, "", 10, 0)
		}},
		{"Search popular", func(t *testing.T, repo communities.Repository) []*communities.Community {
			return searchPopularSum(t, repo, "chess", communities.SearchSortPopular)
		}},
		{"Search relevance", func(t *testing.T, repo communities.Repository) []*communities.Community {
			return searchPopularSum(t, repo, "chess", communities.SearchSortRelevance)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			repo := NewCommunityRepository(db, credentialciphertest.Fixed())
			// Created Y (chessly), X (chessmates), Z (chessgambitopening),
			// then chessking.
			seeded := seedPopularSumCommunities(t, db, repo, []popularSumCommunity{
				{name: "chessly", nativeSubscribers: 8, bridgedSubscribers: 2, visiblePosts: 6, memberCount: 30},
				{name: "chessmates", nativeSubscribers: 5, bridgedSubscribers: 5, visiblePosts: 3, bridgedPosts: intPtr(1), memberCount: 20},
				{name: "chessgambitopening", nativeSubscribers: 0, bridgedSubscribers: 10, bridgedPosts: intPtr(4), memberCount: 10},
				{name: "chessking", nativeSubscribers: 1, bridgedSubscribers: 10, memberCount: 1},
			})

			// Premises: chessly's visible posts are served in PostCount (and
			// would rank it first if they were a sort key), and similarity
			// opposes the expected order.
			ctx := context.Background()
			chessly, err := repo.GetByDID(ctx, seeded["chessly"].DID)
			require.NoError(t, err)
			require.Equal(t, 6, chessly.PostCount, "premise: chessly's visible posts are in PostCount")
			require.Greater(t,
				searchRelevanceScore(t, db, seeded["chessly"].DID, "chess"),
				searchRelevanceScore(t, db, seeded["chessmates"].DID, "chess"))
			require.Greater(t,
				searchRelevanceScore(t, db, seeded["chessmates"].DID, "chess"),
				searchRelevanceScore(t, db, seeded["chessgambitopening"].DID, "chess"))

			assert.Equal(t, []string{"chessking", "chessgambitopening", "chessmates", "chessly"}, namesOf(tc.run(t, repo)),
				"combined subscribers come first (11 > 10, despite 0 < 4 bridged posts); equal sums rank by bridged posts only (4 > 1 > NULL as 0)")
		})
	}
}
