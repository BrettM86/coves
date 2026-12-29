//go:build integration

package jetstream

import (
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEndpointDuringHandleBackoff(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	const did = debouncedUserDID
	fresh := &scriptedRefreshResolver{}
	fresh.set(false, nil, &identity.Identity{DID: did, Handle: bridgedHandle, PDSURL: trustedBridgePDS})
	service := users.NewUserService(postgres.NewUserRepository(db), fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
	require.NoError(t, service.IndexUser(ctx, did, "", ""))
	consumer := NewUserEventConsumer(service, fresh, WithUserUncachedIdentityResolver(fresh), WithUserIdentityRefreshLock(NewPostgresIdentityRefreshLock(db, IdentityRefreshLockWaitTimeout)), WithUserIdentityRefreshFailureTTL(time.Minute))
	check := func(endpoint string, paired bool) {
		t.Helper()
		var handle, pds string
		var proof bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT handle,pds_url,paired FROM account_identities WHERE did=$1`, did).Scan(&handle, &pds, &proof))
		assert.Equal(t, bridgedHandle, handle)
		assert.Equal(t, endpoint, pds)
		assert.Equal(t, paired, proof)
	}
	// Let the real verification deadline expire, not the parent transaction budget.
	fresh.set(true, nil, &identity.Identity{DID: did, Handle: bridgedHandle, PDSURL: trustedBridgePDS})
	require.ErrorIs(t, consumer.HandleEvent(ctx, debounceIdentityEvent()), ErrUnresolvedReference)
	check(trustedBridgePDS, true)
	for _, answer := range []*identity.Identity{nil, {DID: did, Handle: bridgedHandle}, {DID: "did:plc:other", Handle: bridgedHandle, PDSURL: untrustedPDS}} {
		fresh.set(false, nil, answer)
		require.Error(t, consumer.HandleEvent(ctx, debounceIdentityEvent()))
		check(trustedBridgePDS, true)
	}
	fresh.set(false, nil, &identity.Identity{DID: did, Handle: bridgedHandle, PDSURL: untrustedPDS})
	require.ErrorIs(t, consumer.HandleEvent(ctx, debounceIdentityEvent()), errRedriveDeferred)
	check(untrustedPDS, false)
}

// An unknown DID's profile commit indexes a users row only when its resolution
// names a trusted bridge PDS AND a verified handle under that bridge's domain.
// Every rejection is a policy outcome, not a malformed event: HandleEvent
// returns nil, so the connector writes no dead letter.
func TestUserProfile_UnknownBridgeProfileRequiresVerifiedOnDomainHandle(t *testing.T) {
	const (
		did       = "did:plc:bridgediscovery"
		bridgePDS = "https://tdpl.io"
	)
	for _, tc := range []struct {
		name       string
		resolved   *identity.Identity
		wantHandle string // empty: no users row
	}{
		{
			name:       "verified on-domain handle is indexed",
			resolved:   &identity.Identity{DID: did, Handle: "alice.tdpl.io", PDSURL: bridgePDS},
			wantHandle: "alice.tdpl.io",
		},
		{
			name:     "off-domain handle on the bridge PDS is not indexed",
			resolved: &identity.Identity{DID: did, Handle: "alice.evil.test", PDSURL: bridgePDS},
		},
		{
			name:     "unverified handle is not indexed",
			resolved: &identity.Identity{DID: did, Handle: identity.InvalidHandle, PDSURL: bridgePDS},
		},
		{
			name:     "resolution about another DID is not indexed",
			resolved: &identity.Identity{DID: "did:plc:bridgediscoveryother", Handle: "alice.tdpl.io", PDSURL: bridgePDS},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			ctx := t.Context()

			userRepository := postgres.NewUserRepository(db)
			resolver := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{did: tc.resolved}}
			service := users.NewUserService(userRepository, resolver, untrustedPDS, nil, "")
			consumer := NewUserEventConsumer(service, resolver,
				WithUserBridgeTrust(NewBridgeTrust([]string{bridgePDS})))

			require.NoError(t, consumer.HandleEvent(ctx, revCommitEvent(
				did, CovesProfileCollection, "create", "self", "", "bafyreibridgediscovery", time.Now().UnixMicro(),
				map[string]interface{}{"$type": CovesProfileCollection, "displayName": "Bridge Discovery"},
			)))

			stored, err := userRepository.GetByDID(ctx, did)
			if tc.wantHandle == "" {
				assert.ErrorIs(t, err, users.ErrUserNotFound, "no users row may be written")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantHandle, stored.Handle)
			assert.Equal(t, bridgePDS, stored.PDSURL)
		})
	}
}

// An #identity event for an indexed user writes the verified handle and PDS
// URL when either differs from the stored row; a resolution with no PDS URL
// writes only a changed handle, and a failed verification writes neither
// column.
func TestUserConsumer_IdentityEventRefreshesVerifiedPDSURL(t *testing.T) {
	const (
		did       = "did:plc:identitypdsrefresh"
		oldHandle = "alice.tdpl.io"
		oldPDS    = "https://pds-old.example"
		newPDS    = "https://pds-new.example"
	)
	for _, tc := range []struct {
		name       string
		answer     *identity.Identity
		wantHandle string
		wantPDS    string
		wantErr    bool
		// wantRowUntouched: users.updated_at must not move, because a later
		// profile commit is gated on it by the consumer's recency guard.
		wantRowUntouched bool
	}{
		{
			name:       "same handle and same PDS leaves the row untouched",
			answer:     &identity.Identity{DID: did, Handle: oldHandle, PDSURL: oldPDS},
			wantHandle: oldHandle, wantPDS: oldPDS, wantRowUntouched: true,
		},
		{
			name:       "same handle and new PDS updates the PDS only",
			answer:     &identity.Identity{DID: did, Handle: oldHandle, PDSURL: newPDS},
			wantHandle: oldHandle, wantPDS: newPDS,
		},
		{
			name:       "new handle and new PDS updates both",
			answer:     &identity.Identity{DID: did, Handle: "alice2.tdpl.io", PDSURL: newPDS},
			wantHandle: "alice2.tdpl.io", wantPDS: newPDS,
		},
		{
			// A DID document without a PDS service entry: the users.pds_url
			// CHECK forbids an empty value, so only the handle is written.
			name:       "new handle and no PDS updates the handle and keeps the stored PDS",
			answer:     &identity.Identity{DID: did, Handle: "alice2.tdpl.io", PDSURL: ""},
			wantHandle: "alice2.tdpl.io", wantPDS: oldPDS,
		},
		{
			name:       "same handle and no PDS leaves the row untouched",
			answer:     &identity.Identity{DID: did, Handle: oldHandle, PDSURL: ""},
			wantHandle: oldHandle, wantPDS: oldPDS, wantRowUntouched: true,
		},
		{
			name:       "failed verification updates the endpoint only",
			answer:     &identity.Identity{DID: did, Handle: identity.InvalidHandle, PDSURL: newPDS},
			wantHandle: oldHandle, wantPDS: newPDS, wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			ctx := t.Context()
			insertBridgedUserOnPDS(t, db, did, oldHandle, oldPDS)
			var updatedAtBefore time.Time
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT updated_at FROM users WHERE did = $1`, did).Scan(&updatedAtBefore))

			userRepository := postgres.NewUserRepository(db)
			cachingResolver := &mockIdentityResolverForUser{}
			uncachedResolver := &scriptedRefreshResolver{}
			uncachedResolver.set(false, nil, tc.answer)
			service := users.NewUserService(userRepository, cachingResolver, untrustedPDS, nil, "")
			consumer := NewUserEventConsumer(service, cachingResolver,
				WithUserUncachedIdentityResolver(uncachedResolver),
				WithUserIdentityRefreshLock(NewPostgresIdentityRefreshLock(db, 5*time.Second)))

			err := consumer.HandleEvent(ctx, &JetstreamEvent{
				Kind:     "identity",
				Did:      did,
				Identity: &IdentityEvent{Did: did, Handle: tc.answer.Handle},
			})
			if tc.wantErr {
				require.Error(t, err, "an unverified identity cannot be refreshed")
			} else {
				require.NoError(t, err)
			}

			stored, err := userRepository.GetByDID(ctx, did)
			require.NoError(t, err)
			assert.Equal(t, tc.wantHandle, stored.Handle)
			assert.Equal(t, tc.wantPDS, stored.PDSURL)
			if tc.wantRowUntouched {
				var updatedAtAfter time.Time
				require.NoError(t, db.QueryRowContext(ctx,
					`SELECT updated_at FROM users WHERE did = $1`, did).Scan(&updatedAtAfter))
				assert.Equal(t, updatedAtBefore, updatedAtAfter,
					"a no-op identity refresh must not bump users.updated_at")
			}
		})
	}
}
