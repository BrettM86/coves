//go:build integration

package jetstream

import (
	"context"
	"database/sql"
	"testing"

	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (s orderedProfiles) deliverCurrent(t *testing.T, event, answer *JetstreamEvent) {
	t.Helper()
	require.NoError(t, s.feed(nil, users.WithProfileBackfill(currentProfile(answer, nil))).HandleEvent(s.ctx, event))
}

func (s orderedProfiles) progress(t *testing.T) users.ProfileProgress {
	t.Helper()
	store := s.repo.(interface {
		ProfileProgress(context.Context, string) (users.ProfileProgress, error)
	})
	p, err := store.ProfileProgress(s.ctx, debouncedUserDID)
	require.NoError(t, err)
	return p
}

func TestOriginRecoveryBackfill(t *testing.T) {
	for _, order := range []string{"A10 first", "B12 first"} {
		t.Run(order, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 5)
			a10, b12, a18 := orderedEvent(t, rev[0], "A"), orderedEvent(t, rev[1], "B"), orderedEvent(t, rev[3], "A")
			for _, event := range []*JetstreamEvent{a10, a18} {
				event.Commit.Record["description"] = "protected"
				avatar := profileBlob(profileAvatarA)
				avatar["size"] = float64(1) // same representation as decoded getRecord JSON
				event.Commit.Record["avatar"] = avatar
				setProfileCID(t, event)
			}
			require.Equal(t, a10.Commit.CID, a18.Commit.CID)
			s.initialize(t, a18)
			deliveries := []*JetstreamEvent{a10, b12}
			if order == "B12 first" {
				deliveries = []*JetstreamEvent{b12, a10}
			}
			for _, event := range deliveries {
				s.deliverCurrent(t, event, a18)
				assert.Equal(t, "A", s.row(t).DisplayName)
				assert.NotEqual(t, "example.org", s.row(t).Origin)
				s.bound(t, "") // 05: even exact A confirmation cannot date the backfill.
			}
			require.Equal(t, "lemmy.world", s.row(t).Origin)
			// Different CIDs and three distinct names. Only the origin agrees.
			delayed, current := orderedEvent(t, rev[2], "delayed"), orderedEvent(t, rev[4], "remote")
			for _, event := range []*JetstreamEvent{delayed, current} {
				event.Commit.Record["origin"] = "Social.Example"
				event.Commit.Record["originSoftware"] = "  PiEFeD "
				event.Commit.Record["originUrl"] = "https://other.example/u/alice"
				setProfileCID(t, event)
			}
			s.deliverCurrent(t, delayed, current)
			row := s.row(t)
			assert.Equal(t, [4]string{"social.example", "Alice_B", "", "piefed"}, [4]string{row.Origin, row.OriginUsername, row.OriginURL, row.OriginSoftware})
			assert.Equal(t, [3]string{"A", "protected", profileAvatarA}, [3]string{row.DisplayName, row.Description, row.AvatarCID})
			refs := readProfileBlobRows(t, s.db, orderedURI)
			require.Len(t, refs, 1)
			assert.True(t, refs[0].active)
			assert.Equal(t, profileAvatarA, refs[0].blobCID)
			p := s.progress(t)
			assert.Empty(t, p.Completed)
			assert.True(t, p.Guarded())
			assert.Contains(t, []string{"", rev[2]}, p.Revision, "only the partial delivery has an order")
			// A later delivery is not independently ordered against the text.
			s.deliverCurrent(t, a18, current)
			assert.Equal(t, "social.example", s.row(t).Origin)
			assert.Equal(t, "protected", s.row(t).Description)
		})
	}
}

// A returned account requires confirmation but has no unversioned text.
// Unlike a backfill, an independently delivered full B can complete its gate.
func returnedBridge(t *testing.T) orderedProfiles {
	t.Helper()
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
	s.login(t)
	return s
}

