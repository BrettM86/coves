//go:build integration

package users_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/identity"
	"Coves/internal/atproto/jetstream"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/fixtures/accountbanfixture"
	"Coves/tests/testkit"
)

const ownerDID = "did:plc:abcdefghijklmnopqrstuvwx"

func ownerVersion(t *testing.T, db *sql.DB, did, handle, pds string, paired bool) string {
	t.Helper()
	var v string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT i.version FROM account_identities i JOIN users u USING(did)
 WHERE i.did=$1 AND i.handle=$2 AND i.pds_url=$3 AND i.paired=$4 AND u.handle=i.handle AND u.pds_url=i.pds_url`, did, handle, pds, paired).Scan(&v))
	return v
}

func ownerResolver(did, handle, pds string) *scriptedIdentityResolver {
	return &scriptedIdentityResolver{wantDID: did, answer: &identity.Identity{DID: did, Handle: handle, PDSURL: pds}}
}

func TestAccountOwnerPromotion(t *testing.T) {
	for _, path := range []string{"login", "profile"} {
		t.Run(path, func(t *testing.T) {
			db := testkit.DB(t)
			ctx := t.Context()
			testkit.MigrateDownTo(t, db, 125)
			_, err := db.ExecContext(ctx, `INSERT INTO users(did,handle,pds_url,index_source) VALUES($1,'old.bridge.test','https://bridge.test','author_hydration')`, ownerDID)
			require.NoError(t, err)
			testkit.MigrateUp(t, db)
			repo := postgres.NewUserRepository(db)
			fresh := ownerResolver(ownerDID, "other.bridge.test", "")
			s := users.NewUserService(repo, nil, "", nil, "", users.WithUncachedIdentityResolver(fresh))
			if path == "login" {
				require.ErrorIs(t, s.IndexAuthenticatedUser(ctx, ownerDID, "session.example.test", "https://session.test"), users.ErrAccountIdentity)
			} else {
				_, err = s.PromoteHydratedAuthor(ctx, ownerDID)
				require.NoError(t, err)
			}
			got, err := repo.GetByDID(ctx, ownerDID)
			require.NoError(t, err)
			require.Equal(t, users.IndexSourceAccount, got.IndexSource)
			ownerVersion(t, db, ownerDID, "old.bridge.test", "https://bridge.test", false)
		})
	}
}

func TestAccountOwnerHandleReuse(t *testing.T) {
	db := testkit.DB(t)
	ctx := t.Context()
	repo := postgres.NewUserRepository(db)
	const other = "did:plc:secondaccount"
	const released = "released.bridge.test"
	_, err := repo.CreateAccountWithTerms(ctx, &users.User{DID: ownerDID, Handle: released, PDSURL: "https://bridge.test"}, "v1", time.Now(), true)
	require.NoError(t, err)
	community, err := fixtures.Community(ctx, db, "history", "manager.test")
	require.NoError(t, err)
	post := fixtures.Post(t, db, community, ownerDID, "History", 0, time.Now())
	mod := accountbanfixture.New(db)
	mod.Ban(t, ownerDID, nil)
	index := func(did, handle, pds string) error {
		fresh := ownerResolver(did, handle, pds)
		return users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh)).IndexUser(ctx, did, "", "")
	}
	require.Error(t, index(other, released, "https://second.test"))
	require.NoError(t, index(ownerDID, "moved.native.test", "https://new.test/path"))
	require.NoError(t, index(other, released, "https://second.test"))
	for _, tc := range []struct {
		did, handle, pds, terms string
		restricted              bool
	}{
		{ownerDID, "moved.native.test", "https://new.test/path", "v1", true}, {other, released, "https://second.test", "", false},
	} {
		u, err := repo.GetByHandle(ctx, tc.handle)
		require.NoError(t, err)
		require.Equal(t, tc.did, u.DID)
		u, err = repo.GetByDID(ctx, tc.did)
		require.NoError(t, err)
		require.Equal(t, tc.terms, u.TermsVersion)
		ban, err := mod.Reader().ActiveBan(ctx, tc.did)
		require.NoError(t, err)
		require.Equal(t, tc.restricted, ban != nil)
		var owns bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT author_did=$1 FROM posts WHERE uri=$2`, tc.did, post).Scan(&owns))
		require.Equal(t, tc.restricted, owns)
		ownerVersion(t, db, tc.did, tc.handle, tc.pds, true)
	}
	v := ownerVersion(t, db, other, released, "https://second.test", true)
	_, err = repo.UpdateHandle(ctx, other, "changed.second.test")
	require.NoError(t, err)
	require.NotEqual(t, v, ownerVersion(t, db, other, "changed.second.test", "https://second.test", false))
}

