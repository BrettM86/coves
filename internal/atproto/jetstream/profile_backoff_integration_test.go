//go:build integration

package jetstream

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefreshDeclarationsAndProfileMove(t *testing.T) {
	const did = debouncedUserDID
	const renamed = "renamed.tdpl.io"
	for _, source := range []users.IndexSource{users.IndexSourceAccount, users.IndexSourceAuthorHydration} {
		t.Run(string(source), func(t *testing.T) {
			t.Parallel()
			s := orderedStore(t)
			s.seed(t, source)
			_, err := s.repo.UpdateVerifiedIdentity(s.ctx, did, bridgedHandle, trustedBridgePDS)
			require.NoError(t, err)
			initial := s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true)
			var verifying, moved, recovered atomic.Bool
			// Only the origin case sees J during verification. The independent
			// read returns H at A in both cases, after the handle timeout.
			domain := newHangableServer(t, false, func(w http.ResponseWriter, r *http.Request) {
				if !recovered.Load() {
					verifying.Store(true)
					select {
					case <-r.Context().Done():
					case <-t.Context().Done():
					}
					return
				}
				_, _ = fmt.Fprint(w, did)
			})
			plc := newHangableServer(t, false, func(w http.ResponseWriter, _ *http.Request) {
				handle, endpoint := bridgedHandle, trustedBridgePDS
				if source == users.IndexSourceAccount && !verifying.Load() {
					handle = renamed
				}
				if moved.Load() {
					endpoint = movedProfilePDS
					if source == users.IndexSourceAccount {
						handle = renamed
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"id":%q,"alsoKnownAs":["at://%s"],"service":[{"id":"#atproto_pds","type":"AtprotoPersonalDataServer","serviceEndpoint":%q}]}`, did, handle, endpoint)
			})
			config := identity.DefaultConfig(identity.WithPrivateHostsAllowed(), identity.WithWellKnownHosts(map[string]string{
				".tdpl.io": strings.TrimPrefix(domain.server.URL, "http://"),
			}))
			config.PLCURL = plc.server.URL
			fresh := identity.NewUncachedResolver(config)
			cached := &purgeRecordingResolver{}
			service := users.NewUserService(s.repo, cached, "", nil, "", users.WithUncachedIdentityResolver(fresh))
			feed := NewUserEventConsumer(service, cached, WithUserRevGate(NewRevGate(s.db)), WithUserUncachedIdentityResolver(fresh), WithUserIdentityRefreshLock(&passThroughIdentityRefreshLock{}), WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS, movedProfilePDS})))
			now := time.Now()
			feed.identityRefreshFailures.now = func() time.Time { return now }
			_, err = feed.RefreshUserHandle(s.ctx, did)
			require.ErrorIs(t, err, ErrUnresolvedReference)
			require.True(t, verifying.Load())
			require.True(t, feed.identityRefreshFailures.recentlyFailed(did))
			version := s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, source == users.IndexSourceAuthorHydration)
			require.Greater(t, version, initial)

			moved.Store(true)
			recovered.Store(true)
			event := orderedEvent(t, testkit.TID(), "A")
			err = feed.HandleEvent(s.ctx, event)
			require.ErrorIs(t, err, ErrUnresolvedReference)
			require.ErrorIs(t, err, errRedriveDeferred)
			assert.Equal(t, int64(1), domain.requests.Load(), "no second reverse lookup during backoff")
			s.empty(t)
			s.bound(t, "")
			assert.Equal(t, source, s.row(t).IndexSource)
			require.Greater(t, s.checkProfileRoute(t, movedProfilePDS, bridgedHandle, false), version)

			now = now.Add(feed.identityRefreshFailures.failureTTL())
			require.NoError(t, feed.HandleEvent(s.ctx, event))
			want := bridgedHandle
			if source == users.IndexSourceAccount {
				want = renamed
			}
			s.checkProfileRoute(t, movedProfilePDS, want, true)
			s.bound(t, event.Commit.Rev)
			row := s.row(t)
			assert.Equal(t, users.IndexSourceAccount, row.IndexSource)
			assert.Equal(t, "A", row.DisplayName)
			assert.Equal(t, "lemmy.world", row.Origin)
		})
	}
}

func TestProfileBackoffObservation(t *testing.T) {
	for _, scenario := range []string{"outage", "missing endpoint", "other DID", "unchanged", "rename", "write failure", "endpoint only", "claim only", "tombstone only", "unconfirmed origin"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
			fresh.document.PDSURL = movedProfilePDS
			revs := increasingTIDs(t, 2)
			event := orderedEvent(t, revs[1], "A")
			current := orderedEvent(t, revs[0], "B")
			feed := s.feed(fresh, users.WithProfileBackfill(currentProfileAt(trustedBridgePDS, current, nil)))
			feed.identityRefreshFailures.recordFailure(debouncedUserDID)
			if scenario == "endpoint only" || scenario == "claim only" || scenario == "tombstone only" {
				if scenario == "tombstone only" {
					require.NoError(t, feed.HandleEvent(s.ctx, orderedEvent(t, revs[0], "")))
					s.bound(t, revs[0])
				}
				if scenario == "endpoint only" {
					owner := feed.userService.(accountOwner)
					ctx, release, err := owner.BeginDiscovery(s.ctx, debouncedUserDID)
					require.NoError(t, err)
					require.NoError(t, owner.RecordEndpoint(ctx, &identity.DeclaredIdentity{DID: debouncedUserDID, PDSURL: trustedBridgePDS}, false))
					release()
				}
				require.ErrorIs(t, feed.HandleEvent(s.ctx, event), errRedriveDeferred)
				s.noDiscovery(t)
				assert.Zero(t, fresh.calls)
				var route string
				require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT COALESCE((SELECT pds_url FROM account_identities WHERE did=$1),'')`, debouncedUserDID).Scan(&route))
				if scenario == "endpoint only" {
					assert.Equal(t, movedProfilePDS, route)
				} else {
					assert.Zero(t, fresh.reads.Load())
					assert.Empty(t, route)
				}
				return
			}
			s.seed(t, users.IndexSourceAccount)
			_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
			require.NoError(t, err)
			initial := s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true)
			switch scenario {
			case "unconfirmed origin":
				fresh.document.PDSURL = trustedBridgePDS
				s.initialize(t, current)
				require.NoError(t, feed.HandleEvent(s.ctx, event))
				assert.Equal(t, int32(1), fresh.reads.Load(), "only the route check should run for a mismatched profile")
				assert.Zero(t, fresh.calls)
				assert.Equal(t, initial, s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true))
				assert.Equal(t, "B", s.row(t).DisplayName)
				return
			case "outage":
				fresh.documentErr = context.DeadlineExceeded
			case "missing endpoint":
				fresh.document.PDSURL = ""
			case "other DID":
				fresh.document.DID = "did:plc:other"
			case "unchanged":
				fresh.document.PDSURL = trustedBridgePDS
			case "rename":
				fresh.document.DeclaredHandle, fresh.document.PDSURL = "renamed.tdpl.io", trustedBridgePDS
			case "write failure":
				_, err = s.db.ExecContext(s.ctx, `ALTER TABLE users ADD CONSTRAINT reject_route CHECK (pds_url <> 'https://second.tdpl.io')`)
				require.NoError(t, err)
			}
			err = feed.HandleEvent(s.ctx, event)
			assert.Positive(t, fresh.reads.Load(), "known DID must still consult its document")
			assert.Zero(t, fresh.calls)
			s.empty(t)
			s.bound(t, "")
			if scenario == "unchanged" {
				require.ErrorIs(t, err, ErrUnresolvedReference)
				require.ErrorIs(t, err, errRedriveDeferred)
				require.Greater(t, s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true), initial)
				return
			}
			if scenario == "rename" {
				require.ErrorIs(t, err, errRedriveDeferred)
				s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, false)
				return
			}
			assert.Equal(t, initial, s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true))
			if scenario == "write failure" {
				require.ErrorContains(t, err, "reject_route")
				require.NotErrorIs(t, err, ErrUnresolvedReference)
				_, err = s.db.ExecContext(s.ctx, `ALTER TABLE users DROP CONSTRAINT reject_route`)
				require.NoError(t, err)
				require.ErrorIs(t, feed.HandleEvent(s.ctx, event), errRedriveDeferred)
				s.checkProfileRoute(t, movedProfilePDS, bridgedHandle, false)
			} else {
				require.ErrorIs(t, err, ErrUnresolvedReference)
			}
		})
	}
}