func TestOriginRecoveryProgress(t *testing.T) {
	for _, scenario := range []string{"complete", "delete", "replacement"} {
		t.Run(scenario, func(t *testing.T) {
			s := returnedBridge(t)
			rev := increasingTIDs(t, 5)
			a, b := orderedEvent(t, rev[1], "A"), orderedEvent(t, rev[2], "B")
			current := orderedEvent(t, rev[3], "B")
			current.Commit.Record["displayName"] = "not delivered"
			setProfileCID(t, current)
			s.deliverCurrent(t, b, current)
			assert.Empty(t, s.progress(t).Completed)
			assert.Empty(t, s.row(t).DisplayName)
			require.Equal(t, "example.org", s.row(t).Origin)
			// Even plausible current answers cannot reopen older deliveries.
			s.deliverCurrent(t, a, orderedEvent(t, rev[3], "other A"))
			s.deliverCurrent(t, a, a)
			s.deliverCurrent(t, orderedEvent(t, rev[0], ""), nil)
			s.deliverCurrent(t, orderedEvent(t, "", "A"), a)
			// Both cmd/backfill-profiles and the background path call this writer.
			applied, err := users.InitializeProfile(s.ctx, currentProfile(a, nil), s.repo, debouncedUserDID, trustedBridgePDS, false)
			require.NoError(t, err)
			assert.Nil(t, applied)
			assert.Equal(t, "example.org", s.row(t).Origin)
			assert.Empty(t, s.row(t).DisplayName)
			switch scenario {
			case "complete":
				s.deliverCurrent(t, b, b)
				s.deliverCurrent(t, b, current)
				s.bound(t, rev[2])
				assert.Equal(t, rev[2], s.progress(t).Completed)
				assert.Equal(t, "B", s.row(t).DisplayName)
				assert.Equal(t, "example.org", s.row(t).Origin)
			case "delete":
				s.deliverCurrent(t, orderedEvent(t, rev[4], ""), nil)
				s.deliverCurrent(t, b, current)
				s.empty(t)
				s.bound(t, rev[4])
			case "replacement":
				plain := plainProfile(t, rev[4], "replacement")
				s.deliverCurrent(t, plain, plain)
				s.deliverCurrent(t, b, current)
				s.bound(t, rev[4])
				row := s.row(t)
				assert.Equal(t, "replacement", row.DisplayName)
				assert.Equal(t, [4]string{}, [4]string{row.Origin, row.OriginUsername, row.OriginURL, row.OriginSoftware})
			}
		})
	}
}

func TestOriginRecoveryOverlap(t *testing.T) {
	for _, other := range []string{"older partial", "older full", "older delete", "same full", "newer delete"} {
		t.Run(other, func(t *testing.T) {
			for _, partialFirst := range []bool{true, false} {
				s := returnedBridge(t)
				rev := increasingTIDs(t, 4)
				b := orderedEvent(t, rev[1], "B")
				answer := orderedEvent(t, rev[2], "B")
				answer.Commit.Record["displayName"] = "different text"
				setProfileCID(t, answer)
				event := orderedEvent(t, rev[0], "A")
				proof := event
				wantText, wantOrigin := "", "example.org"
				switch other {
				case "older partial":
					proof = orderedEvent(t, rev[2], "other A")
				case "older full":
					if !partialFirst {
						wantText = "A"
					}
				case "older delete":
					event, proof = orderedEvent(t, rev[0], ""), nil
				case "same full":
					event, proof, wantText = b, b, "B"
				case "newer delete":
					event, proof, wantOrigin = orderedEvent(t, rev[3], ""), nil, ""
				}
				first, firstAnswer, last, lastAnswer := event, proof, b, answer
				if partialFirst {
					first, firstAnswer, last, lastAnswer = b, answer, event, proof
				}
				finish := s.holdAnswer(t, last, lastAnswer, currentProfile(lastAnswer, nil))
				s.deliverCurrent(t, first, firstAnswer)
				if partialFirst {
					assert.Equal(t, "example.org", s.row(t).Origin)
					assert.Empty(t, s.row(t).DisplayName)
				}
				finish()
				row := s.row(t)
				assert.Equal(t, wantOrigin, row.Origin, "partial first: %t", partialFirst)
				assert.Equal(t, wantText, row.DisplayName, "partial first: %t", partialFirst)
				if other == "same full" {
					assert.Equal(t, rev[1], s.progress(t).Completed)
				}
				if other == "newer delete" {
					s.bound(t, rev[3])
				}
			}
		})
	}
}

