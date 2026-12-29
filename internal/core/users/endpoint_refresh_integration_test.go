//go:build integration

package users_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/identity"
	"Coves/internal/atproto/jetstream"
	covesoauth "Coves/internal/atproto/oauth"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"
)

const (
	formerEndpoint = "https://bridge.test"
	movedEndpoint  = "https://new.example.test/path"
	formerHandle   = "former.bridge.test"
	movedHandle    = "moved.example.test"
)

func endpointConsumer(db *sql.DB, fresh identity.UncachedResolver, options ...jetstream.ConsumerOption) *jetstream.UserEventConsumer {
	_, cache := newUserServiceOn(db)
	service := users.NewUserService(postgres.NewUserRepository(db), cache, "", nil, "", users.WithUncachedIdentityResolver(fresh))
	return jetstream.NewUserEventConsumer(service, cache, append([]jetstream.ConsumerOption{
		jetstream.WithUserUncachedIdentityResolver(fresh),
		jetstream.WithUserIdentityRefreshLock(jetstream.NewPostgresIdentityRefreshLock(db, jetstream.IdentityRefreshLockWaitTimeout)),
	}, options...)...)
}

func endpointOnly(t *testing.T, db *sql.DB, want string) int64 {
	t.Helper()
	var endpoint, handle string
	var paired bool
	var version int64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT pds_url,handle,paired,version FROM account_identities WHERE did=$1`, ownerDID).Scan(&endpoint, &handle, &paired, &version), "missing endpoint-only identity")
	require.Equal(t, want, endpoint)
	require.Empty(t, handle)
	require.False(t, paired)
	require.False(t, userRowExists(t, db, ownerDID))
	return version
}

func seedEndpoint(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var version int64
	require.NoError(t, db.QueryRowContext(t.Context(), `INSERT INTO account_identities(did,handle,pds_url) VALUES($1,'',$2) RETURNING version`, ownerDID, formerEndpoint).Scan(&version))
	return version
}

func TestEndpointMoveRecovery(t *testing.T) {
	for _, scenario := range []string{"timeout", "invalid", "collision"} {
		t.Run(scenario, func(t *testing.T) {
			r := newRefreshRace(t, nil)
			db, ctx := r.observer, r.ctx
			repo := postgres.NewUserRepository(db)
			fresh := ownerResolver(ownerDID, formerHandle, formerEndpoint)
			service := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
			require.NoError(t, service.IndexUser(ctx, ownerDID, "", ""))
			original := ownerVersion(t, db, ownerDID, formerHandle, formerEndpoint, true)
			store := covesoauth.NewPostgresOAuthStore(db, 0).(*covesoauth.PostgresOAuthStore)
			require.NoError(t, store.SaveSession(ctx, oauth.ClientSessionData{AccountDID: ownerDID, SessionID: "active", HostURL: formerEndpoint, AuthServerURL: formerEndpoint, Scopes: []string{"atproto"}}))
			_, err := store.UpdateHandleByDID(ctx, ownerDID, formerHandle)
			require.NoError(t, err)
			checkSession := func(want string) {
				var handle string
				require.NoError(t, db.QueryRowContext(ctx, `SELECT handle FROM oauth_sessions WHERE did=$1`, ownerDID).Scan(&handle))
				assert.Equal(t, want, handle)
			}
			consumer := endpointConsumer(db, fresh, jetstream.WithSessionHandleUpdater(store))
			event := identityEvent(ownerDID, "untrusted.example.test")
			fresh.answer.PDSURL = movedEndpoint
			fresh.declaredHandle = movedHandle
			fresh.answer.Handle = movedHandle
			const competitor = "did:plc:secondaccount"
			switch scenario {
			case "timeout":
				fresh.err = context.DeadlineExceeded
			case "invalid":
				fresh.answer.Handle = identity.InvalidHandle
			case "collision":
				_, err = repo.Create(ctx, &users.User{DID: competitor, Handle: movedHandle, PDSURL: "https://other.test"})
				require.NoError(t, err)
			}
			err = consumer.HandleEvent(ctx, event)
			require.ErrorIs(t, err, jetstream.ErrUnresolvedReference)
			if scenario == "collision" {
				require.ErrorIs(t, err, users.ErrHandleAlreadyTaken)
				holder, readErr := repo.GetByHandle(ctx, movedHandle)
				require.NoError(t, readErr)
				assert.Equal(t, competitor, holder.DID)
				_, err = repo.UpdateHandle(ctx, competitor, "released.example.test")
				require.NoError(t, err)
			}
			checkSession(formerHandle)
			require.NotEqual(t, original, ownerVersion(t, db, ownerDID, formerHandle, movedEndpoint, false))
			// An independent alias is not removed by purging the subject DID.
			r.seedIdentityCacheRow(t, ctx, formerHandle, competitor, formerHandle)
			fresh.err = nil
			fresh.answer.Handle = movedHandle
			r.process(t, "endpoint-redrive", nil)
			retry := endpointConsumer(r.pools[0], fresh, jetstream.WithSessionHandleUpdater(store))
			require.NoError(t, retry.HandleEvent(ctx, event))
			ownerVersion(t, db, ownerDID, movedHandle, movedEndpoint, true)
			assert.Zero(t, r.identityCacheRows(t, ctx, "identifier=$1", formerHandle))
			checkSession(movedHandle)
		})
	}
}

func TestEndpointDiscovery(t *testing.T) {
	for _, scenario := range []string{"timeout", "invalid", "collision"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			repo := postgres.NewUserRepository(db)
			fresh := ownerResolver(ownerDID, formerHandle, formerEndpoint)
			fresh.declaredHandle = formerHandle
			switch scenario {
			case "timeout":
				fresh.err = context.DeadlineExceeded
			case "invalid":
				fresh.answer.Handle = identity.InvalidHandle
			case "collision":
				_, err := repo.Create(ctx, &users.User{DID: "did:plc:otherholder", Handle: formerHandle, PDSURL: "https://other.test"})
				require.NoError(t, err)
			}
			service := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
			require.Error(t, service.IndexHydratedAuthor(ctx, ownerDID, "", ""))
			before := endpointOnly(t, db, formerEndpoint)
			_, err := service.GetUserByDID(ctx, ownerDID)
			require.ErrorIs(t, err, users.ErrUserNotFound)
			rows, _, err := postgres.NewUserSearchRepository(db, "endpoint-search").SearchActors(ctx, users.ActorSearchQuery{Query: "former", Limit: 10})
			require.NoError(t, err)
			for _, row := range rows {
				assert.NotEqual(t, ownerDID, row.DID)
			}
			var verified bool
			require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM user_verifications WHERE did=$1)`, ownerDID).Scan(&verified))
			assert.False(t, verified)
			fresh.err = nil
			fresh.answer.Handle = identity.InvalidHandle
			fresh.answer.PDSURL = movedEndpoint
			require.ErrorIs(t, endpointConsumer(db, fresh).HandleEvent(ctx, identityEvent(ownerDID, "")), jetstream.ErrUnresolvedReference)
			require.Greater(t, endpointOnly(t, db, movedEndpoint), before)
		})
	}
}

