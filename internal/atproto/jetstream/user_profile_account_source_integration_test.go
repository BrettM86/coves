//go:build integration

package jetstream

import (
	"context"
	"errors"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	covesoauth "Coves/internal/atproto/oauth"
	"Coves/internal/core/communities"
	"Coves/internal/core/users"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failFirstProfile struct {
	users.UserService
	failure error
}

func (s *failFirstProfile) UpdateProfile(ctx context.Context, did string, input users.UpdateProfileInput) (*users.User, error) {
	if s.failure != nil {
		err := s.failure
		s.failure = nil
		return nil, err
	}
	return s.UserService.UpdateProfile(ctx, did, input)
}

func TestFreshAccountProfilePromotion(t *testing.T) {
	for _, scenario := range []string{"unverified", "missing PDS", "document outage", "retry", "bridge origin", "handle collision", "handle collision retry"} {
		t.Run(scenario, func(t *testing.T) {
			collision := scenario == "handle collision" || scenario == "handle collision retry"
			db := testkit.DB(t)
			ctx := t.Context()
			repo := postgres.NewUserRepository(db)
			seed, err := repo.Create(ctx, &users.User{DID: debouncedUserDID, Handle: "prior.example.com", PDSURL: untrustedPDS, IndexSource: users.IndexSourceAuthorHydration})
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `UPDATE users SET updated_at=NOW()-INTERVAL '1 hour' WHERE did=$1`, seed.DID)
			require.NoError(t, err)
			fresh := &boundedDocument{independentDocument: freshBridgeAnswers(), t: t}
			event := originProfileEvent("update")
			event.TimeUS = time.Now().Add(-time.Minute).UnixMicro()
			switch scenario {
			case "unverified":
				fresh.identities[seed.DID].Handle = identity.InvalidHandle
			case "missing PDS":
				fresh.document.PDSURL = ""
			case "document outage":
				fresh.documentErr = context.DeadlineExceeded
			}
			plain := scenario == "unverified" || scenario == "missing PDS" || scenario == "document outage"
			if plain {
				event.Commit.Record = map[string]any{"displayName": "Bridge Name"}
			}
			if collision {
				_, err = repo.Create(ctx, &users.User{DID: fixtures.DID("previousholder"), Handle: bridgedHandle, PDSURL: trustedBridgePDS})
				require.NoError(t, err)
			}
			service := &failFirstProfile{UserService: users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))}
			consumer := NewUserEventConsumer(service, fresh, WithUserUncachedIdentityResolver(fresh), WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS})))
			if scenario == "document outage" {
				require.ErrorIs(t, consumer.HandleEvent(ctx, event), ErrUnresolvedReference)
				fresh.documentErr = nil
				fresh.reads = 0
			}
			if scenario == "retry" || scenario == "handle collision retry" {
				before, err := repo.GetByDID(ctx, seed.DID)
				require.NoError(t, err)
				failure := errors.New("profile write interrupted")
				service.failure = failure
				require.ErrorIs(t, consumer.HandleEvent(ctx, event), failure)
				promoted, err := repo.GetByDID(ctx, seed.DID)
				require.NoError(t, err)
				assert.Equal(t, users.IndexSourceAccount, promoted.IndexSource)
				assert.Equal(t, before.UpdatedAt, promoted.UpdatedAt)
				fresh.reads = 0 // redelivery has a new budget
			}
			assert.NoError(t, consumer.HandleEvent(ctx, event))
			got, err := repo.GetByDID(ctx, seed.DID)
			require.NoError(t, err)
			assert.Equal(t, users.IndexSourceAccount, got.IndexSource)
			assert.Equal(t, "Bridge Name", got.DisplayName)
			if scenario == "unverified" || scenario == "missing PDS" || collision {
				assert.Equal(t, seed.Handle, got.Handle)
				if scenario == "missing PDS" {
					assert.Equal(t, untrustedPDS, got.PDSURL)
				} else {
					assert.Equal(t, trustedBridgePDS, got.PDSURL)
				}
				assert.Empty(t, got.Origin)
			} else {
				assert.Equal(t, bridgedHandle, got.Handle)
				assert.Equal(t, trustedBridgePDS, got.PDSURL)
				if plain {
					assert.Empty(t, got.Origin)
				} else {
					assert.Equal(t, "lemmy.world", got.Origin)
				}
			}
		})
	}
}