func TestOriginRecoveryFences(t *testing.T) {
	for _, scenario := range []string{"move and return", "erase and login", "guarded replacement"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 4)
			s.initialize(t, plainProfile(t, rev[0], "local"))
			event, answer := orderedEvent(t, rev[1], "delayed"), orderedEvent(t, rev[2], "remote")
			finish := s.holdAnswer(t, event, answer, currentProfile(nil, nil))
			want := "local"
			switch scenario {
			case "move and return":
				_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, "moved.example.com", untrustedPDS)
				require.NoError(t, err)
				_, err = s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
				require.NoError(t, err)
			case "erase and login":
				require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
				s.login(t)
				want = ""
			case "guarded replacement":
				want = "later"
				later := plainProfile(t, rev[3], want)
				s.deliverCurrent(t, later, later)
			}
			winner := s.progress(t)
			finish()
			assert.Equal(t, winner, s.progress(t))
			assert.Empty(t, s.row(t).Origin)
			assert.Equal(t, want, s.row(t).DisplayName)
			// A new confirmation in the winning lifetime is usable.
			newRev := increasingTIDs(t, 2)
			s.deliverCurrent(t, orderedEvent(t, newRev[0], "A"), orderedEvent(t, newRev[1], "fresh remote"))
			assert.Equal(t, "lemmy.world", s.row(t).Origin)
			assert.Equal(t, want, s.row(t).DisplayName)
		})
	}
}

func TestOriginRecoveryRejectedMove(t *testing.T) {
	for _, scenario := range []string{"onto bridge", "off bridge", "same endpoint"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 3)
			s.initialize(t, plainProfile(t, rev[0], "protected"))
			event, answer := orderedEvent(t, rev[1], "A"), orderedEvent(t, rev[2], "different")
			from, to := trustedBridgePDS, trustedBridgePDS
			fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
			switch scenario {
			case "onto bridge":
				from = untrustedPDS
				fresh.document.DeclaredHandle = "outside.example.com"
				fresh.identities[debouncedUserDID].Handle = fresh.document.DeclaredHandle
				_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, "outside.example.com", from)
				require.NoError(t, err)
			case "off bridge":
				to = untrustedPDS
			case "same endpoint":
				fresh.document.DeclaredHandle = "outside.example.com"
				fresh.identities[debouncedUserDID].Handle = fresh.document.DeclaredHandle
			}
			fresh.document.PDSURL, fresh.identities[debouncedUserDID].PDSURL = from, from
			before := s.progress(t)
			finish := pausedProfile(t, func(pause func(context.Context)) error {
				client := currentProfileAt(from, answer, pause)
				return s.feed(fresh, users.WithProfileBackfill(client)).HandleEvent(s.ctx, event)
			})
			fresh.document.PDSURL, fresh.identities[debouncedUserDID].PDSURL = to, to
			if scenario == "onto bridge" {
				fresh.document.DeclaredHandle, fresh.identities[debouncedUserDID].Handle = bridgedHandle, bridgedHandle
				_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, to)
				require.NoError(t, err)
			}
			err := finish()
			row := s.row(t)
			assert.Equal(t, to, row.PDSURL)
			assert.Equal(t, "protected", row.DisplayName)
			assert.Empty(t, row.Origin)
			assert.Equal(t, before, s.progress(t))
			if from == to {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrUnresolvedReference)
			fetched := false
			client := currentProfileAt(to, event, func(context.Context) { fetched = true })
			require.NoError(t, s.feed(fresh, users.WithProfileBackfill(client)).HandleEvent(s.ctx, event))
			assert.True(t, fetched)
			row = s.row(t)
			assert.Equal(t, to, row.PDSURL)
			assert.Equal(t, "A", row.DisplayName)
			if to == trustedBridgePDS {
				assert.Equal(t, "lemmy.world", row.Origin)
			} else {
				assert.Empty(t, row.Origin)
			}
		})
	}
}

