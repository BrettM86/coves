//go:build integration

package postgres_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"Coves/internal/core/posts"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// declareAggregator gives did an aggregators row: the one fact that makes an
// account an aggregator.
func declareAggregator(t *testing.T, db *sql.DB, did string) {
	t.Helper()
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO aggregators (did, display_name, record_uri, record_cid) VALUES ($1, $2, $3, $4)`,
		did, "Badge aggregator", "at://"+did+"/social.coves.aggregator.service/self", "bafyreibadgeaggregator")
	require.NoError(t, err, "declare aggregator")
}

// TestPostAuthorView_AggregatorFlag covers registered aggregators and bridged
// bots, which share a display badge but not aggregator service registration.
func TestPostAuthorView_AggregatorFlag(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()
	testID := testkit.UniqueID(t)

	communityDID, err := fixtures.Community(ctx, db, "aggbadge-"+testID, fmt.Sprintf("owner-%s.test", testID))
	require.NoError(t, err)

	aggregatorDID := "did:plc:aggbadge" + testID
	plainDID := "did:plc:plainbadge" + testID
	botDID := "did:plc:botbadge" + testID
	aggregatorPostURI := fixtures.Post(t, db, communityDID, aggregatorDID, "Aggregator post", 1, time.Now().Add(-time.Hour))
	plainPostURI := fixtures.Post(t, db, communityDID, plainDID, "Plain post", 1, time.Now().Add(-2*time.Hour))
	botPostURI := fixtures.Post(t, db, communityDID, botDID, "Bridged bot post", 1, time.Now().Add(-3*time.Hour))
	declareAggregator(t, db, aggregatorDID)
	_, err = db.ExecContext(ctx,
		`UPDATE users SET origin = 'lemmy.world', origin_username = 'BadgeBot', origin_bot = true WHERE did = $1`, botDID)
	require.NoError(t, err)
	var registered bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aggregators WHERE did = $1)`, botDID).Scan(&registered))
	require.False(t, registered, "a bridged bot must not need aggregator registration for its badge")

	postRepo := postgres.NewPostRepository(db)

	t.Run("GetViewsByURIs", func(t *testing.T) {
		views, err := postRepo.GetViewsByURIs(ctx, []string{aggregatorPostURI, plainPostURI, botPostURI}, "")
		require.NoError(t, err)
		require.Contains(t, views, aggregatorPostURI)
		require.Contains(t, views, plainPostURI)
		require.Contains(t, views, botPostURI)
		require.NotNil(t, views[aggregatorPostURI].Author)
		require.NotNil(t, views[plainPostURI].Author)
		require.NotNil(t, views[botPostURI].Author)
		assert.True(t, views[aggregatorPostURI].Author.Aggregator, "aggregator author must be flagged")
		assert.False(t, views[plainPostURI].Author.Aggregator, "plain author must not be flagged")
		assert.True(t, views[botPostURI].Author.Aggregator, "bridged bot author must be flagged without aggregator registration")
	})

	t.Run("SearchActors bridged bot", func(t *testing.T) {
		rows, _, err := postgres.NewUserSearchRepository(db, "badge-test-cursor-secret").SearchActors(ctx,
			users.ActorSearchQuery{Query: "badgebot", Limit: 10})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, botDID, rows[0].DID)
		assert.True(t, rows[0].Aggregator, "people search must flag a bridged bot without aggregator registration")
	})

	t.Run("GetByAuthor", func(t *testing.T) {
		views, _, err := postRepo.GetByAuthor(ctx, posts.GetAuthorPostsRequest{ActorDID: aggregatorDID, Limit: 10})
		require.NoError(t, err)
		require.Len(t, views, 1)
		require.NotNil(t, views[0].Author)
		assert.True(t, views[0].Author.Aggregator)
	})

	t.Run("VisibleHeaderView", func(t *testing.T) {
		view, err := postRepo.VisibleHeaderView(ctx, aggregatorPostURI, "")
		require.NoError(t, err)
		require.NotNil(t, view)
		require.NotNil(t, view.Author)
		assert.True(t, view.Author.Aggregator)
	})
}

// TestUserRepo_AggregatorFlag: user reads set Aggregator exactly when the
// DID has an aggregators row.
func TestUserRepo_AggregatorFlag(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()
	testID := testkit.UniqueID(t)

	aggregatorDID := "did:plc:aggusr" + testID
	plainDID := "did:plc:plainusr" + testID
	_, err := db.ExecContext(ctx,
		`INSERT INTO users (did, handle, pds_url, created_at) VALUES ($1, $2, $4, NOW()), ($3, $5, $4, NOW())`,
		aggregatorDID, "agg"+testID+".test", plainDID, testkit.Endpoints().PDS.BaseURL, "plain"+testID+".test")
	require.NoError(t, err)
	declareAggregator(t, db, aggregatorDID)

	userRepo := postgres.NewUserRepository(db)

	t.Run("GetByDIDs", func(t *testing.T) {
		got, err := userRepo.GetByDIDs(ctx, []string{aggregatorDID, plainDID})
		require.NoError(t, err)
		require.Contains(t, got, aggregatorDID)
		require.Contains(t, got, plainDID)
		assert.True(t, got[aggregatorDID].Aggregator, "aggregator user must be flagged")
		assert.False(t, got[plainDID].Aggregator, "plain user must not be flagged")
	})

	t.Run("GetByDID aggregator", func(t *testing.T) {
		got, err := userRepo.GetByDID(ctx, aggregatorDID)
		require.NoError(t, err)
		assert.True(t, got.Aggregator)
	})

	t.Run("GetByDID plain", func(t *testing.T) {
		got, err := userRepo.GetByDID(ctx, plainDID)
		require.NoError(t, err)
		assert.False(t, got.Aggregator)
	})
}
