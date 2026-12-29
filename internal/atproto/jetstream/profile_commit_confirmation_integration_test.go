//go:build integration

package jetstream

import (
	"context"
	"net/http"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func unavailableProfile() *http.Client {
	return &http.Client{Transport: didVerificationTransport(func(*http.Request) (*http.Response, error) {
		return didVerificationResponse(http.StatusServiceUnavailable, `{"error":"Unavailable"}`), nil
	})}
}

func (s orderedProfiles) initialize(t *testing.T, event *JetstreamEvent) {
	t.Helper()
	applied, err := users.InitializeProfile(s.ctx, currentProfile(event, nil), s.repo, debouncedUserDID, trustedBridgePDS, false)
	require.NoError(t, err)
	require.NotNil(t, applied)
	require.Equal(t, event.Commit.Record["displayName"], s.row(t).DisplayName)
	require.Empty(t, s.row(t).Origin)
}

func TestOrderedProfileGuard(t *testing.T) {
	for _, scenario := range []string{"live edit", "delayed delete", "delete outage", "edit outage", "delete during edit", "edit during delete", "move during edit", "move during delete"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			source := users.IndexSourceAccount
			if scenario == "live edit" {
				source = users.IndexSourceAuthorHydration
			}
			s.seed(t, source)
			rev := increasingTIDs(t, 6)
			a18 := orderedEvent(t, rev[3], "A")
			a18.Commit.Record["avatar"] = profileBlob(profileAvatarA)
			s.initialize(t, a18)
			require.Equal(t, profileAvatarA, s.row(t).AvatarCID)
			b25 := orderedEvent(t, rev[4], "B")
			del := orderedEvent(t, rev[1], "")
			current := func(event *JetstreamEvent) *UserEventConsumer {
				return s.feed(nil, users.WithProfileBackfill(currentProfile(event, nil)))
			}
			switch scenario {
			case "live edit":
				b25.TimeUS = time.Now().Add(-time.Hour).UnixMicro()
				require.NoError(t, current(b25).HandleEvent(s.ctx, b25))
				require.Equal(t, "B", s.row(t).DisplayName)
				assert.Equal(t, users.IndexSourceAccount, s.row(t).IndexSource)
				assert.Empty(t, s.row(t).AvatarCID)
				for _, ref := range readProfileBlobRows(t, s.db, orderedURI) {
					assert.False(t, ref.active)
				}
				// B12 has exactly B25's bytes. Even B25 matching the PDS cannot
				// date them or make an unconfirmed subsequent event authoritative.
				for _, event := range []*JetstreamEvent{orderedEvent(t, rev[0], "A"), orderedEvent(t, rev[1], "B"), orderedEvent(t, rev[5], "C")} {
					require.NoError(t, current(b25).HandleEvent(s.ctx, event))
					assert.Equal(t, "B", s.row(t).DisplayName)
					s.bound(t, "")
				}
			case "delayed delete":
				require.NoError(t, current(a18).HandleEvent(s.ctx, del))
				assert.Equal(t, "A", s.row(t).DisplayName)
				assert.Equal(t, profileAvatarA, s.row(t).AvatarCID)
				s.bound(t, rev[1])
				require.NoError(t, current(a18).HandleEvent(s.ctx, orderedEvent(t, rev[2], "obsolete")))
				assert.Equal(t, "A", s.row(t).DisplayName)
				s.bound(t, rev[1])
			case "delete outage", "edit outage":
				event := b25
				if scenario == "delete outage" {
					event = del
				}
				require.ErrorIs(t, s.feed(nil, users.WithProfileBackfill(unavailableProfile())).HandleEvent(s.ctx, event), ErrUnresolvedReference)
				assert.Equal(t, "A", s.row(t).DisplayName)
				if event == del {
					require.NoError(t, current(nil).HandleEvent(s.ctx, del))
					s.empty(t)
					s.bound(t, rev[1])
				} else {
					require.NoError(t, current(b25).HandleEvent(s.ctx, b25))
					assert.Equal(t, "B", s.row(t).DisplayName)
				}
			default:
				event, answer := b25, b25
				if scenario == "edit during delete" || scenario == "move during delete" {
					event, answer = del, nil
				}
				finish := pausedProfile(t, func(pause func(context.Context)) error {
					return s.feed(nil, users.WithProfileBackfill(currentProfile(answer, pause))).HandleEvent(s.ctx, event)
				})
				switch scenario {
				case "delete during edit":
					require.NoError(t, current(nil).HandleEvent(s.ctx, orderedEvent(t, rev[5], "")))
				case "edit during delete":
					require.NoError(t, current(b25).HandleEvent(s.ctx, b25))
				default:
					_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, "moved.example.com", untrustedPDS)
					require.NoError(t, err)
				}
				if err := finish(); err != nil {
					require.ErrorIs(t, err, ErrUnresolvedReference)
				}
				switch scenario {
				case "delete during edit":
					s.empty(t)
					s.bound(t, rev[5])
				case "edit during delete":
					assert.Equal(t, "B", s.row(t).DisplayName)
				default:
					assert.Equal(t, "A", s.row(t).DisplayName)
					assert.Equal(t, untrustedPDS, s.row(t).PDSURL)
				}
			}
		})
	}
}