func (s orderedProfiles) checkProfileRoute(t *testing.T, endpoint, handle string, paired bool) int64 {
	t.Helper()
	var route, name string
	var trusted bool
	var version int64
	require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT pds_url,handle,paired,version FROM account_identities WHERE did=$1`, debouncedUserDID).Scan(&route, &name, &trusted, &version))
	assert.Equal(t, endpoint, route)
	assert.Equal(t, handle, name)
	assert.Equal(t, paired, trusted)
	row := s.row(t)
	assert.Equal(t, endpoint, row.PDSURL)
	assert.Equal(t, handle, row.Handle)
	return version
}

func TestOriginRecoveryPromotionRoute(t *testing.T) {
	const moved = "https://second.tdpl.io"
	for _, scenario := range []string{"not found", "different origin", "missing event CID", "invalid current CID", "outage", "failed mismatch write", "failed outage write"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAuthorHydration)
			_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
			require.NoError(t, err)
			rev := increasingTIDs(t, 3)
			prior := plainProfile(t, rev[0], "protected")
			prior.Commit.Record["avatar"] = profileBlob(profileAvatarA)
			s.initialize(t, prior)
			initial := s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true)
			seen := func() sql.NullTime {
				var at sql.NullTime
				require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT coves_profile_record_seen_at FROM users WHERE did=$1`, debouncedUserDID).Scan(&at))
				return at
			}
			before, progress, marked := *s.row(t), s.progress(t), seen()
			refs := readProfileBlobRows(t, s.db, orderedURI)
			unchanged := func(endpoint string) {
				t.Helper()
				row := *s.row(t)
				before.PDSURL, before.UpdatedAt = endpoint, row.UpdatedAt
				assert.Equal(t, before, row)
				assert.Equal(t, marked, seen())
				assert.Equal(t, progress, s.progress(t))
				assert.Equal(t, refs, readProfileBlobRows(t, s.db, orderedURI))
			}
			fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
			fresh.document.PDSURL, fresh.identities[debouncedUserDID].PDSURL = moved, moved
			event, current := orderedEvent(t, rev[1], "A"), orderedEvent(t, rev[2], "B")
			switch scenario {
			case "not found":
				current = nil
			case "missing event CID":
				event.Commit.CID = ""
			case "invalid current CID":
				current.Commit.CID = "invalid"
			}
			deliver := func(outage bool) error {
				client := currentProfileAt(moved, current, nil)
				if outage {
					client = unavailableProfile()
				}
				feed := s.feed(fresh, users.WithProfileBackfill(client))
				WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS, moved}))(feed)
				return feed.HandleEvent(s.ctx, event)
			}
			outage := scenario == "outage" || scenario == "failed outage write"
			if scenario == "failed mismatch write" || scenario == "failed outage write" {
				_, err = s.db.ExecContext(s.ctx, `ALTER TABLE users ADD CONSTRAINT reject_route CHECK (pds_url <> 'https://second.tdpl.io')`)
				require.NoError(t, err)
				err = deliver(outage)
				require.Error(t, err)
				assert.NotErrorIs(t, err, ErrUnresolvedReference)
				assert.ErrorContains(t, err, "reject_route")
				assert.Equal(t, initial, s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true))
				unchanged(trustedBridgePDS)
				_, err = s.db.ExecContext(s.ctx, `ALTER TABLE users DROP CONSTRAINT reject_route`)
				require.NoError(t, err)
			}
			err = deliver(outage)
			retry := outage || scenario == "invalid current CID"
			if retry {
				require.ErrorIs(t, err, ErrUnresolvedReference)
			} else {
				require.NoError(t, err)
			}
			require.Greater(t, s.checkProfileRoute(t, moved, bridgedHandle, false), initial)
			unchanged(moved)
			if retry {
				current = event
			}
			require.NoError(t, deliver(false))
			s.checkProfileRoute(t, moved, bridgedHandle, retry)
			if !retry {
				unchanged(moved)
				return
			}
			assert.Equal(t, "A", s.row(t).DisplayName)
			assert.Equal(t, "lemmy.world", s.row(t).Origin)
			assert.Equal(t, users.IndexSourceAccount, s.row(t).IndexSource)
			assert.True(t, s.progress(t).Guarded())
			s.bound(t, "")
		})
	}
}

