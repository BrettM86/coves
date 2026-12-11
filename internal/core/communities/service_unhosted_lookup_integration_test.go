//go:build integration

package communities_test

import (
	"context"
	"database/sql"
	"testing"

	"Coves/internal/core/communities"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedLocalCommunityRow inserts a native community row directly. origin is
// stored NULL when empty, as on rows indexed before the origin column existed.
func seedLocalCommunityRow(t *testing.T, db *sql.DB, did, handle, name, origin string) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO communities (did, handle, name, origin, owner_did, created_by_did, hosted_by_did, pds_url,
		                         pds_refresh_token_encrypted, created_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), $1, 'did:plc:unhostedlookupcreator', $5, 'https://pds.example',
		        '\x0102030405'::bytea, now())`,
		did, handle, name, origin, instanceDID)
	require.NoError(t, err, "seeding community %s", handle)
}

func markCommunityUnhosted(t *testing.T, db *sql.DB, did string) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `UPDATE communities SET unhosted_at = now() WHERE did = $1`, did)
	require.NoError(t, err, "marking %s unhosted", did)
}

// An unhosted local community no longer resolves by its scoped name, but its
// DID still resolves: posts, subscriptions and moderation keep addressing it.
func TestService_ResolveCommunityIdentifierForAnUnhostedCommunity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testkit.DB(t)
	repo := postgres.NewCommunityRepository(db, credentialciphertest.Fixed())
	service := communities.NewCommunityService(repo, "https://pds.example", instanceDID, instanceDomain,
		communities.NewPDSAccountProvisioner(instanceDomain, "https://pds.example", communities.PrivateHostOptions(true)...),
		nil, nil, nil, communities.PrivateHostOptions(true)...)

	name := testkit.UniqueIDWithPrefix(t, "uhres")
	did := "did:plc:" + name
	seedLocalCommunityRow(t, db, did, name+"."+instanceDomain, name, instanceDomain)
	scoped := "!" + name + "@" + instanceDomain

	resolved, err := service.ResolveCommunityIdentifier(ctx, scoped)
	require.NoError(t, err, "precondition: a hosted community resolves by its scoped name")
	require.Equal(t, did, resolved)

	markCommunityUnhosted(t, db, did)

	_, err = service.ResolveCommunityIdentifier(ctx, scoped)
	assert.ErrorIs(t, err, communities.ErrCommunityNotFound,
		"an unhosted community must not resolve by its scoped name")

	resolved, err = service.ResolveCommunityIdentifier(ctx, did)
	require.NoError(t, err, "an unhosted community still resolves by its DID")
	assert.Equal(t, did, resolved)
}

// An unhosted community still holds its name: community creation and the
// sign-up name check must not offer it to anyone else.
func TestLocalNameTakenCountsUnhostedCommunities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testkit.DB(t)
	repo := postgres.NewCommunityRepository(db, credentialciphertest.Fixed())

	testCases := []struct {
		label    string
		prefix   string
		handle   func(name string) string
		origin   string
		expected bool
	}{
		{
			label:    "name and origin with a bare handle",
			prefix:   "uhbare",
			handle:   func(name string) string { return name + "." + instanceDomain },
			origin:   instanceDomain,
			expected: true,
		},
		{
			label:    "legacy c- handle with no origin",
			prefix:   "uhleg",
			handle:   func(name string) string { return "c-" + name + "." + instanceDomain },
			origin:   "",
			expected: true,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.label, func(t *testing.T) {
			name := testkit.UniqueIDWithPrefix(t, testCase.prefix)
			did := "did:plc:" + name
			seedLocalCommunityRow(t, db, did, testCase.handle(name), name, testCase.origin)
			markCommunityUnhosted(t, db, did)

			taken, err := communities.LocalNameTaken(ctx, repo, name, instanceDomain)
			require.NoError(t, err)
			assert.Equal(t, testCase.expected, taken, "an unhosted community's name stays taken")
		})
	}
}
