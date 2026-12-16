//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"

	"Coves/internal/core/communities"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCommunityRepo_BridgedStatsReadPaths pins the column/Scan alignment of
// every community read path for the five bridged-stats columns. The writes are
// the consumer's (its tests own SetBridgedStats/ClearBridgedStats); here the
// columns are set with plain SQL so the read side is tested on its own.
//
// One community carries stats (with comments deliberately NULL); the other
// never received any, so it must read back with BridgedStatsAsOf nil and a zero
// subscriber count. Both share an origin so GetByNameAndOrigin reaches them, and
// a common name fragment so one Search returns both.
func TestCommunityRepo_BridgedStatsReadPaths(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()
	repo := NewCommunityRepository(db, credentialciphertest.Fixed())

	createdAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	withStats := seedListableCommunity(t, db, repo, "bridgedstatsyes", "public", 0, 0, createdAt)
	withoutStats := seedListableCommunity(t, db, repo, "bridgedstatsno", "public", 0, 0, createdAt)

	_, err := db.ExecContext(ctx,
		`UPDATE communities SET origin = 'lemmy.world' WHERE did IN ($1, $2)`,
		withStats.DID, withoutStats.DID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		UPDATE communities SET
			bridged_subscriber_count = 4321,
			bridged_post_count = 7,
			bridged_comment_count = NULL,
			bridged_active_users_month = 9,
			bridged_stats_as_of = '2026-12-01T12:00:00Z'
		WHERE did = $1`, withStats.DID)
	require.NoError(t, err)

	wantAsOf := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	byDID := func(rows []*communities.Community, did string) *communities.Community {
		for _, c := range rows {
			if c.DID == did {
				return c
			}
		}
		return nil
	}

	readPaths := []struct {
		name string
		read func(t *testing.T, did string) *communities.Community
	}{
		{"GetByDID", func(t *testing.T, did string) *communities.Community {
			c, err := repo.GetByDID(ctx, did)
			require.NoError(t, err)
			return c
		}},
		{"GetByHandle", func(t *testing.T, did string) *communities.Community {
			handle := map[string]string{withStats.DID: withStats.Handle, withoutStats.DID: withoutStats.Handle}[did]
			c, err := repo.GetByHandle(ctx, handle)
			require.NoError(t, err)
			return c
		}},
		{"GetByNameAndOrigin", func(t *testing.T, did string) *communities.Community {
			name := map[string]string{withStats.DID: withStats.Name, withoutStats.DID: withoutStats.Name}[did]
			c, err := repo.GetByNameAndOrigin(ctx, name, "lemmy.world")
			require.NoError(t, err)
			return c
		}},
		{"List", func(t *testing.T, did string) *communities.Community {
			rows, err := repo.List(ctx, communities.ListCommunitiesRequest{Sort: "new", Limit: 100})
			require.NoError(t, err)
			return byDID(rows, did)
		}},
		{"Search", func(t *testing.T, did string) *communities.Community {
			rows, _, err := repo.Search(ctx, communities.SearchCommunitiesRequest{Query: "bridgedstats", Limit: 10})
			require.NoError(t, err)
			return byDID(rows, did)
		}},
	}

	for _, path := range readPaths {
		t.Run(path.name, func(t *testing.T) {
			got := path.read(t, withStats.DID)
			require.NotNil(t, got, "community with stats not returned")
			assert.Equal(t, 4321, got.BridgedSubscriberCount)
			require.NotNil(t, got.BridgedPostCount)
			assert.Equal(t, 7, *got.BridgedPostCount)
			assert.Nil(t, got.BridgedCommentCount, "NULL comment count must read back as nil")
			require.NotNil(t, got.BridgedActiveUsersMonth)
			assert.Equal(t, 9, *got.BridgedActiveUsersMonth)
			require.NotNil(t, got.BridgedStatsAsOf)
			assert.True(t, wantAsOf.Equal(*got.BridgedStatsAsOf), "asOf: got %v, want %v", *got.BridgedStatsAsOf, wantAsOf)

			plain := path.read(t, withoutStats.DID)
			require.NotNil(t, plain, "community without stats not returned")
			assert.Nil(t, plain.BridgedStatsAsOf)
			assert.Equal(t, 0, plain.BridgedSubscriberCount)
			assert.Nil(t, plain.BridgedPostCount)
			assert.Nil(t, plain.BridgedCommentCount)
			assert.Nil(t, plain.BridgedActiveUsersMonth)
		})
	}
}
