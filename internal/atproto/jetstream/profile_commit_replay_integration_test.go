//go:build integration

package jetstream

import (
	"context"
	"errors"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (s orderedProfiles) hold(t *testing.T, event *JetstreamEvent) func() error {
	t.Helper()
	return pausedProfile(t, func(pause func(context.Context)) error {
		return s.feed(&profileLookup{independentDocument: freshBridgeAnswers(), pause: pause}).HandleEvent(s.ctx, event)
	})
}

const movedProfilePDS = "https://second.tdpl.io"

func (s orderedProfiles) movingProfile(fresh *profileLookup, current *JetstreamEvent, pause func(context.Context)) *UserEventConsumer {
	fresh.document.PDSURL, fresh.identities[debouncedUserDID].PDSURL = movedProfilePDS, movedProfilePDS
	feed := s.feed(fresh, users.WithProfileBackfill(currentProfileAt(movedProfilePDS, current, pause)))
	WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS, movedProfilePDS}))(feed)
	return feed
}

type pauseAfterPromotion struct {
	users.UserService
	profileOwner
	pause func(context.Context)
}

func (s pauseAfterPromotion) PreparePromotion(ctx context.Context, did string) (*identity.Identity, *identity.DeclaredIdentity, error) {
	proof, routed, err := s.profileOwner.PreparePromotion(ctx, did)
	s.pause(ctx)
	return proof, routed, err
}

