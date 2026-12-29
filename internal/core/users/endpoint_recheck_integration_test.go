//go:build integration

package users_test

import (
	"context"
	"fmt"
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
	"Coves/tests/testkit"
)

func TestEndpointHistoricalHandle(t *testing.T) {
	const second = "did:plc:secondaccount"
	for _, state := range []string{"paired", "unpaired user", "unpaired without user"} {
		t.Run(state, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			repo := postgres.NewUserRepository(db)
			first := ownerResolver(ownerDID, formerHandle, formerEndpoint)
			if state == "unpaired user" {
				require.NoError(t, users.NewUserService(repo, first, "", nil, "", users.WithUncachedIdentityResolver(first)).IndexUser(ctx, ownerDID, "", ""))
			} else {
				seedEndpoint(t, db)
				require.NoError(t, endpointConsumer(db, first).HandleEvent(ctx, identityEvent(ownerDID, "")))
			}
			checkFirst := func(paired bool) {
				t.Helper()
				var handle string
				var proof bool
				require.NoError(t, db.QueryRowContext(ctx, `SELECT handle,paired FROM account_identities WHERE did=$1`, ownerDID).Scan(&handle, &proof))
				require.Equal(t, formerHandle, handle)
				require.Equal(t, paired, proof)
				require.Equal(t, state == "unpaired user", userRowExists(t, db, ownerDID))
			}
			checkFirst(true)
			if state != "paired" {
				removed := ownerResolver(ownerDID, "", formerEndpoint)
				require.ErrorIs(t, endpointConsumer(db, removed).HandleEvent(ctx, identityEvent(ownerDID, "")), jetstream.ErrUnresolvedReference)
				checkFirst(false)
			}
			_, err := db.ExecContext(ctx, `INSERT INTO account_identities(did,handle,pds_url) VALUES($1,'',$2)`, second, formerEndpoint)
			require.NoError(t, err)
			fresh := ownerResolver(second, formerHandle, movedEndpoint)
			err = endpointConsumer(db, fresh).HandleEvent(ctx, identityEvent(second, ""))
			if state != "unpaired without user" {
				require.ErrorIs(t, err, users.ErrHandleAlreadyTaken)
				checkFirst(state == "paired")
				return
			}
			require.NoError(t, err)
			require.False(t, userRowExists(t, db, second))
			require.NoError(t, users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh)).IndexUser(ctx, second, "", ""))
			ownerVersion(t, db, second, formerHandle, movedEndpoint, true)
			checkFirst(false)
			require.ErrorIs(t, endpointConsumer(db, first).HandleEvent(ctx, identityEvent(ownerDID, "")), users.ErrHandleAlreadyTaken)
			checkFirst(false)
		})
	}
}

