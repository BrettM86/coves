//go:build integration

package communities_test

import (
	"context"
	"testing"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/communities"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"
)

func TestServerBanStopsSubscriptionBeforeWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testkit.DB(t)
	community, err := fixtures.Community(ctx, db, "subtest", "subowner")
	require.NoError(t, err)
	repo := postgres.NewCommunityRepository(db, credentialciphertest.Fixed(), postgres.WithAccountRestrictionAuthority(fixtures.InstanceDID()))
	client := &fakeUserPDS{t: t, did: subscriberDID}
	service := communities.NewCommunityServiceWithPDSFactory(repo, "http://pds.invalid", fixtures.InstanceDID(), instanceDomain, nil,
		func(context.Context, *oauth.ClientSessionData) (pds.Client, error) { return client, nil }, nil, nil, communities.PrivateHostOptions(true)...)
	lift := fixtures.ServerBanAuthor(t, db, subscriberDID)
	_, err = service.SubscribeToCommunity(ctx, userSession(t), community, 3, nil)
	require.ErrorIs(t, err, communities.ErrUnauthorized)
	assert.Empty(t, client.createAttempts)
	assert.Empty(t, client.putAttempts)
	lift()
	_, err = service.SubscribeToCommunity(ctx, userSession(t), community, 3, nil)
	require.NoError(t, err)
	require.Len(t, client.created, 1)
	fixtures.ServerBanAuthor(t, db, subscriberDID)
	_, err = service.SubscribeToCommunity(ctx, userSession(t), community, 5, nil)
	require.ErrorIs(t, err, communities.ErrUnauthorized)
	assert.Len(t, client.createAttempts, 1)
	assert.Empty(t, client.putAttempts)
}
