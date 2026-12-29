//go:build integration

package users_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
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

func TestEndpointConcurrentHandle(t *testing.T) {
	const second = "did:plc:secondaccount"
	for _, scenario := range []string{"two events", "promotion first", "promotion second"} {
		t.Run(scenario, func(t *testing.T) {
			race := newRefreshRace(t, nil)
			race.process(t, "first-claim", nil)
			race.process(t, "second-claim", nil)
			db := race.observer
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			_, err := db.ExecContext(ctx, `INSERT INTO account_identities(did,handle,pds_url) VALUES($1,'',$3),($2,'',$3)`, ownerDID, second, movedEndpoint)
			require.NoError(t, err)
			// Stop the first writer at commit, after any users check or insert.
			// Without cross-DID exclusion both pass their checks before either
			// is visible. With exclusion the contender waits on the first writer.
			_, err = db.ExecContext(ctx, `CREATE FUNCTION hold_pair() RETURNS trigger LANGUAGE plpgsql AS $$
			 BEGIN PERFORM pg_advisory_xact_lock(764239); RETURN NEW; END $$;
			 CREATE CONSTRAINT TRIGGER hold_pair AFTER INSERT OR UPDATE ON account_identities
			 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.paired) EXECUTE FUNCTION hold_pair()`)
			require.NoError(t, err)
			gate, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			var workers sync.WaitGroup
			defer workers.Wait()
			defer gate.Rollback()
			_, err = gate.ExecContext(ctx, `SELECT pg_advisory_xact_lock(764239)`)
			require.NoError(t, err)
			start := func(index int, did string, promote bool) <-chan error {
				result := make(chan error, 1)
				pool := race.pools[index]
				workers.Go(func() {
					fresh := ownerResolver(did, formerHandle, formerEndpoint)
					if promote {
						service := users.NewUserService(postgres.NewUserRepository(pool), fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
						result <- service.IndexHydratedAuthor(ctx, did, "", "")
						return
					}
					result <- endpointConsumer(pool, fresh).HandleEvent(ctx, identityEvent(did, ""))
				})
				return result
			}
			waitBlocked := func(want int) {
				t.Helper()
				ticker := time.NewTicker(refreshPollInterval)
				defer ticker.Stop()
				for {
					var blocked int
					require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
					 WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0`).Scan(&blocked))
					if blocked >= want {
						return
					}
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-ticker.C:
					}
				}
			}
			first := start(0, ownerDID, scenario == "promotion first")
			waitBlocked(1)
			other := start(1, second, scenario == "promotion second")
			waitBlocked(2)
			require.NoError(t, gate.Commit())
			require.NoError(t, <-first)
			collision := <-other
			assert.ErrorIs(t, collision, users.ErrHandleAlreadyTaken)
			if scenario != "promotion second" {
				assert.ErrorIs(t, collision, jetstream.ErrUnresolvedReference)
			}
			assert.Equal(t, scenario == "promotion first", userRowExists(t, db, ownerDID))
			assert.False(t, userRowExists(t, db, second))
			for _, did := range []string{ownerDID, second} {
				var paired bool
				var handle, endpoint string
				require.NoError(t, db.QueryRowContext(ctx, `SELECT handle,pds_url,paired FROM account_identities WHERE did=$1`, did).Scan(&handle, &endpoint, &paired))
				assert.Equal(t, formerEndpoint, endpoint, "even the loser must retain the move")
				assert.Equal(t, did == ownerDID, paired, did)
				if did == ownerDID {
					assert.Equal(t, formerHandle, handle)
				} else {
					assert.Empty(t, handle)
				}
			}
		})
	}
}

func TestEndpointConfiguredVerification(t *testing.T) {
	for _, path := range []string{"event", "index"} {
		for _, outcome := range []string{"outage", "mismatch"} {
			t.Run(path+"/"+outcome, func(t *testing.T) {
				ctx, db := t.Context(), testkit.DB(t)
				var checks atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/" + ownerDID:
						w.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprintf(w, `{"id":%q,"alsoKnownAs":["at://%s"],"service":[{"id":"#atproto_pds","type":"AtprotoPersonalDataServer","serviceEndpoint":%q}]}`, ownerDID, formerHandle, formerEndpoint)
					case "/.well-known/atproto-did":
						assert.Equal(t, formerHandle, r.Host)
						checks.Add(1)
						if outcome == "outage" {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						_, _ = fmt.Fprint(w, "did:plc:zyxwvutsrqponmlkjihgfedc")
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(server.Close)
				cfg := identity.DefaultConfig(identity.WithPrivateHostsAllowed(), identity.WithWellKnownHosts(map[string]string{".bridge.test": server.Listener.Addr().String()}))
				cfg.PLCURL = server.URL
				fresh := identity.NewUncachedResolver(cfg)
				repo := postgres.NewUserRepository(db)
				seed := ownerResolver(ownerDID, formerHandle, formerEndpoint)
				require.NoError(t, users.NewUserService(repo, seed, "", nil, "", users.WithUncachedIdentityResolver(seed)).IndexUser(ctx, ownerDID, "", ""))
				before := ownerVersion(t, db, ownerDID, formerHandle, formerEndpoint, true)
				if path == "event" {
					require.ErrorIs(t, endpointConsumer(db, fresh).HandleEvent(ctx, identityEvent(ownerDID, "")), jetstream.ErrUnresolvedReference)
				} else {
					service := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
					require.ErrorIs(t, service.IndexUser(ctx, ownerDID, "", ""), users.ErrAccountIdentity)
				}
				require.Positive(t, checks.Load())
				var paired bool
				require.NoError(t, db.QueryRowContext(ctx, `SELECT paired FROM account_identities WHERE did=$1`, ownerDID).Scan(&paired))
				assert.Equal(t, outcome == "outage", paired)
				assert.NotEqual(t, before, ownerVersion(t, db, ownerDID, formerHandle, formerEndpoint, paired))
			})
		}
	}
}