func TestOriginRecoveryMoveAfterConfirmationReinstatement(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	rev := increasingTIDs(t, 2)
	s.initialize(t, plainProfile(t, rev[0], "protected"))
	event := orderedEvent(t, rev[1], "delayed")
	fetched := false
	finish := pausedProfile(t, func(pause func(context.Context)) error {
		fresh := &profileLookup{independentDocument: freshBridgeAnswers(), skipBeforePause: 1, pause: pause}
		client := currentProfileAt(trustedBridgePDS, event, func(context.Context) {
			fetched = true
			fresh.document.PDSURL, fresh.identities[debouncedUserDID].PDSURL = movedProfilePDS, movedProfilePDS
		})
		feed := s.feed(fresh, users.WithProfileBackfill(client))
		WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS, movedProfilePDS}))(feed)
		return feed.HandleEvent(s.ctx, event)
	})
	require.True(t, fetched, "confirmation at A must precede the origin lookup at B")
	require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
	s.login(t)
	version := s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true)
	winner, progress := s.row(t), s.progress(t)

	assert.ErrorIs(t, finish(), ErrUnresolvedReference)
	assert.Equal(t, version, s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true))
	assert.Equal(t, winner, s.row(t))
	assert.Equal(t, progress, s.progress(t))
}

func TestOriginRecoveryAccountObservation(t *testing.T) {
	const moved = "https://second.tdpl.io"
	const rejected = "https://native.example.com"
	const outside = "outside.example.com"
	for _, scenario := range []struct {
		name                               string
		source                             users.IndexSource
		stored, handle, endpoint           string
		refresh, advance, unpaired, retain bool
		exact                              bool
	}{
		{name: "rejected promotion", source: users.IndexSourceAuthorHydration, stored: bridgedHandle, handle: outside, endpoint: trustedBridgePDS},
		{name: "refresh during promotion", source: users.IndexSourceAuthorHydration, stored: bridgedHandle, handle: outside, endpoint: trustedBridgePDS, refresh: true},
		{name: "unchanged verified pair", source: users.IndexSourceAuthorHydration, stored: outside, handle: outside, endpoint: trustedBridgePDS, retain: true},
		{name: "unchanged unpaired", source: users.IndexSourceAuthorHydration, stored: outside, handle: outside, endpoint: trustedBridgePDS, unpaired: true},
		{name: "trusted move", source: users.IndexSourceAccount, stored: bridgedHandle, handle: bridgedHandle, endpoint: moved},
		{name: "refresh during move", source: users.IndexSourceAccount, stored: bridgedHandle, handle: bridgedHandle, endpoint: moved, refresh: true},
		{name: "eligible trusted move", source: users.IndexSourceAccount, stored: bridgedHandle, handle: bridgedHandle, endpoint: moved, advance: true},
		{name: "exact eligible trusted move", source: users.IndexSourceAccount, stored: bridgedHandle, handle: bridgedHandle, endpoint: moved, advance: true, exact: true},
		{name: "refresh during exact eligible trusted move", source: users.IndexSourceAccount, stored: bridgedHandle, handle: bridgedHandle, endpoint: moved, advance: true, exact: true, refresh: true},
		{name: "eligible rejected move", source: users.IndexSourceAccount, stored: bridgedHandle, handle: bridgedHandle, endpoint: rejected, advance: true},
		{name: "refresh during eligible trusted move", source: users.IndexSourceAccount, stored: bridgedHandle, handle: bridgedHandle, endpoint: moved, advance: true, refresh: true},
		{name: "refresh during eligible rejected move", source: users.IndexSourceAccount, stored: bridgedHandle, handle: bridgedHandle, endpoint: rejected, advance: true, refresh: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, scenario.source)
			refresh := func() {
				t.Helper()
				_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, scenario.stored, trustedBridgePDS)
				require.NoError(t, err)
			}
			refresh()
			if scenario.unpaired {
				_, err := s.db.ExecContext(s.ctx, `UPDATE account_identities SET paired=false,version=DEFAULT WHERE did=$1`, debouncedUserDID)
				require.NoError(t, err)
			}
			rev := increasingTIDs(t, 4)
			delete15, update20 := rev[0], rev[1]
			event, live := orderedEvent(t, update20, "delayed"), orderedEvent(t, rev[3], "remote")
			if scenario.exact {
				live = event
			}
			s.initialize(t, plainProfile(t, rev[2], "protected"))
			before := s.progress(t)
			require.Equal(t, scenario.source, s.row(t).IndexSource)
			fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
			fresh.document.DeclaredHandle = scenario.handle
			fresh.identities[debouncedUserDID].Handle = scenario.handle
			deliver := func(endpoint string, pause func(context.Context)) error {
				client := currentProfileAt(endpoint, live, pause)
				feed := s.feed(fresh, users.WithProfileBackfill(client))
				WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS, moved}))(feed)
				return feed.HandleEvent(s.ctx, event)
			}
			version := func(endpoint string, paired bool) int64 {
				t.Helper()
				var gotHandle, gotEndpoint string
				var gotPaired bool
				var v int64
				require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT handle,pds_url,paired,version FROM account_identities WHERE did=$1`, debouncedUserDID).Scan(&gotHandle, &gotEndpoint, &gotPaired, &v))
				assert.Equal(t, scenario.stored, gotHandle)
				assert.Equal(t, endpoint, gotEndpoint)
				assert.Equal(t, paired, gotPaired, "bridge pairing")
				return v
			}
			initial := version(trustedBridgePDS, !scenario.unpaired)
			finish := pausedProfile(t, func(pause func(context.Context)) error { return deliver(trustedBridgePDS, pause) })
			fresh.document.PDSURL, fresh.identities[debouncedUserDID].PDSURL = scenario.endpoint, scenario.endpoint
			if scenario.advance {
				// The delete sees live content. Unlike supersession, 20 still needs a retry.
				s.deliverCurrent(t, orderedEvent(t, delete15, ""), live)
				before = s.progress(t)
				require.Equal(t, delete15, before.Revision)
				require.True(t, before.LiveAfterDelete && before.Guarded())
				require.Equal(t, initial, version(trustedBridgePDS, true))
			}
			if scenario.refresh {
				refresh()
				winner := version(trustedBridgePDS, true)
				require.Greater(t, winner, initial)
				require.ErrorIs(t, finish(), ErrUnresolvedReference)
				assert.Equal(t, winner, version(trustedBridgePDS, true))
			} else {
				err := finish()
				if scenario.endpoint != trustedBridgePDS {
					require.ErrorIs(t, err, ErrUnresolvedReference)
				} else {
					require.NoError(t, err)
				}
				assert.Greater(t, version(scenario.endpoint, scenario.retain), initial)
			}
			row := s.row(t)
			assert.Equal(t, scenario.source, row.IndexSource)
			assert.Equal(t, scenario.stored, row.Handle)
			assert.Equal(t, "protected", row.DisplayName)
			assert.Empty(t, row.Origin)
			assert.Equal(t, before, s.progress(t))
			if scenario.refresh {
				assert.Equal(t, trustedBridgePDS, row.PDSURL)
				return
			}
			require.Equal(t, scenario.endpoint, row.PDSURL)
			if scenario.endpoint != moved {
				return
			}
			// No identity event between attempts. Only B can confirm on redrive.
			fetched := false
			require.NoError(t, deliver(moved, func(context.Context) { fetched = true }))
			assert.True(t, fetched)
			version(moved, true)
			row = s.row(t)
			assert.Equal(t, "lemmy.world", row.Origin)
			progress := s.progress(t)
			if scenario.exact {
				// Exact confirmation replaces the text, but cannot date it at 20.
				assert.Equal(t, "delayed", row.DisplayName)
				assert.Empty(t, progress.OriginRevision)
				assert.True(t, progress.LiveAfterDelete)
			} else {
				assert.Equal(t, "protected", row.DisplayName)
				assert.Equal(t, update20, progress.OriginRevision)
			}
			assert.Equal(t, before.Revision, progress.Revision)
			assert.Empty(t, progress.Completed)
			assert.True(t, progress.Guarded())
		})
	}
}

func TestOriginRecoverySupersededRejection(t *testing.T) {
	for _, scenario := range []string{"profile progress only", "same endpoint identity refresh"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
			require.NoError(t, err)
			rev := increasingTIDs(t, 3)
			b, live := orderedEvent(t, rev[0], "B"), orderedEvent(t, rev[2], "B")
			live.Commit.Record["displayName"] = "protected"
			setProfileCID(t, live)
			s.initialize(t, live)
			accountVersion := func(wantPaired bool) int64 {
				t.Helper()
				var handle, endpoint string
				var paired bool
				var version int64
				require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT handle,pds_url,paired,version FROM account_identities WHERE did=$1`, debouncedUserDID).Scan(&handle, &endpoint, &paired, &version))
				assert.Equal(t, bridgedHandle, handle)
				assert.Equal(t, trustedBridgePDS, endpoint)
				assert.Equal(t, wantPaired, paired, "bridge pairing")
				return version
			}
			before := accountVersion(true)
			fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
			finish := pausedProfile(t, func(pause func(context.Context)) error {
				return s.feed(fresh, users.WithProfileBackfill(currentProfile(live, pause))).HandleEvent(s.ctx, b)
			})
			fresh.document.DeclaredHandle = "outside.example.com"
			fresh.identities[debouncedUserDID].Handle = fresh.document.DeclaredHandle

			// The delete sees live content, so only the ordering bound changes.
			s.deliverCurrent(t, orderedEvent(t, rev[1], ""), live)
			winner := s.progress(t)
			require.Equal(t, rev[1], winner.Revision)
			require.True(t, winner.LiveAfterDelete && winner.Guarded())
			require.Equal(t, before, accountVersion(true))
			refresh := scenario == "same endpoint identity refresh"
			if refresh {
				_, err = s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
				require.NoError(t, err)
				updated := accountVersion(true)
				require.Greater(t, updated, before)
				before = updated
			}
			require.NoError(t, finish())
			assert.Equal(t, winner, s.progress(t))
			row := s.row(t)
			assert.Equal(t, "protected", row.DisplayName)
			assert.Empty(t, row.Origin)
			after := accountVersion(refresh)
			if refresh {
				assert.Equal(t, before, after)
			} else {
				assert.Greater(t, after, before)
			}
		})
	}
}