func TestFreshAccountLoginRename(t *testing.T) {
	db := testkit.DB(t)
	ctx := t.Context()
	repo := postgres.NewUserRepository(db)
	prior, err := repo.Create(ctx, &users.User{DID: debouncedUserDID, Handle: "prior.example.com", PDSURL: untrustedPDS})
	require.NoError(t, err)
	store := covesoauth.NewPostgresOAuthStore(db, 0).(*covesoauth.PostgresOAuthStore)
	require.NoError(t, store.SaveSession(ctx, oauth.ClientSessionData{AccountDID: debouncedUserDID, SessionID: "prior", HostURL: untrustedPDS, AuthServerURL: untrustedPDS, Scopes: []string{"atproto"}}))
	_, err = store.UpdateHandleByDID(ctx, prior.DID, prior.Handle)
	require.NoError(t, err)
	fresh := freshBridgeAnswers()
	service := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh), users.WithSessionHandleUpdater(store))
	require.NoError(t, service.IndexAuthenticatedUser(ctx, prior.DID, prior.Handle, prior.PDSURL))
	consumer := NewUserEventConsumer(service, fresh, WithUserUncachedIdentityResolver(fresh), WithUserIdentityRefreshLock(&passThroughIdentityRefreshLock{}), WithSessionHandleUpdater(store))
	refresh, err := consumer.RefreshUserHandle(ctx, prior.DID)
	require.NoError(t, err)
	assert.False(t, refresh.Changed)
	var handle string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT handle FROM oauth_sessions WHERE did=$1 AND session_id='prior'`, prior.DID).Scan(&handle))
	assert.Equal(t, bridgedHandle, handle)
}

// A DID first indexed only as a post author has an author_hydration users
// row. Its own social.coves.actor.profile record arriving through the user
// consumer is the account's own record, so the row becomes an account row and
// the DID can no longer be indexed as a community. The promotion holds even
// when the profile event is older than the hydrated row and the recency guard
// skips the profile write; freshness still governs the profile fields.
func TestUserProfile_OwnProfileUpgradesHydratedAuthorToAccount(t *testing.T) {
	for _, tc := range []struct {
		name        string
		operation   string
		eventOffset time.Duration
		fresh       bool
	}{
		{name: "create", operation: "create", eventOffset: time.Minute, fresh: true},
		{name: "update", operation: "update", eventOffset: time.Minute, fresh: true},
		{name: "stale create", operation: "create", eventOffset: -time.Minute, fresh: false},
		{name: "stale update", operation: "update", eventOffset: -time.Minute, fresh: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			ctx := t.Context()
			label := testkit.UniqueIDWithPrefix(t, "hydprof")
			did := fixtures.DID(label)

			userRepository := postgres.NewUserRepository(db)
			resolver := &mockIdentityResolverForUser{}
			service := users.NewUserService(userRepository, resolver, untrustedPDS, nil, "")
			require.NoError(t, service.IndexHydratedAuthor(ctx, did, label+".test", untrustedPDS),
				"fixture: post author hydration indexes the DID")
			hydrated, err := userRepository.GetByDID(ctx, did)
			require.NoError(t, err)
			require.Equal(t, users.IndexSourceAuthorHydration, hydrated.IndexSource, "fixture: the row is a hydrated author")

			consumer := NewUserEventConsumer(service, resolver)
			require.NoError(t, consumer.HandleEvent(ctx, revCommitEvent(
				did, CovesProfileCollection, tc.operation, "self", "", "bafyreihydratedprofile",
				hydrated.UpdatedAt.Add(tc.eventOffset).UnixMicro(),
				map[string]interface{}{"$type": CovesProfileCollection, "displayName": "Hydrated Author"},
			)))

			upgraded, err := userRepository.GetByDID(ctx, did)
			require.NoError(t, err)
			if tc.fresh {
				require.Equal(t, "Hydrated Author", upgraded.DisplayName, "fixture: the profile record was applied")
			} else {
				assert.NotEqual(t, "Hydrated Author", upgraded.DisplayName,
					"an event older than the row does not overwrite the profile fields")
			}
			assert.Equal(t, users.IndexSourceAccount, upgraded.IndexSource,
				"the account's own profile record makes the row an account row")

			communityRepository := postgres.NewCommunityRepository(db, credentialciphertest.Fixed())
			_, err = communityRepository.Create(ctx, &communities.Community{
				DID:          did,
				Handle:       "!" + label + "@coves.local",
				Name:         label,
				OwnerDID:     did,
				CreatedByDID: did,
				HostedByDID:  fixtures.InstanceDID(),
				Visibility:   "public",
				CreatedAt:    time.Date(2026, time.November, 5, 12, 0, 0, 0, time.UTC),
				UpdatedAt:    time.Date(2026, time.November, 5, 12, 0, 0, 0, time.UTC),
			})
			assert.ErrorIs(t, err, communities.ErrDIDHasAccountActivity,
				"an account DID cannot be indexed as a community")
		})
	}
}