func TestProfileBackoffFences(t *testing.T) {
	for _, scenario := range []string{"refresh first", "refresh last", "reinstate first", "reinstate last"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAuthorHydration)
			_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
			require.NoError(t, err)
			event := orderedEvent(t, testkit.TID(), "A")
			profile := func(pause func(context.Context)) error {
				fresh := &profileLookup{independentDocument: freshBridgeAnswers(), pause: pause}
				fresh.document.PDSURL = movedProfilePDS
				feed := s.feed(fresh)
				feed.identityRefreshFailures.recordFailure(debouncedUserDID)
				return feed.HandleEvent(s.ctx, event)
			}
			refresh := func(pause func(context.Context)) error {
				feed := s.feed(&profileLookup{independentDocument: freshBridgeAnswers(), pause: pause})
				WithUserIdentityRefreshLock(&passThroughIdentityRefreshLock{})(feed)
				_, err := feed.RefreshUserHandle(s.ctx, debouncedUserDID)
				return err
			}
			reinstate := func() {
				t.Helper()
				require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
				s.login(t)
			}
			if scenario == "refresh last" {
				finish := pausedProfile(t, refresh)
				require.ErrorIs(t, profile(nil), errRedriveDeferred)
				winner := s.checkProfileRoute(t, movedProfilePDS, bridgedHandle, false)
				require.ErrorIs(t, finish(), ErrUnresolvedReference)
				assert.Equal(t, winner, s.checkProfileRoute(t, movedProfilePDS, bridgedHandle, false))
			} else {
				finish := pausedProfile(t, profile)
				switch scenario {
				case "refresh first":
					require.NoError(t, refresh(nil))
				case "reinstate first":
					reinstate()
				case "reinstate last":
					require.ErrorIs(t, finish(), errRedriveDeferred)
					s.checkProfileRoute(t, movedProfilePDS, bridgedHandle, false)
					reinstate()
				}
				winner := s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true)
				if scenario != "reinstate last" {
					require.ErrorIs(t, finish(), ErrUnresolvedReference)
					assert.Equal(t, winner, s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true))
				}
			}
			s.empty(t)
			s.bound(t, "")
		})
	}
}