// Unlike returnedBridge, this account already completed B in a previous lifetime.
func returnedCompletedProfile(t *testing.T) (orderedProfiles, []string, *JetstreamEvent, *JetstreamEvent) {
	t.Helper()
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	rev := increasingTIDs(t, 3)
	b, current := orderedEvent(t, rev[1], "B"), orderedEvent(t, rev[2], "B")
	current.Commit.Record["displayName"] = "new text"
	setProfileCID(t, current)
	require.NoError(t, s.feed(nil).HandleEvent(s.ctx, b))
	require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
	s.login(t)
	require.Equal(t, rev[1], s.progress(t).Completed)
	return s, rev, b, current
}

func TestOriginRecoveryReturnedBackfill(t *testing.T) {
	for _, timing := range []string{"before confirmation", "during confirmation"} {
		t.Run(timing, func(t *testing.T) {
			s, rev, b, current := returnedCompletedProfile(t)
			fetched := false
			client := currentProfile(current, func(context.Context) { fetched = true })
			if timing == "during confirmation" {
				finish := s.holdAnswer(t, b, b, client)
				s.initialize(t, current)
				finish()
			} else {
				s.initialize(t, current)
				require.NoError(t, s.feed(nil, users.WithProfileBackfill(client)).HandleEvent(s.ctx, b))
			}
			assert.True(t, fetched, "confirm against the winning initialization")
			assert.Equal(t, "example.org", s.row(t).Origin)
			assert.Equal(t, "new text", s.row(t).DisplayName)
			p := s.progress(t)
			assert.True(t, p.Guarded())
			assert.Empty(t, p.Completed)
			s.bound(t, rev[1])
			a := orderedEvent(t, rev[0], "A")
			s.deliverCurrent(t, a, a)
			assert.Equal(t, p, s.progress(t))
			assert.Equal(t, "new text", s.row(t).DisplayName)
		})
	}
}