func TestProfileRouteFences(t *testing.T) {
	const outside = "outside.example.org"
	for _, mode := range []string{"expired", "refresh", "refresh last", "reinstate", "reinstate last", "restart refresh", "restart refresh contradicted", "restart refresh missing record", "restart refresh unchanged off domain", "restart reinstate", "restart delete"} {
		t.Run(mode, func(t *testing.T) {
			s := orderedStore(t)
			rev := increasingTIDs(t, 3)
			event := orderedEvent(t, rev[1], "A")
			if mode == "expired" {
				finish := s.hold(t, event)
				_, err := s.db.ExecContext(s.ctx, `UPDATE account_discoveries SET expires_at=statement_timestamp() WHERE did=$1`, debouncedUserDID)
				require.NoError(t, err)
				require.ErrorIs(t, finish(), ErrUnresolvedReference)
				s.noDiscovery(t)
				s.bound(t, "")
				var count int
				require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT count(*) FROM account_identities WHERE did=$1`, debouncedUserDID).Scan(&count))
				require.Zero(t, count)
				return
			}
			s.seed(t, users.IndexSourceAuthorHydration)
			refresh := func() {
				t.Helper()
				_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
				require.NoError(t, err)
			}
			refresh()
			s.initialize(t, plainProfile(t, rev[0], "protected"))
			fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
			offDomain := mode == "restart refresh contradicted" || mode == "restart refresh missing record" || mode == "restart refresh unchanged off domain"
			restart := offDomain || mode == "restart refresh" || mode == "restart reinstate" || mode == "restart delete"
			finish := pausedProfile(t, func(pause func(context.Context)) error {
				if restart {
					fresh.document.DeclaredHandle = outside
					fresh.identities[debouncedUserDID].Handle = identity.InvalidHandle
					current := event
					if mode == "restart refresh missing record" {
						current = nil
					}
					feed := s.feed(fresh, users.WithProfileBackfill(currentProfile(current, nil)))
					feed.userService = pauseAfterPromotion{feed.userService, feed.userService.(profileOwner), pause}
					return feed.HandleEvent(s.ctx, event)
				}
				return s.movingProfile(fresh, nil, pause).HandleEvent(s.ctx, event)
			})
			last := mode == "refresh last" || mode == "reinstate last"
			if last {
				require.NoError(t, finish())
				s.checkProfileRoute(t, movedProfilePDS, bridgedHandle, false)
			}
			if offDomain {
				// The restart observes the declaration after a verified refresh at the same URL.
				s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, false)
				handle := bridgedHandle
				if mode == "restart refresh unchanged off domain" {
					handle = outside
				}
				_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, handle, trustedBridgePDS)
				require.NoError(t, err)
				s.checkProfileRoute(t, trustedBridgePDS, handle, true)
				winner, progress := s.row(t), s.progress(t)
				require.NoError(t, finish())
				s.checkProfileRoute(t, trustedBridgePDS, handle, handle == outside)
				if mode == "restart refresh missing record" {
					require.Equal(t, winner, s.row(t))
					require.Equal(t, progress, s.progress(t))
					return
				}
				row := s.row(t)
				require.Equal(t, "A", row.DisplayName)
				require.Empty(t, row.Origin)
				require.Equal(t, users.IndexSourceAccount, row.IndexSource)
				s.bound(t, "")
				return
			}
			switch mode {
			case "reinstate", "reinstate last", "restart reinstate":
				require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
				s.login(t)
			case "restart delete":
				s.deliverCurrent(t, orderedEvent(t, rev[2], ""), nil)
				require.NoError(t, finish())
				s.empty(t)
				s.bound(t, rev[2])
				return
			default:
				refresh()
				fresh.document.DeclaredHandle = bridgedHandle
			}
			version := s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true)
			winner, progress := s.row(t), s.progress(t)
			if !last {
				err := finish()
				if mode == "restart reinstate" {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, ErrUnresolvedReference)
				}
			}
			require.Equal(t, version, s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true))
			require.Equal(t, winner, s.row(t))
			require.Equal(t, progress, s.progress(t))
		})
	}
}

func TestProfileRouteDeleteRace(t *testing.T) {
	for _, mode := range []string{"exact", "origin only", "unguarded", "rejection", "endpoint only", "first discovery", "rollback", "retained delete", "update first"} {
		t.Run(mode, func(t *testing.T) {
			s := orderedStore(t)
			rev := increasingTIDs(t, 3)
			update, del := orderedEvent(t, rev[1], "A"), orderedEvent(t, rev[2], "")
			current := update
			guarded := false
			source := users.IndexSourceAuthorHydration
			switch mode {
			case "endpoint only":
				_, err := s.db.ExecContext(s.ctx, `INSERT INTO account_identities(did,handle,pds_url) VALUES($1,'',$2)`, debouncedUserDID, trustedBridgePDS)
				require.NoError(t, err)
			case "first discovery":
				s.deliverCurrent(t, orderedEvent(t, rev[0], ""), nil)
			default:
				if mode == "rejection" {
					source = users.IndexSourceAccount
				}
				s.seed(t, source)
				_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
				require.NoError(t, err)
				guarded = mode != "unguarded" && mode != "rejection"
				if guarded {
					s.initialize(t, plainProfile(t, rev[0], "protected"))
				}
			}
			if mode == "origin only" {
				current = orderedEvent(t, rev[2], "different text")
			}
			finish := pausedProfile(t, func(pause func(context.Context)) error {
				fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
				if !guarded {
					fresh.pause = pause
				}
				if mode == "rejection" {
					fresh.document.DeclaredHandle = "outside.example.org"
				}
				return s.movingProfile(fresh, current, pause).HandleEvent(s.ctx, update)
			})
			if mode == "update first" {
				require.NoError(t, finish())
				s.checkProfileRoute(t, movedProfilePDS, bridgedHandle, true)
				require.Equal(t, "lemmy.world", s.row(t).Origin)
				require.Equal(t, "A", s.row(t).DisplayName)
				require.NoError(t, s.movingProfile(&profileLookup{independentDocument: freshBridgeAnswers()}, nil, nil).HandleEvent(s.ctx, del))
				s.empty(t)
				s.bound(t, rev[2])
				return
			}
			if mode == "retained delete" {
				s.deliverCurrent(t, orderedEvent(t, rev[0], ""), current)
				winner := s.progress(t)
				require.True(t, winner.LiveAfterDelete)
				require.ErrorIs(t, finish(), ErrUnresolvedReference)
				s.checkProfileRoute(t, movedProfilePDS, bridgedHandle, false)
				require.Equal(t, winner, s.progress(t))
				require.Equal(t, "protected", s.row(t).DisplayName)
				require.NoError(t, s.movingProfile(&profileLookup{independentDocument: freshBridgeAnswers()}, update, nil).HandleEvent(s.ctx, update))
				require.Equal(t, "A", s.row(t).DisplayName)
				return
			}
			s.deliverCurrent(t, del, nil)
			winner := s.progress(t)
			require.Equal(t, rev[2], winner.Revision)
			if mode == "rollback" {
				_, err := s.db.ExecContext(s.ctx, `ALTER TABLE users ADD CONSTRAINT reject_move CHECK (pds_url <> 'https://second.tdpl.io')`)
				require.NoError(t, err)
				err = finish()
				require.ErrorContains(t, err, "reject_move")
				require.NotErrorIs(t, err, ErrUnresolvedReference)
				s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true)
				require.Equal(t, winner, s.progress(t))
				return
			}
			require.NoError(t, finish())
			stale := &profileLookup{independentDocument: freshBridgeAnswers()}
			require.NoError(t, s.feed(stale).HandleEvent(s.ctx, update))
			require.Zero(t, stale.reads.Load())
			require.Equal(t, winner, s.progress(t))
			if mode == "first discovery" || mode == "endpoint only" {
				var endpoint string
				require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT COALESCE((SELECT pds_url FROM account_identities WHERE did=$1),'')`, debouncedUserDID).Scan(&endpoint))
				if mode == "first discovery" {
					require.Empty(t, endpoint)
				} else {
					require.Equal(t, movedProfilePDS, endpoint)
				}
				s.noDiscovery(t)
				return
			}
			s.checkProfileRoute(t, movedProfilePDS, bridgedHandle, false)
			s.empty(t)
			require.Equal(t, source, s.row(t).IndexSource)
		})
	}
}