func (s orderedProfiles) login(t *testing.T) {
	t.Helper()
	require.NoError(t, s.feed(nil).userService.IndexAuthenticatedUser(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS))
	s.empty(t)
}

func TestOrderedProfileMarkedDelete(t *testing.T) {
	for _, state := range []string{"erased", "marked user"} {
		t.Run(state, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 3)
			a := orderedEvent(t, rev[0], "A")
			a.Commit.Record["avatar"] = profileBlob(profileAvatarA)
			require.NoError(t, s.feed(nil).HandleEvent(s.ctx, a))
			if state == "erased" {
				require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
			} else {
				_, err := s.db.ExecContext(s.ctx, `WITH removed AS (DELETE FROM account_identities WHERE did=$1 RETURNING did) INSERT INTO deleted_accounts(did) SELECT did FROM removed`, debouncedUserDID)
				require.NoError(t, err)
			}
			require.NoError(t, s.feed(nil).HandleEvent(s.ctx, orderedEvent(t, rev[2], "")))
			s.bound(t, rev[2])
			var marked, identified bool
			require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT EXISTS(SELECT FROM deleted_accounts WHERE did=$1), EXISTS(SELECT FROM account_identities WHERE did=$1)`, debouncedUserDID).Scan(&marked, &identified))
			assert.True(t, marked)
			assert.False(t, identified)
			if state == "marked user" {
				s.empty(t)
				return
			}
			_, err := s.repo.GetByDID(s.ctx, debouncedUserDID)
			require.ErrorIs(t, err, users.ErrUserNotFound)
			s.login(t)
			stale := orderedEvent(t, rev[1], "B")
			client := currentProfile(stale, nil)
			require.NoError(t, s.feed(nil, users.WithProfileBackfill(client)).HandleEvent(s.ctx, stale))
			applied, err := users.InitializeProfile(s.ctx, client, s.repo, debouncedUserDID, trustedBridgePDS, false)
			require.NoError(t, err)
			assert.Nil(t, applied)
			s.empty(t)
			s.bound(t, rev[2])
		})
	}
}

func TestOrderedProfileReturn(t *testing.T) {
	for _, scenario := range []string{"initialize", "tombstone", "confirmation", "budget", "parent deadline"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 2)
			a := orderedEvent(t, rev[0], "A")
			require.NoError(t, s.feed(nil).HandleEvent(s.ctx, a))
			if scenario == "tombstone" {
				require.NoError(t, s.feed(nil).HandleEvent(s.ctx, orderedEvent(t, rev[1], "")))
			}
			require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
			s.login(t)
			switch scenario {
			case "initialize":
				s.initialize(t, a)
			case "tombstone":
				applied, err := users.InitializeProfile(s.ctx, currentProfile(a, nil), s.repo, debouncedUserDID, trustedBridgePDS, false)
				require.NoError(t, err)
				assert.Nil(t, applied)
				s.empty(t)
				s.bound(t, rev[1])
				return
			case "confirmation":
				stale := orderedEvent(t, rev[1], "B")
				feed := s.feed(nil, users.WithProfileBackfill(currentProfile(a, nil)))
				require.NoError(t, feed.HandleEvent(s.ctx, stale))
				s.empty(t)
				s.bound(t, rev[0])
				require.ErrorIs(t, s.feed(nil, users.WithProfileBackfill(unavailableProfile())).HandleEvent(s.ctx, a), ErrUnresolvedReference)
				s.empty(t)
				s.bound(t, rev[0])
				require.NoError(t, feed.HandleEvent(s.ctx, a))
				assert.Equal(t, "lemmy.world", s.row(t).Origin)
			default:
				ctx := s.ctx
				if scenario == "parent deadline" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
				}
				parent, _ := ctx.Deadline()
				var response, verification time.Time
				client := currentProfile(a, func(fetch context.Context) {
					deadline, ok := fetch.Deadline()
					assert.True(t, ok && !deadline.After(parent) && deadline.Before(time.Now().Add(10*time.Second)))
					response = time.Now()
				})
				fresh := &profileLookup{independentDocument: freshBridgeAnswers(), skipBeforePause: 1, pause: func(lookup context.Context) {
					verification, _ = lookup.Deadline()
				}}
				require.NoError(t, s.feed(fresh, users.WithProfileBackfill(client)).HandleEvent(ctx, a))
				require.False(t, response.IsZero())
				// Compare the actual deadlines rather than stalling a PDS for six seconds.
				if scenario == "budget" {
					assert.False(t, verification.Before(response.Add(identityResolveTimeout)), "confirmation consumed identity time")
				}
				assert.False(t, verification.IsZero() || verification.After(parent) || verification.After(time.Now().Add(identityResolveTimeout)))
			}
			assert.Equal(t, "A", s.row(t).DisplayName)
			s.bound(t, rev[0])
		})
	}
}

func TestOrderedProfileOriginRejection(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	rev := increasingTIDs(t, 2)
	require.NoError(t, s.feed(nil).HandleEvent(s.ctx, orderedEvent(t, rev[0], "A")))
	require.Equal(t, "lemmy.world", s.row(t).Origin)
	fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
	fresh.document.DeclaredHandle = "outside.example.com"
	fresh.identities[debouncedUserDID].Handle = fresh.document.DeclaredHandle
	b := orderedEvent(t, rev[1], "B")
	for range 2 {
		assert.NoError(t, s.feed(fresh).HandleEvent(s.ctx, b))
	}
	row := s.row(t)
	assert.Equal(t, "B", row.DisplayName)
	assert.Equal(t, [4]string{}, [4]string{row.Origin, row.OriginUsername, row.OriginURL, row.OriginSoftware})
	s.bound(t, rev[1])
}

func TestOrderedProfilePromotion(t *testing.T) {
	for _, scenario := range []struct {
		name                               string
		collision, guarded, changed, plain bool
	}{
		{name: "invalid native"},
		{name: "colliding native", collision: true},
		{name: "guarded invalid native", guarded: true},
		{name: "guarded colliding native", guarded: true, collision: true},
		{name: "changed after collision", guarded: true, collision: true, changed: true},
		{name: "plain collision move", collision: true, plain: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAuthorHydration)
			_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
			require.NoError(t, err)
			const nativeHandle = "claimed.example.net"
			fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
			fresh.document.PDSURL, fresh.document.DeclaredHandle = untrustedPDS, nativeHandle
			verified := fresh.identities[debouncedUserDID]
			verified.PDSURL, verified.Handle = untrustedPDS, identity.InvalidHandle
			if scenario.collision {
				verified.Handle = nativeHandle
				_, err = s.repo.Create(s.ctx, &users.User{DID: fixtures.DID("nativeholder"), Handle: nativeHandle, PDSURL: untrustedPDS})
				require.NoError(t, err)
			}
			rev := increasingTIDs(t, 3)
			event := orderedEvent(t, rev[1], "A")
			if scenario.plain {
				event = plainProfile(t, rev[1], "A")
			}
			if scenario.guarded {
				s.initialize(t, plainProfile(t, rev[0], "protected"))
				_, err = s.db.ExecContext(s.ctx, `UPDATE users SET origin='prior.example' WHERE did=$1`, debouncedUserDID)
				require.NoError(t, err)
			}
			before := s.progress(t)
			// The first confirmation cannot authorize a second projection after a collision.
			current := event
			different := orderedEvent(t, rev[2], "B")
			client := &http.Client{Transport: didVerificationTransport(func(req *http.Request) (*http.Response, error) {
				answer := current
				if scenario.changed {
					current = different
				}
				return currentProfileAt(untrustedPDS, answer, nil).Transport.RoundTrip(req)
			})}
			feed := s.feed(fresh, users.WithProfileBackfill(client))
			require.NoError(t, feed.HandleEvent(s.ctx, event))
			version := s.checkProfileRoute(t, untrustedPDS, bridgedHandle, false)
			if scenario.changed {
				assert.Equal(t, before, s.progress(t))
				assert.Equal(t, "protected", s.row(t).DisplayName)
				assert.Equal(t, "prior.example", s.row(t).Origin)
				assert.Equal(t, users.IndexSourceAuthorHydration, s.row(t).IndexSource)
				return
			}
			checkText := func() {
				t.Helper()
				row := s.row(t)
				assert.Equal(t, users.IndexSourceAccount, row.IndexSource)
				assert.Equal(t, "A", row.DisplayName)
				assert.Equal(t, [4]string{}, [4]string{row.Origin, row.OriginUsername, row.OriginURL, row.OriginSoftware})
			}
			checkText()
			applied := s.progress(t)
			if scenario.guarded {
				outage := s.feed(fresh, users.WithProfileBackfill(unavailableProfile()))
				require.ErrorIs(t, outage.HandleEvent(s.ctx, event), ErrUnresolvedReference)
				assert.Equal(t, applied, s.progress(t))
			}
			require.NoError(t, feed.HandleEvent(s.ctx, event))
			if scenario.guarded {
				require.NoError(t, feed.HandleEvent(s.ctx, orderedEvent(t, rev[0], "B")))
				assert.True(t, s.progress(t).Guarded())
				assert.Empty(t, s.progress(t).Completed)
				s.bound(t, "")
			} else {
				assert.Equal(t, rev[1], applied.Completed)
				assert.Equal(t, applied, s.progress(t))
				s.bound(t, rev[1])
			}
			assert.Equal(t, version, s.checkProfileRoute(t, untrustedPDS, bridgedHandle, false))
			checkText()
		})
	}
	for _, scenario := range []string{"off domain", "collision", "unverified", "guarded collision", "guarded unverified"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			want := "prior.example.com"
			_, err := s.repo.Create(s.ctx, &users.User{DID: debouncedUserDID, Handle: want, PDSURL: trustedBridgePDS, IndexSource: users.IndexSourceAuthorHydration})
			require.NoError(t, err)
			fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
			event := orderedEvent(t, testkit.TID(), "A")
			if scenario == "off domain" {
				want = "outside.example.com"
				fresh.document.DeclaredHandle = want
				fresh.identities[debouncedUserDID].Handle = want
			} else {
				event.Commit.Record = map[string]any{"displayName": "A"}
				if scenario == "collision" || scenario == "guarded collision" {
					_, err = s.repo.Create(s.ctx, &users.User{DID: fixtures.DID("previousholder"), Handle: bridgedHandle, PDSURL: trustedBridgePDS})
					require.NoError(t, err)
				} else {
					fresh.identities[debouncedUserDID].Handle = identity.InvalidHandle
				}
			}
			wantBound := event.Commit.Rev
			if scenario == "guarded collision" || scenario == "guarded unverified" {
				s.initialize(t, plainProfile(t, testkit.TID(), "prior"))
				require.Equal(t, users.IndexSourceAuthorHydration, s.row(t).IndexSource)
				event = plainProfile(t, testkit.TID(), "A")
				wantBound = ""
				feed := s.feed(fresh, users.WithProfileBackfill(currentProfile(event, nil)))
				if err := feed.HandleEvent(s.ctx, event); err != nil {
					assert.ErrorIs(t, err, ErrUnresolvedReference)
					assert.NoError(t, feed.HandleEvent(s.ctx, event))
				}
			} else {
				require.NoError(t, s.feed(fresh).HandleEvent(s.ctx, event))
			}
			row := s.row(t)
			assert.Equal(t, want, row.Handle)
			assert.Equal(t, users.IndexSourceAccount, row.IndexSource)
			assert.Equal(t, "A", row.DisplayName)
			assert.Equal(t, [4]string{}, [4]string{row.Origin, row.OriginUsername, row.OriginURL, row.OriginSoftware})
			s.bound(t, wantBound)
		})
	}
}