func TestOriginRecoverySecondReturn(t *testing.T) {
	for _, scenario := range []string{"partial", "completed", "deleted"} {
		t.Run(scenario, func(t *testing.T) {
			s, rev, b, current := returnedCompletedProfile(t)
			s.deliverCurrent(t, b, current)
			require.Equal(t, "example.org", s.row(t).Origin)
			require.Empty(t, s.row(t).DisplayName)
			require.Empty(t, s.progress(t).Completed)
			s.bound(t, rev[1])
			switch scenario {
			case "completed":
				s.deliverCurrent(t, b, b)
				require.Equal(t, "B", s.row(t).DisplayName)
				require.Equal(t, rev[1], s.progress(t).Completed)
			case "deleted":
				s.deliverCurrent(t, orderedEvent(t, rev[2], ""), nil)
				s.empty(t)
			}
			require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
			s.login(t)
			if scenario == "deleted" {
				applied, err := users.InitializeProfile(s.ctx, currentProfile(b, nil), s.repo, debouncedUserDID, trustedBridgePDS, false)
				require.NoError(t, err)
				assert.Nil(t, applied)
				s.deliverCurrent(t, b, b)
				s.empty(t)
				s.bound(t, rev[2])
				return
			}
			s.initialize(t, current)
			assert.True(t, s.progress(t).Guarded())
			s.bound(t, rev[1])
		})
	}
}

