//go:build integration

package fixtures

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

// ServerBan seeds an instance decision directly. Management and its audit
// history are exercised through the admin API in its own contract.
func ServerBan(t *testing.T, db *sql.DB, authority, kind, hostname string) func() {
	t.Helper()
	_, err := db.ExecContext(t.Context(), "INSERT INTO instance_server_bans (authority_did, kind, hostname) VALUES ($1,$2,$3)", authority, kind, hostname)
	require.NoError(t, err)
	return func() {
		t.Helper()
		_, err := db.ExecContext(context.WithoutCancel(t.Context()), "DELETE FROM instance_server_bans WHERE authority_did=$1 AND kind=$2 AND hostname=$3", authority, kind, hostname)
		require.NoError(t, err)
	}
}

// ServerBanAuthor gives a test actor a resolved PDS under the active rule.
func ServerBanAuthor(t *testing.T, db *sql.DB, did string) func() {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `WITH actor AS (
		INSERT INTO users(did,handle,pds_url,created_at) VALUES($1,$2,'https://PeopleAndPlanet.ID.:8443',now())
		ON CONFLICT(did) DO UPDATE SET pds_url=excluded.pds_url RETURNING did,handle,pds_url)
		INSERT INTO account_identities(did,handle,pds_url,paired) SELECT did,handle,pds_url,true FROM actor
		ON CONFLICT(did) DO UPDATE SET pds_url=excluded.pds_url,handle=excluded.handle,paired=true,version=DEFAULT`, did, "writer.example.org")
	require.NoError(t, err)
	return ServerBan(t, db, InstanceDID(), "pds", "peopleandplanet.id")
}