func (s orderedProfiles) noDiscovery(t *testing.T) {
	t.Helper()
	_, err := s.repo.GetByDID(s.ctx, debouncedUserDID)
	require.ErrorIs(t, err, users.ErrUserNotFound)
	var claims int
	require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT count(*) FROM account_discoveries WHERE did=$1`, debouncedUserDID).Scan(&claims))
	require.Zero(t, claims)
}

func TestOrderedProfileDiscovery(t *testing.T) {
	for _, scenario := range []string{"A then B", "B then A", "A then delete", "delete then A", "delete before promotion", "move before origin", "handle and seen", "unknown native"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			rev := increasingTIDs(t, 2)
			a, b, del := orderedEvent(t, rev[0], "A"), orderedEvent(t, rev[1], "B"), orderedEvent(t, rev[1], "")
			a.TimeUS = time.Now().Add(-2 * time.Hour).UnixMicro()
			b.TimeUS = a.TimeUS + 1
			del.TimeUS = b.TimeUS
			switch scenario {
			case "unknown native":
				native := freshBridgeAnswers()
				native.document.PDSURL = untrustedPDS
				native.identities[debouncedUserDID].PDSURL = untrustedPDS
				require.NoError(t, s.feed(&profileLookup{independentDocument: native}).HandleEvent(s.ctx, b))
				_, err := s.repo.GetByDID(s.ctx, debouncedUserDID)
				require.ErrorIs(t, err, users.ErrUserNotFound)
				return
			case "handle and seen":
				s.seed(t, users.IndexSourceAccount)
				_, err := s.repo.UpdateHandle(s.ctx, debouncedUserDID, "previous.tdpl.io")
				require.NoError(t, err)
				_, err = s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
				require.NoError(t, err)
				_, err = s.db.ExecContext(s.ctx, `UPDATE users SET coves_profile_record_seen_at=now() WHERE did=$1`, debouncedUserDID)
				require.NoError(t, err)
				require.NoError(t, s.feed(nil).HandleEvent(s.ctx, b))
			case "move before origin":
				s.seed(t, users.IndexSourceAccount)
				b.TimeUS = time.Now().Add(time.Minute).UnixMicro()
				finish := s.hold(t, b)
				_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, "new.example.com", untrustedPDS)
				require.NoError(t, err)
				if err = finish(); err != nil {
					require.True(t, errors.Is(err, ErrUnresolvedReference) || errors.Is(err, users.ErrIdentityChanged), "%v", err)
				}
				row := s.row(t)
				assert.Empty(t, row.Origin)
				assert.Equal(t, untrustedPDS, row.PDSURL)
				assert.Equal(t, "new.example.com", row.Handle)
				return
			case "delete then A", "delete before promotion", "A then delete":
				if scenario == "delete before promotion" {
					s.seed(t, users.IndexSourceAuthorHydration)
				}
				finish := s.hold(t, a)
				if scenario == "A then delete" {
					require.NoError(t, finish())
					require.Equal(t, "A", s.row(t).DisplayName)
				}
				require.NoError(t, s.feed(nil).HandleEvent(s.ctx, del))
				if scenario != "A then delete" {
					require.NoError(t, finish())
				}
				s.bound(t, rev[1])
				if scenario == "delete then A" {
					_, err := s.repo.GetByDID(s.ctx, debouncedUserDID)
					assert.ErrorIs(t, err, users.ErrUserNotFound)
				} else {
					s.empty(t)
					if scenario == "delete before promotion" {
						assert.Equal(t, users.IndexSourceAuthorHydration, s.row(t).IndexSource)
					}
				}
				return
			default:
				finishA := s.hold(t, a)
				finishB := s.hold(t, b)
				if scenario == "A then B" {
					require.NoError(t, finishA())
					require.Equal(t, "A", s.row(t).DisplayName)
					if err := finishB(); err != nil {
						require.ErrorIs(t, err, ErrUnresolvedReference)
						require.NoError(t, s.feed(nil).HandleEvent(s.ctx, b))
					}
				} else {
					require.NoError(t, finishB())
					if err := finishA(); err != nil {
						require.ErrorIs(t, err, ErrUnresolvedReference)
						require.NoError(t, s.feed(nil).HandleEvent(s.ctx, a))
					}
				}
			}
			row := s.row(t)
			assert.Equal(t, "B", row.DisplayName)
			assert.Equal(t, "example.org", row.Origin)
			assert.Equal(t, "https://example.org/u/Alice_B", row.OriginURL)
			s.bound(t, rev[1])
		})
	}
}

func TestOrderedProfileReplay(t *testing.T) {
	for _, mode := range []string{"complete", "initialized"} {
		t.Run(mode, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 3)
			a10, b12, a18 := orderedEvent(t, rev[0], "A"), orderedEvent(t, rev[1], "B"), orderedEvent(t, rev[2], "A")
			require.Equal(t, a10.Commit.CID, a18.Commit.CID)
			client := currentProfile(a18, nil)
			wantBound := ""
			if mode == "complete" {
				require.NoError(t, s.feed(nil).HandleEvent(s.ctx, a18))
				wantBound = rev[2]
			} else {
				applied, err := users.InitializeProfile(s.ctx, client, s.repo, debouncedUserDID, trustedBridgePDS, false)
				require.NoError(t, err)
				require.NotNil(t, applied)
			}
			before := s.row(t)
			require.Equal(t, "A", before.DisplayName)
			for _, event := range []*JetstreamEvent{a10, b12, orderedEvent(t, "", "B"), orderedEvent(t, "", "")} {
				require.NoError(t, s.feed(nil, users.WithProfileBackfill(client)).HandleEvent(s.ctx, event))
				got := s.row(t)
				assert.Equal(t, "A", got.DisplayName)
				assert.NotEqual(t, "example.org", got.Origin)
				s.bound(t, wantBound)
			}
			if mode == "complete" {
				require.NoError(t, s.feed(nil).HandleEvent(s.ctx, a18))
				got := s.row(t)
				assert.Equal(t, before.UpdatedAt, got.UpdatedAt)
				assert.Equal(t, "lemmy.world", got.Origin)
			}
		})
	}
}

func TestOrderedProfileDeleteOverlap(t *testing.T) {
	for _, source := range []string{"backfill", "revisionless"} {
		for _, order := range []string{"delete first", "delete last"} {
			t.Run(source+"/"+order, func(t *testing.T) {
				s := orderedStore(t)
				s.seed(t, users.IndexSourceAccount)
				a, del := orderedEvent(t, "", "A"), orderedEvent(t, testkit.TID(), "")
				a.Commit.Record["avatar"] = profileBlob(profileAvatarA)
				var finish func() error
				if source == "backfill" {
					finish = pausedProfile(t, func(pause func(context.Context)) error {
						_, err := users.InitializeProfile(s.ctx, currentProfile(a, pause), s.repo, debouncedUserDID, trustedBridgePDS, false)
						return err
					})
				} else {
					finish = s.hold(t, a)
				}
				if order == "delete last" {
					require.NoError(t, finish())
					if source == "backfill" {
						require.Equal(t, "A", s.row(t).DisplayName)
					}
				}
				// A winning delete after unversioned content has current absence as evidence.
				require.NoError(t, s.feed(nil, users.WithProfileBackfill(currentProfile(nil, nil))).HandleEvent(s.ctx, del))
				if order == "delete first" {
					require.NoError(t, finish())
				}
				s.empty(t)
				require.NoError(t, s.feed(nil).HandleEvent(s.ctx, a))
				s.empty(t)
				s.bound(t, del.Commit.Rev)
			})
		}
	}
}

func TestOrderedProfileBackfillAcrossRetainedDelete(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
	s.login(t)
	rev := increasingTIDs(t, 3)
	old := plainProfile(t, rev[0], "obsolete")
	replacement := plainProfile(t, rev[2], "replacement")
	finish := pausedProfile(t, func(pause func(context.Context)) error {
		_, err := users.InitializeProfile(s.ctx, currentProfile(old, pause), s.repo, debouncedUserDID, trustedBridgePDS, false)
		return err
	})
	s.deliverCurrent(t, orderedEvent(t, rev[1], ""), replacement)
	require.True(t, s.progress(t).LiveAfterDelete)
	s.empty(t)
	s.bound(t, rev[1])
	require.NoError(t, finish())
	s.empty(t)
	s.initialize(t, replacement)
	s.bound(t, rev[1])
}

func TestLegacyProfileReplay(t *testing.T) {
	for _, mode := range []string{"identical", "origin only", "empty replacement"} {
		t.Run(mode, func(t *testing.T) {
			name := "A"
			s := legacyProfile(t, users.UpdateProfileInput{DisplayName: &name})
			rev := increasingTIDs(t, 3)
			a10, b12, a18 := orderedEvent(t, rev[0], "A"), orderedEvent(t, rev[1], "B"), orderedEvent(t, rev[2], "A")
			wantName, wantOrigin, originBound := "A", "lemmy.world", ""
			switch mode {
			case "identical":
				require.Equal(t, a18.Commit.CID, a10.Commit.CID)
			case "origin only":
				a10 = orderedEvent(t, rev[0], "older text")
				originBound = rev[0]
			case "empty replacement":
				for _, e := range []*JetstreamEvent{a10, a18} {
					e.Commit.Record = map[string]any{"$type": CovesProfileCollection}
					setProfileCID(t, e)
				}
				wantName, wantOrigin = "", ""
			}
			s.deliverCurrent(t, a10, a18)
			before := s.guardedProgress(t, "", originBound)
			assert.Equal(t, wantName, s.row(t).DisplayName)
			assert.Equal(t, wantOrigin, s.row(t).Origin)
			b12.TimeUS = time.Now().Add(time.Hour).UnixMicro()
			s.deliverCurrent(t, b12, a18)
			s.deliverCurrent(t, orderedEvent(t, "", "B"), a18)
			assert.Equal(t, before, s.progress(t))
			assert.Equal(t, wantName, s.row(t).DisplayName)
			assert.Equal(t, wantOrigin, s.row(t).Origin)
		})
	}
}

func TestOrderedProfileLegacy(t *testing.T) {
	for _, state := range []string{"incomplete", "deleted"} {
		t.Run(state, func(t *testing.T) {
			s := orderedStore(t)
			testkit.MigrateDownTo(t, s.db, 128)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 2)
			a, b := orderedEvent(t, rev[0], "A"), orderedEvent(t, rev[1], "B")
			previous := "A"
			if state == "deleted" {
				previous = ""
			}
			_, err := s.db.ExecContext(s.ctx, `UPDATE users SET display_name=$2 WHERE did=$1`, debouncedUserDID, previous)
			require.NoError(t, err)
			require.NoError(t, NewRevGate(s.db).Advance(s.ctx, orderedURI, rev[1]))
			testkit.MigrateUp(t, s.db)
			s.bound(t, rev[1])
			unavailable := s.feed(nil, users.WithProfileBackfill(currentProfile(nil, nil)))
			require.NoError(t, unavailable.HandleEvent(s.ctx, a))
			require.NoError(t, unavailable.HandleEvent(s.ctx, b))
			assert.Equal(t, previous, s.row(t).DisplayName)
			if state == "deleted" {
				require.NoError(t, unavailable.HandleEvent(s.ctx, orderedEvent(t, rev[1], "")))
				require.NoError(t, s.feed(nil, users.WithProfileBackfill(currentProfile(b, nil))).HandleEvent(s.ctx, b))
				s.empty(t)
			} else {
				require.NoError(t, s.feed(nil, users.WithProfileBackfill(currentProfile(b, nil))).HandleEvent(s.ctx, b))
				assert.Equal(t, "B", s.row(t).DisplayName)
				assert.Equal(t, "example.org", s.row(t).Origin)
			}
			s.bound(t, rev[1])
		})
	}
}

func TestOrderedProfileReinstatement(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	rev := increasingTIDs(t, 3)
	a := orderedEvent(t, rev[0], "A")
	require.NoError(t, s.feed(nil).HandleEvent(s.ctx, a))
	require.Equal(t, "A", s.row(t).DisplayName)
	finish := s.hold(t, orderedEvent(t, rev[1], "B"))
	require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
	s.bound(t, rev[0])
	require.NoError(t, s.feed(nil).userService.IndexAuthenticatedUser(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS))
	s.empty(t)
	if err := finish(); err != nil {
		require.True(t, errors.Is(err, users.ErrLifetimeChanged) || errors.Is(err, ErrUnresolvedReference), "%v", err)
	}
	s.empty(t)
	stale := orderedEvent(t, rev[2], "unseen before erasure")
	absent := s.feed(nil, users.WithProfileBackfill(currentProfile(nil, nil)))
	require.NoError(t, absent.HandleEvent(s.ctx, stale))
	require.NoError(t, absent.HandleEvent(s.ctx, a))
	s.empty(t)
	s.bound(t, rev[0])
	require.NoError(t, s.feed(nil, users.WithProfileBackfill(currentProfile(a, nil))).HandleEvent(s.ctx, a))
	assert.Equal(t, "A", s.row(t).DisplayName)
	assert.Equal(t, "lemmy.world", s.row(t).Origin)
	s.bound(t, rev[0])
}