func TestEndpointErasure(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	before := seedEndpoint(t, db)
	var claim int64
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO account_discoveries(did) VALUES($1) RETURNING claim`, ownerDID).Scan(&claim))
	checkClaim := func(want int) {
		t.Helper()
		var count int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM account_discoveries WHERE did=$1 AND claim=$2`, ownerDID, claim).Scan(&count))
		require.Equal(t, want, count, "claim deletion must commit with the marker")
	}
	fresh := ownerResolver(ownerDID, movedHandle, movedEndpoint)
	service := users.NewUserService(postgres.NewUserRepository(db), fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
	stale, err := service.(interface {
		CaptureIdentity(context.Context, string) (context.Context, error)
	}).CaptureIdentity(ctx, ownerDID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE FUNCTION reject_marker() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'marker rejected'; END $$;
	CREATE TRIGGER reject_marker BEFORE INSERT ON deleted_accounts FOR EACH ROW EXECUTE FUNCTION reject_marker()`)
	require.NoError(t, err)
	err = service.DeleteAccount(ctx, ownerDID)
	require.Error(t, err)
	assert.NotErrorIs(t, err, users.ErrUserNotFound)
	require.False(t, markerExists(t, db, ownerDID))
	require.Equal(t, before, endpointOnly(t, db, formerEndpoint))
	checkClaim(1)
	_, err = db.ExecContext(ctx, `DROP TRIGGER reject_marker ON deleted_accounts`)
	require.NoError(t, err)
	require.NoError(t, service.DeleteAccount(ctx, ownerDID))
	checkClaim(0)
	require.NoError(t, service.IndexUser(ctx, ownerDID, "", ""))
	require.True(t, markerExists(t, db, ownerDID))
	require.False(t, userRowExists(t, db, ownerDID))
	var remaining int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM account_identities WHERE did=$1`, ownerDID).Scan(&remaining))
	assert.Zero(t, remaining)
	require.NoError(t, service.IndexAuthenticatedUser(ctx, ownerDID, "", ""))
	require.False(t, markerExists(t, db, ownerDID))
	version := ownerVersion(t, db, ownerDID, movedHandle, movedEndpoint, true)
	fresh.answer.Handle, fresh.answer.PDSURL = formerHandle, formerEndpoint
	if err := service.IndexHydratedAuthor(stale, ownerDID, "", ""); err != nil && !errors.Is(err, users.ErrLifetimeChanged) {
		t.Fatal(err)
	}
	require.Equal(t, version, ownerVersion(t, db, ownerDID, movedHandle, movedEndpoint, true))
}