func TestOriginRecoveryRollback(t *testing.T) {
	s := returnedBridge(t)
	rev := increasingTIDs(t, 3)
	a, b := orderedEvent(t, rev[0], "A"), orderedEvent(t, rev[1], "B")
	answer := orderedEvent(t, rev[2], "B")
	answer.Commit.Record["displayName"] = "other text"
	setProfileCID(t, answer)
	before := s.progress(t)
	_, err := s.db.ExecContext(s.ctx, `CREATE FUNCTION fail_origin() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'origin rollback'; END $$;
CREATE CONSTRAINT TRIGGER fail_origin AFTER UPDATE ON users DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.origin = 'example.org') EXECUTE FUNCTION fail_origin()`)
	require.NoError(t, err)
	err = s.feed(nil, users.WithProfileBackfill(currentProfile(answer, nil))).HandleEvent(s.ctx, b)
	assert.ErrorContains(t, err, "origin rollback")
	s.empty(t)
	assert.Equal(t, before, s.progress(t))
	_, err = s.db.ExecContext(s.ctx, `DROP TRIGGER fail_origin ON users`)
	require.NoError(t, err)
	// A leaked partial B would fence A despite the rollback.
	s.deliverCurrent(t, a, a)
	require.Equal(t, "lemmy.world", s.row(t).Origin)
	s.deliverCurrent(t, b, answer)
	assert.Equal(t, "example.org", s.row(t).Origin)
	assert.Equal(t, "A", s.row(t).DisplayName)
}