func TestAccountOwnerRollback(t *testing.T) {
	db := testkit.DB(t)
	ctx := t.Context()
	repo := postgres.NewUserRepository(db)
	fresh := ownerResolver(ownerDID, "original.bridge.test", "https://bridge.test")
	s := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
	require.NoError(t, s.IndexUser(ctx, ownerDID, "", ""))
	v := ownerVersion(t, db, ownerDID, "original.bridge.test", "https://bridge.test", true)
	_, err := db.ExecContext(ctx, `CREATE FUNCTION reject_projection() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
 CREATE TRIGGER reject_projection BEFORE UPDATE OR DELETE ON users FOR EACH ROW EXECUTE FUNCTION reject_projection()`)
	require.NoError(t, err)
	fresh.answer.Handle = "replacement.bridge.test"
	require.Error(t, s.IndexUser(ctx, ownerDID, "", ""))
	require.Equal(t, v, ownerVersion(t, db, ownerDID, "original.bridge.test", "https://bridge.test", true))
	require.Error(t, repo.Delete(ctx, ownerDID))
	require.False(t, markerExists(t, db, ownerDID))
	require.Equal(t, v, ownerVersion(t, db, ownerDID, "original.bridge.test", "https://bridge.test", true))
	_, err = db.ExecContext(ctx, `DROP TRIGGER reject_projection ON users`)
	require.NoError(t, err)
	require.NoError(t, s.IndexUser(ctx, ownerDID, "", ""))
	require.NotEqual(t, v, ownerVersion(t, db, ownerDID, "replacement.bridge.test", "https://bridge.test", true))
}

// Interactive paths read the document first, unlike the event resolver script.
type accountLookup struct {
	*barrierIdentityResolver
	endpoint string
}

func (r accountLookup) Resolve(ctx context.Context, did string) (*identity.Identity, error) {
	answer, err := r.barrierIdentityResolver.Resolve(ctx, did)
	if answer != nil {
		answer.PDSURL = r.endpoint
	}
	return answer, err
}

func (r accountLookup) ResolveDeclaredIdentity(_ context.Context, did string) (*identity.DeclaredIdentity, error) {
	return &identity.DeclaredIdentity{DID: did, DeclaredHandle: "stale.example.test", PDSURL: r.endpoint}, nil
}

