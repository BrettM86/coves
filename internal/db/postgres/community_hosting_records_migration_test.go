//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Migration 120 creates community_hosting_records and seeds it with one row per
// community this instance holds credentials for: those are the communities it
// hosts, whose hosting records the server repo publishes. A native community
// without credentials and a bridged community get no row, and no communities
// row is changed.
func TestMigration120SeedsHostingRecordsForCredentialedCommunities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testkit.DB(t)
	require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")
	require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "124 (users search indexes) must be rolled back first")

	require.EqualValues(t, 123, testkit.MigrateDownOne(t, db, 123), "123 (comments search_vector index) must be rolled back first")
	require.EqualValues(t, 122, testkit.MigrateDownOne(t, db, 122), "122 (comments search_vector) must be rolled back first")
	require.EqualValues(t, 121, testkit.MigrateDownOne(t, db, 121), "121 (communities unhosted_at) must be rolled back first")
	require.EqualValues(t, 120, testkit.MigrateDownOne(t, db, 120),
		"120 (community hosting records) must be rolled back to seed rows at version 119")

	const (
		credentialedDID = "did:plc:migration120credentialed"
		nativeDID       = "did:plc:migration120native"
		bridgedDID      = "did:plc:migration120bridged"
	)
	_, err := db.ExecContext(ctx, `
		INSERT INTO communities (did, handle, name, owner_did, created_by_did, hosted_by_did, pds_url,
		                         pds_refresh_token_encrypted, created_at)
		VALUES ($1, 'c-m120hosted.coves.social', 'm120hosted', $1, 'did:plc:migration120creator',
		        'did:web:coves.social', 'https://pds.coves.social', '\x0102030405'::bytea, now())`,
		credentialedDID)
	require.NoError(t, err, "seeding the credentialed community")
	_, err = db.ExecContext(ctx, `
		INSERT INTO communities (did, handle, name, owner_did, created_by_did, hosted_by_did, pds_url, created_at)
		VALUES ($1, 'c-m120native.coves.social', 'm120native', $1, 'did:plc:migration120creator',
		        'did:web:coves.social', 'https://pds.coves.social', now())`,
		nativeDID)
	require.NoError(t, err, "seeding the native community without credentials")
	_, err = db.ExecContext(ctx, `
		INSERT INTO communities (did, handle, name, owner_did, created_by_did, hosted_by_did, pds_url, created_at)
		VALUES ($1, 'm120bridged.lemmy-world.tdpl.io', 'm120bridged', $1, 'did:plc:migration120creator',
		        'did:web:tdpl.io', 'https://pds.tdpl.io', now())`,
		bridgedDID)
	require.NoError(t, err, "seeding the bridged community")

	snapshot := func() map[string]string {
		t.Helper()
		rows, err := db.QueryContext(ctx, `
			SELECT did, (to_jsonb(c) - 'unhosted_at' - 'bridged_subscriber_count' - 'bridged_post_count' - 'bridged_comment_count' - 'bridged_active_users_month' - 'bridged_stats_as_of')::text FROM communities c WHERE did = ANY($1::text[])`,
			"{"+credentialedDID+","+nativeDID+","+bridgedDID+"}")
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		out := map[string]string{}
		for rows.Next() {
			var did, row string
			require.NoError(t, rows.Scan(&did, &row))
			out[did] = row
		}
		require.NoError(t, rows.Err())
		return out
	}
	before := snapshot()
	require.Len(t, before, 3)

	testkit.MigrateUp(t, db)

	rows, err := db.QueryContext(ctx, `
		SELECT host_did, community_did FROM community_hosting_records ORDER BY host_did, community_did`)
	require.NoError(t, err, "query community_hosting_records")
	defer func() { _ = rows.Close() }()
	var got [][2]string
	for rows.Next() {
		var host, community string
		require.NoError(t, rows.Scan(&host, &community))
		got = append(got, [2]string{host, community})
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, [][2]string{{"did:web:coves.social", "did:plc:migration120credentialed"}}, got,
		"only the credentialed community gets a hosting row")

	assert.Equal(t, before, snapshot(), "120 changes no column of any communities row")
}
