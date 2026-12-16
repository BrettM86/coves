//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"Coves/internal/core/communities"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Migration 121 adds communities.unhosted_at with no backfill: every community
// that existed before it — credentialed native, credential-less native and
// bridged alike — stays hosted (NULL) and stays listed.
func TestMigration121LeavesExistingCommunitiesHosted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testkit.DB(t)
	require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")
	require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "124 (users search indexes) must be rolled back first")

	require.EqualValues(t, 123, testkit.MigrateDownOne(t, db, 123), "123 (comments search_vector index) must be rolled back first")
	require.EqualValues(t, 122, testkit.MigrateDownOne(t, db, 122), "122 (comments search_vector) must be rolled back first")
	require.EqualValues(t, 121, testkit.MigrateDownOne(t, db, 121),
		"121 (communities unhosted_at) must be rolled back to seed rows at version 120")

	credentialedName := testkit.UniqueIDWithPrefix(t, "m121c")
	nativeName := testkit.UniqueIDWithPrefix(t, "m121n")
	bridgedName := testkit.UniqueIDWithPrefix(t, "m121b")
	credentialedDID := "did:plc:" + credentialedName
	nativeDID := "did:plc:" + nativeName
	bridgedDID := "did:plc:" + bridgedName

	_, err := db.ExecContext(ctx, `
		INSERT INTO communities (did, handle, name, owner_did, created_by_did, hosted_by_did, pds_url,
		                         pds_refresh_token_encrypted, created_at)
		VALUES ($1, $2, $3, $1, 'did:plc:migration121creator',
		        'did:web:coves.social', 'https://pds.coves.social', '\x0102030405'::bytea, now())`,
		credentialedDID, credentialedName+".coves.social", credentialedName)
	require.NoError(t, err, "seeding the credentialed native community")
	_, err = db.ExecContext(ctx, `
		INSERT INTO communities (did, handle, name, owner_did, created_by_did, hosted_by_did, pds_url, created_at)
		VALUES ($1, $2, $3, $1, 'did:plc:migration121creator',
		        'did:web:coves.social', 'https://pds.coves.social', now())`,
		nativeDID, nativeName+".coves.social", nativeName)
	require.NoError(t, err, "seeding the native community without credentials")
	_, err = db.ExecContext(ctx, `
		INSERT INTO communities (did, handle, name, owner_did, created_by_did, hosted_by_did, pds_url, created_at)
		VALUES ($1, $2, $3, $1, 'did:plc:migration121creator',
		        'did:web:tdpl.io', 'https://pds.tdpl.io', now())`,
		bridgedDID, bridgedName+".lemmy-world.tdpl.io", bridgedName)
	require.NoError(t, err, "seeding the bridged community")

	testkit.MigrateUp(t, db)

	rows, err := db.QueryContext(ctx, `
		SELECT did, unhosted_at IS NULL FROM communities WHERE did = ANY($1::text[]) ORDER BY did`,
		"{"+credentialedDID+","+nativeDID+","+bridgedDID+"}")
	require.NoError(t, err, "reading unhosted_at after 121")
	defer func() { _ = rows.Close() }()
	got := map[string]bool{}
	for rows.Next() {
		var did string
		var hosted bool
		require.NoError(t, rows.Scan(&did, &hosted))
		got[did] = hosted
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]bool{credentialedDID: true, nativeDID: true, bridgedDID: true}, got,
		"121 leaves unhosted_at NULL on every existing community")

	repo := postgres.NewCommunityRepository(db, credentialciphertest.Fixed())
	listed, err := repo.List(ctx, communities.ListCommunitiesRequest{Sort: "new", Limit: 100})
	require.NoError(t, err, "listing communities after 121")
	listedDIDs := map[string]bool{}
	for _, community := range listed {
		listedDIDs[community.DID] = true
	}
	for _, did := range []string{credentialedDID, nativeDID, bridgedDID} {
		assert.True(t, listedDIDs[did], "%s must still be listed after 121", did)
	}
}
