//go:build integration

package postgres_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// UnhostedCommunityDIDs lists exactly the communities whose unhosted_at is set,
// credentialed or not. Unhosting does not touch the credential-based hosted
// scope: a credentialed unhosted community is still in HostedCommunityDIDs and
// IsHostedCommunity still answers true for it. IsCommunityUnhosted answers
// per DID, false for an unknown DID.
func TestHostedCommunityQuery_UnhostedCommunityDIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testkit.DB(t)

	unhostedCredentialedDID := "did:plc:" + testkit.UniqueIDWithPrefix(t, "uhc")
	hostedCredentialedDID := "did:plc:" + testkit.UniqueIDWithPrefix(t, "hc")
	unhostedPlainDID := "did:plc:" + testkit.UniqueIDWithPrefix(t, "uhn")

	seedHostedQueryCommunity(t, db, unhostedCredentialedDID, true)
	seedHostedQueryCommunity(t, db, hostedCredentialedDID, true)
	seedHostedQueryCommunity(t, db, unhostedPlainDID, false)
	for _, did := range []string{unhostedCredentialedDID, unhostedPlainDID} {
		_, err := db.ExecContext(ctx, `UPDATE communities SET unhosted_at = now() WHERE did = $1`, did)
		require.NoError(t, err, "marking %s unhosted", did)
	}

	query := postgres.NewHostedCommunityQuery(db)
	ours := []string{unhostedCredentialedDID, hostedCredentialedDID, unhostedPlainDID}

	unhosted, err := query.UnhostedCommunityDIDs(ctx)
	require.NoError(t, err)
	gotUnhosted := filterDIDs(unhosted, ours)
	assert.ElementsMatch(t, []string{unhostedCredentialedDID, unhostedPlainDID}, gotUnhosted,
		"UnhostedCommunityDIDs returns exactly the communities whose unhosted_at is set")

	hosted, err := query.HostedCommunityDIDs(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{unhostedCredentialedDID, hostedCredentialedDID}, filterDIDs(hosted, ours),
		"unhosting does not remove a credentialed community from HostedCommunityDIDs")

	isHosted, err := query.IsHostedCommunity(ctx, unhostedCredentialedDID)
	require.NoError(t, err)
	assert.True(t, isHosted, "IsHostedCommunity stays true for a credentialed unhosted community")

	for did, want := range map[string]bool{
		unhostedCredentialedDID:                           true,
		unhostedPlainDID:                                  true,
		hostedCredentialedDID:                             false,
		"did:plc:" + testkit.UniqueIDWithPrefix(t, "unk"): false,
	} {
		unhosted, err := query.IsCommunityUnhosted(ctx, did)
		require.NoError(t, err)
		assert.Equal(t, want, unhosted, "IsCommunityUnhosted(%s)", did)
	}
}

func seedHostedQueryCommunity(t *testing.T, db *sql.DB, did string, credentialed bool) {
	t.Helper()
	name := did[len("did:plc:"):]
	var token any
	if credentialed {
		token = []byte{1, 2, 3, 4, 5}
	}
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO communities (did, handle, name, owner_did, created_by_did, hosted_by_did, pds_url,
		                         pds_refresh_token_encrypted, created_at)
		VALUES ($1, $2, $3, $1, 'did:plc:unhostedcreator', 'did:web:coves.social', 'https://pds.coves.social', $4, now())`,
		did, name+".coves.social", name, token)
	require.NoError(t, err, "seeding community %s", did)
}

func filterDIDs(dids, keep []string) []string {
	out := []string{}
	for _, did := range dids {
		if slices.Contains(keep, did) {
			out = append(out, did)
		}
	}
	return out
}