func TestAccountOwnerOverlap(t *testing.T) {
	for _, path := range []string{"move positive", "unchanged negative", "terms lose", "refresh loses", "creation wins", "erase reinstate", "erase during login", "absent lifetime", "registration", "verified promotion"} {
		t.Run(path, func(t *testing.T) {
			const old = "stale.example.test"
			const current = "current.example.test"
			pds := testkit.Endpoints().PDS.BaseURL
			r := newRefreshRace(t, map[string][]resolveStep{ownerDID: {{handle: old, block: true}, {handle: current}}})
			db := r.observer
			repo := postgres.NewUserRepository(db)
			initial := pds
			if path == "move positive" {
				initial = "https://former.example.test"
			}
			var pairedVersion string
			if path != "creation wins" && path != "absent lifetime" && path != "registration" {
				_, err := repo.Create(r.ctx, &users.User{DID: ownerDID, Handle: current, PDSURL: initial, IndexSource: users.IndexSourceAuthorHydration})
				require.NoError(t, err)
			}
			if path == "unchanged negative" {
				_, err := repo.UpdateVerifiedIdentity(r.ctx, ownerDID, current, pds)
				require.NoError(t, err)
				pairedVersion = ownerVersion(t, db, ownerDID, current, pds, true)
			}
			event := r.process(t, "account-owner-event", nil)
			winner := ownerResolver(ownerDID, current, pds)
			cache := identity.NewPostgresCache(db, time.Hour)
			var misses atomic.Int32
			plc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				misses.Add(1)
				http.NotFound(w, req)
			}))
			t.Cleanup(plc.Close)
			cfg := identity.DefaultConfig(identity.WithPrivateHostsAllowed())
			cfg.PLCURL = plc.URL
			cached := identity.NewResolver(db, cfg)
			hosted := startHostedAccountPDS(t, ownerDID, nil)
			service := func(fresh identity.UncachedResolver) users.UserService {
				return users.NewUserService(repo, cached, hosted.URL, verifiedAccountTickets{}, "integration-admin-password", users.WithInstanceDomain("coves.social"), users.WithUncachedIdentityResolver(fresh))
			}
			signup := func(ctx context.Context, s users.UserService) error {
				_, err := s.CreateHostedAccount(ctx, users.CreateHostedAccountRequest{Handle: "ownerexample.coves.social", Email: "owner@example.test", Password: "integration-password-1", AcceptedTermsVersion: "2026-11-14", SignupTicket: "integration-signup-ticket"})
				return err
			}
			var held *refreshRun
			var promotionVersion string
			if path == "refresh loses" {
				held = r.start(r.ctx, event, ownerDID)
			} else {
				if path == "erase during login" {
					require.NoError(t, repo.Delete(r.ctx, ownerDID))
				}
				held = &refreshRun{applicationName: path, done: make(chan struct{})}
				if path == "verified promotion" {
					promotionVersion = ownerVersion(t, db, ownerDID, current, initial, false)
					initial = "https://moved.example.test"
				}
				stale := service(accountLookup{r.resolver, initial})
				r.wg.Add(1)
				go func() {
					defer r.wg.Done()
					defer close(held.done)
					switch path {
					case "terms lose":
						held.err = signup(r.ctx, stale)
					case "verified promotion":
						_, held.err = stale.PromoteHydratedAuthor(r.ctx, ownerDID)
					case "registration":
						admitted := &identity.Identity{DID: ownerDID, Handle: old, PDSURL: initial}
						_, held.err = stale.CreateUser(users.RequireAccountIdentity(r.ctx, admitted), users.CreateUserRequest{DID: ownerDID, Handle: old, PDSURL: initial})
					case "erase during login":
						held.err = stale.IndexAuthenticatedUser(r.ctx, ownerDID, old, pds)
					default:
						held.err = stale.IndexHydratedAuthor(r.ctx, ownerDID, old, pds)
					}
				}()
			}
			phase := r.awaitBarrier(t, held)
			require.Zero(t, db.Stats().InUse, "interactive network I/O must release SQL connections")
			switch path {
			case "registration":
				native := ownerResolver(ownerDID, "winner.native.test", "https://native.test")
				require.NoError(t, service(native).IndexHydratedAuthor(phase, ownerDID, "", ""))
			case "verified promotion", "absent lifetime":
				if path == "absent lifetime" {
					require.NoError(t, service(winner).IndexUser(phase, ownerDID, "", ""))
					require.NoError(t, repo.Delete(phase, ownerDID))
					require.True(t, markerExists(t, db, ownerDID))
				}
				incomplete := ownerResolver(ownerDID, current, "")
				require.ErrorIs(t, service(incomplete).IndexAuthenticatedUser(phase, ownerDID, current, pds), users.ErrAccountIdentity)
				require.False(t, markerExists(t, db, ownerDID))
				if path == "verified promotion" {
					got, err := repo.GetByDID(phase, ownerDID)
					require.NoError(t, err)
					require.Equal(t, users.IndexSourceAccount, got.IndexSource)
					require.Equal(t, promotionVersion, ownerVersion(t, db, ownerDID, current, pds, false))
				}
			case "refresh loses", "creation wins":
				require.NoError(t, signup(phase, service(winner)))
			case "erase reinstate", "erase during login":
				if path == "erase during login" {
					require.NoError(t, service(winner).IndexAuthenticatedUser(phase, ownerDID, current, pds))
				}
				require.NoError(t, repo.Delete(phase, ownerDID))
				require.NoError(t, service(winner).IndexUser(phase, ownerDID, current, pds))
				require.True(t, markerExists(t, db, ownerDID))
				require.False(t, userRowExists(t, db, ownerDID))
				if path == "erase reinstate" {
					require.NoError(t, service(winner).IndexAuthenticatedUser(phase, ownerDID, current, pds))
				}
			default:
				require.NoError(t, cache.Set(phase, &identity.Identity{DID: ownerDID, Handle: old, PDSURL: initial, Method: identity.MethodDNS, ResolvedAt: time.Now()}))
				eventService, _ := newUserServiceOn(r.pools[0])
				consumer := jetstream.NewUserEventConsumer(eventService, cached, jetstream.WithUserUncachedIdentityResolver(winner), jetstream.WithUserIdentityRefreshLock(jetstream.NewPostgresIdentityRefreshLock(r.pools[0], jetstream.IdentityRefreshLockWaitTimeout)))
				require.NoError(t, consumer.HandleIdentityEventPublic(phase, identityEvent(ownerDID, current)))
				if path == "unchanged negative" {
					require.NotEqual(t, pairedVersion, ownerVersion(t, db, ownerDID, current, pds, true))
				}
				_, err := cache.Get(phase, ownerDID)
				require.Error(t, err, "event must purge stale positive")
			}
			r.resolver.releaseBarrier()
			err := held.result(t, r.finish(t))
			switch path {
			case "verified promotion":
				require.NoError(t, err)
				require.NotEqual(t, promotionVersion, ownerVersion(t, db, ownerDID, old, initial, true))
				return
			case "registration":
				assert.Error(t, err, "registration must not report success for the winning domain")
				got, readErr := repo.GetByDID(r.ctx, ownerDID)
				require.NoError(t, readErr)
				assert.Equal(t, users.IndexSourceAuthorHydration, got.IndexSource)
				ownerVersion(t, db, ownerDID, "winner.native.test", "https://native.test", true)
				return
			case "erase during login", "absent lifetime":
				require.Equal(t, path == "erase during login", markerExists(t, db, ownerDID))
				require.False(t, userRowExists(t, db, ownerDID))
				var n int
				require.NoError(t, db.QueryRowContext(r.ctx, `SELECT count(*) FROM account_identities WHERE did=$1`, ownerDID).Scan(&n))
				require.Zero(t, n)
				return
			case "refresh loses":
				if err == nil {
					require.Greater(t, r.resolver.callCount(ownerDID), 1, "lost refresh must resolve again or defer")
				} else {
					require.ErrorIs(t, err, jetstream.ErrUnresolvedReference)
				}
			case "erase reinstate":
				require.False(t, markerExists(t, db, ownerDID))
			default:
				require.NoError(t, err)
			}
			assert.Equal(t, current, r.storedHandle(t, ownerDID), "old answer must not overwrite winner")
			got, readErr := repo.GetByDID(r.ctx, ownerDID)
			require.NoError(t, readErr)
			assert.Equal(t, pds, got.PDSURL, "the next discovery must not have to repair a stale PDS")
			if path == "move positive" || path == "unchanged negative" {
				if path == "move positive" {
					require.NoError(t, cache.Set(r.ctx, &identity.Identity{DID: ownerDID, Handle: old, PDSURL: initial, Method: identity.MethodDNS, ResolvedAt: time.Now()}))
					hit, err := cached.Resolve(r.ctx, ownerDID)
					require.NoError(t, err)
					require.Equal(t, old, hit.Handle)
				} else {
					_, err := cached.Resolve(r.ctx, ownerDID)
					require.Error(t, err)
					requests := misses.Load()
					require.Positive(t, requests)
					_, err = cached.Resolve(r.ctx, ownerDID)
					require.Error(t, err)
					require.Equal(t, requests, misses.Load(), "negative cache must actually serve the stale failure")
				}
				require.NoError(t, service(winner).IndexHydratedAuthor(r.ctx, ownerDID, old, initial))
			}
			if path == "terms lose" || path == "refresh loses" || path == "creation wins" {
				var verified bool
				require.NoError(t, db.QueryRowContext(r.ctx, `SELECT EXISTS(SELECT FROM user_verifications WHERE did=$1 AND method='email') FROM users WHERE did=$1 AND index_source='account' AND terms_version='2026-11-14' AND terms_accepted_at IS NOT NULL`, ownerDID).Scan(&verified))
				require.True(t, verified)
			}
			ownerVersion(t, db, ownerDID, current, pds, true)
		})
	}
}