func TestEndpointSecondDocument(t *testing.T) {
	const next = "https://new.bridge.test"
	const other = "did:plc:zyxwvutsrqponmlkjihgfedc"
	for _, path := range []string{"account", "profile", "refresh"} {
		changes := []string{"unchanged", "move", "rename", "missing service after move", "confirmed without service", "unpaired without service", "rejected without service"}
		switch path {
		case "refresh":
			// Refresh reverses the first document, then reads independently.
			changes = []string{"move", "verified move then return", "confirmed without service", "missing service after move", "failed read after move", "wrong subject after move"}
		case "profile":
			changes = append(changes, "invalid service after move")
		}
		for _, change := range changes {
			t.Run(path+"/"+change, func(t *testing.T) {
				ctx := t.Context()
				c := newProfileOriginCase(t, ownerDID, formerHandle, formerEndpoint, false)
				c.seed(t, formerHandle, formerEndpoint, "Prior name", true)
				if change == "unpaired without service" {
					removed := ownerResolver(ownerDID, "", formerEndpoint)
					require.ErrorIs(t, endpointConsumer(c.db, removed).HandleEvent(ctx, identityEvent(ownerDID, "")), jetstream.ErrUnresolvedReference)
				}
				before := ownerVersion(t, c.db, ownerDID, formerHandle, formerEndpoint, change != "unpaired without service")
				first, second, handle := formerEndpoint, formerEndpoint, formerHandle
				subject, reverse := ownerDID, ""
				switch change {
				case "move":
					second = next
				case "verified move then return":
					first, reverse = next, ownerDID
				case "rename":
					handle = "other.bridge.test"
				case "missing service after move", "failed read after move":
					first, second = next, ""
				case "invalid service after move":
					first, second = next, "https://outside.test:99999"
				case "wrong subject after move":
					first, subject = next, other
				case "confirmed without service", "unpaired without service":
					second, reverse = "", ownerDID
				case "rejected without service":
					second, reverse = "", other
				}
				var documents, checks atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/" + ownerDID:
						endpoint, declaration, did := second, handle, subject
						if documents.Add(1) == 1 {
							endpoint, declaration, did = first, formerHandle, ownerDID
						} else if change == "failed read after move" {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						service := ""
						if endpoint != "" {
							service = fmt.Sprintf(`{"id":"#atproto_pds","type":"AtprotoPersonalDataServer","serviceEndpoint":%q}`, endpoint)
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprintf(w, `{"id":%q,"alsoKnownAs":["at://%s"],"service":[%s]}`, did, declaration, service)
					case "/.well-known/atproto-did":
						assert.Equal(t, handle, r.Host)
						checks.Add(1)
						if reverse != "" {
							_, _ = fmt.Fprint(w, reverse)
							return
						}
						w.WriteHeader(http.StatusServiceUnavailable)
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(server.Close)
				cfg := identity.DefaultConfig(identity.WithPrivateHostsAllowed(), identity.WithWellKnownHosts(map[string]string{".bridge.test": server.Listener.Addr().String()}))
				cfg.PLCURL = server.URL
				fresh := identity.NewUncachedResolver(cfg)
				event := endpointProfile()
				event.Commit.Record["origin"] = "lemmy.ml"
				event.Commit.Record["originUsername"] = "Alice_B"
				options := []jetstream.ConsumerOption{jetstream.WithUserBridgeTrust(jetstream.NewBridgeTrust([]string{formerEndpoint, next})), jetstream.WithUserRevGate(jetstream.NewRevGate(c.db))}
				const uri = "at://" + ownerDID + "/social.coves.actor.profile/self"
				assertPending := func() {
					t.Helper()
					c.assertOrigin(t, profileOriginFields{"lemmy.world", "Alice_B", "https://lemmy.world/u/Alice_B", "lemmy"})
					assert.Equal(t, "Prior name", c.read(t).DisplayName)
					var count int
					require.NoError(t, c.db.QueryRowContext(ctx, `SELECT count(*) FROM jetstream_record_revs WHERE record_uri=$1`, uri).Scan(&count))
					assert.Zero(t, count)
				}
				switch path {
				case "refresh":
					assert.ErrorIs(t, endpointConsumer(c.db, fresh).HandleEvent(ctx, identityEvent(ownerDID, "")), jetstream.ErrUnresolvedReference)
				case "account":
					service := users.NewUserService(postgres.NewUserRepository(c.db), fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
					assert.ErrorIs(t, service.IndexUser(ctx, ownerDID, "", ""), users.ErrAccountIdentity)
				case "profile":
					assert.ErrorIs(t, endpointConsumer(c.db, fresh, options...).HandleEvent(ctx, event), jetstream.ErrUnresolvedReference)
					assertPending()
				}
				require.GreaterOrEqual(t, documents.Load(), int32(2))
				require.Positive(t, checks.Load())
				if subject != ownerDID {
					assert.Equal(t, before, ownerVersion(t, c.db, ownerDID, formerHandle, formerEndpoint, true))
					return
				}
				want := second
				if want == "" || change == "invalid service after move" {
					want = first
				}
				var endpoint, stored, version string
				var paired bool
				require.NoError(t, c.db.QueryRowContext(ctx, `SELECT pds_url,handle,version,paired FROM account_identities WHERE did=$1`, ownerDID).Scan(&endpoint, &stored, &version, &paired))
				assert.NotEqual(t, before, version)
				assert.Equal(t, formerHandle, stored)
				assert.Equal(t, want, endpoint)
				assert.Equal(t, change == "unchanged" || change == "confirmed without service", paired)
				assert.Equal(t, want, c.read(t).PDSURL)
				if change == "verified move then return" {
					// Both reads now consistently report the original endpoint.
					require.NoError(t, endpointConsumer(c.db, fresh).HandleEvent(ctx, identityEvent(ownerDID, "")))
					ownerVersion(t, c.db, ownerDID, formerHandle, formerEndpoint, true)
				}
				if path == "profile" {
					if change == "missing service after move" || change == "invalid service after move" {
						// The incomplete document now arrives on the first read of the same revision.
						reads := documents.Load()
						assert.ErrorIs(t, endpointConsumer(c.db, fresh, options...).HandleEvent(ctx, event), jetstream.ErrUnresolvedReference)
						assert.Greater(t, documents.Load(), reads)
						assertPending()
						assert.Equal(t, version, ownerVersion(t, c.db, ownerDID, formerHandle, want, false))
					}
					retry := endpointConsumer(c.db, ownerResolver(ownerDID, handle, want), options...)
					require.NoError(t, retry.HandleEvent(ctx, event))
					assert.Equal(t, "lemmy.ml", c.read(t).Origin)
					assert.Equal(t, "Current name", c.read(t).DisplayName)
					var rev string
					require.NoError(t, c.db.QueryRowContext(ctx, `SELECT rev FROM jetstream_record_revs WHERE record_uri=$1`, uri).Scan(&rev))
					assert.Equal(t, event.Commit.Rev, rev)
					ownerVersion(t, c.db, ownerDID, handle, want, true)
				}
			})
		}
	}
}

func TestEndpointCompetingRenames(t *testing.T) {
	t.Run("sequential", func(t *testing.T) { competingRenames(t, false) })
	t.Run("overlap", func(t *testing.T) { competingRenames(t, true) })
}

func competingRenames(t *testing.T, overlap bool) {
	t.Helper()
	const author = "did:plc:secondaccount"
	race := newRefreshRace(t, nil)
	race.process(t, "profile-proof", nil)
	race.process(t, "author-promotion", nil)
	db := race.observer
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	seed := ownerResolver(author, movedHandle, movedEndpoint)
	repo := postgres.NewUserRepository(db)
	require.NoError(t, users.NewUserService(repo, seed, "", nil, "", users.WithUncachedIdentityResolver(seed)).IndexHydratedAuthor(ctx, author, "", ""))
	_, err := repo.Create(ctx, &users.User{DID: ownerDID, Handle: "profile.bridge.test", PDSURL: formerEndpoint})
	require.NoError(t, err)
	// Pause the profile after its handle claim. Only the profile can wait
	// on this barrier. Release it as soon as promotion waits on the profile,
	// leaving only application locks in play.
	_, err = db.ExecContext(ctx, `CREATE FUNCTION hold_profile_claim() RETURNS trigger LANGUAGE plpgsql AS $$
	 BEGIN PERFORM pg_advisory_xact_lock(762019); RETURN NEW; END $$;
	 CREATE TRIGGER hold_profile_claim AFTER UPDATE ON account_identities FOR EACH ROW
	 WHEN (current_setting('application_name') = 'profile-proof' AND NEW.paired) EXECUTE FUNCTION hold_profile_claim()`)
	require.NoError(t, err)
	gate, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer gate.Rollback()
	var gatePID int
	require.NoError(t, gate.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM pg_advisory_xact_lock(762019)`).Scan(&gatePID))
	waitFor := func(name string, blocker int) int {
		t.Helper()
		ticker := time.NewTicker(refreshPollInterval)
		defer ticker.Stop()
		for {
			var pid int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(max(pid),0) FROM pg_stat_activity WHERE datname=current_database() AND application_name=$1 AND $2=ANY(pg_blocking_pids(pid))`, name, blocker).Scan(&pid))
			if pid != 0 {
				return pid
			}
			select {
			case <-ctx.Done():
				t.Fatalf("%s never blocked on %d", name, blocker)
			case <-ticker.C:
			}
		}
	}
	profile := endpointConsumer(race.pools[0], ownerResolver(ownerDID, formerHandle, formerEndpoint), jetstream.WithUserBridgeTrust(jetstream.NewBridgeTrust([]string{formerEndpoint})))
	event := endpointProfile()
	event.Commit.Record["origin"] = "lemmy.ml"
	event.Commit.Record["originUsername"] = "Alice_B"
	profileResult, promotionResult := make(chan error, 1), make(chan error, 1)
	race.wg.Go(func() { profileResult <- profile.HandleEvent(ctx, event) })
	profilePID := waitFor("profile-proof", gatePID)
	var profileErr error
	if !overlap {
		require.NoError(t, gate.Commit())
		profileErr = <-profileResult
		require.NoError(t, profileErr)
	}
	fresh := ownerResolver(author, formerHandle, formerEndpoint)
	service := users.NewUserService(postgres.NewUserRepository(race.pools[1]), fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
	race.wg.Go(func() {
		_, promoteErr := service.PromoteHydratedAuthor(ctx, author)
		promotionResult <- promoteErr
	})
	if overlap {
		promotionPID := waitFor("author-promotion", profilePID)
		require.NoError(t, gate.Commit())
		t.Logf("released gate %d after promotion %d blocked on profile %d", gatePID, promotionPID, profilePID)
		profileErr = <-profileResult
	}
	assert.NoError(t, <-promotionResult)
	winner, loser, retained := ownerDID, author, movedHandle
	if profileErr != nil {
		assert.ErrorIs(t, profileErr, users.ErrHandleAlreadyTaken)
		winner, loser, retained = author, ownerDID, "profile.bridge.test"
	}
	ownerVersion(t, db, winner, formerHandle, formerEndpoint, true)
	ownerVersion(t, db, loser, retained, formerEndpoint, false)
	user, err := repo.GetByDID(ctx, author)
	require.NoError(t, err)
	assert.Equal(t, users.IndexSourceAccount, user.IndexSource)
}
