//go:build integration

package jetstream

import (
	"net/http"
	"testing"

	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Keep the real projection and blob associations, but model the missing
// application history of a profile populated before migration 128.
func legacyProfile(t *testing.T, input users.UpdateProfileInput) orderedProfiles {
	t.Helper()
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	_, err := s.repo.UpdateProfile(s.ctx, debouncedUserDID, input)
	require.NoError(t, err)
	_, err = s.db.ExecContext(s.ctx, `DELETE FROM profile_applications WHERE did=$1`, debouncedUserDID)
	require.NoError(t, err)
	require.Equal(t, users.ProfileProgress{Populated: true}, s.progress(t))
	return s
}

func (s orderedProfiles) guardedProgress(t *testing.T, bound, origin string) users.ProfileProgress {
	t.Helper()
	p := s.progress(t)
	assert.Contains(t, []string{"backfill", "revisionless"}, p.Source)
	assert.Equal(t, bound, p.Revision)
	assert.Equal(t, origin, p.OriginRevision)
	assert.Empty(t, p.Completed)
	return p
}

func TestLegacyProfileDelete(t *testing.T) {
	name, avatar, origin := "A", profileAvatarA, "lemmy.world"
	s := legacyProfile(t, users.UpdateProfileInput{DisplayName: &name, AvatarCID: &avatar, Origin: &origin})
	rev := increasingTIDs(t, 8)
	live := orderedEvent(t, rev[3], "A")
	live.Commit.Record["avatar"] = profileBlob(profileAvatarA)
	setProfileCID(t, live)
	refs := readProfileBlobRows(t, s.db, orderedURI)
	require.Len(t, refs, 1)
	require.True(t, refs[0].active)
	checkLive := func() {
		t.Helper()
		row := s.row(t)
		assert.Equal(t, "A", row.DisplayName)
		assert.Equal(t, "lemmy.world", row.Origin)
		assert.Equal(t, profileAvatarA, row.AvatarCID)
		assert.Equal(t, refs, readProfileBlobRows(t, s.db, orderedURI))
	}
	del := orderedEvent(t, rev[1], "")
	_, err := s.db.ExecContext(s.ctx, `CREATE FUNCTION reject_guard() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'guard rejected'; END $$;
		CREATE CONSTRAINT TRIGGER reject_guard AFTER INSERT ON profile_applications DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_guard()`)
	require.NoError(t, err)
	require.ErrorContains(t, s.feed(nil, users.WithProfileBackfill(currentProfile(live, nil))).HandleEvent(s.ctx, del), "guard rejected")
	require.Equal(t, users.ProfileProgress{Populated: true}, s.progress(t))
	checkLive()
	_, err = s.db.ExecContext(s.ctx, `DROP TRIGGER reject_guard ON profile_applications`)
	require.NoError(t, err)
	s.deliverCurrent(t, del, live)
	checkLive()
	retained := s.guardedProgress(t, rev[1], "")
	assert.True(t, retained.Deleted && retained.LiveAfterDelete)
	for _, r := range rev[:2] {
		stale := orderedEvent(t, r, "B")
		s.deliverCurrent(t, stale, stale)
	}
	applied, err := users.InitializeProfile(s.ctx, currentProfile(orderedEvent(t, rev[2], "B"), nil), s.repo, debouncedUserDID, trustedBridgePDS, false)
	require.NoError(t, err)
	assert.Nil(t, applied)
	s.deliverCurrent(t, orderedEvent(t, rev[2], "B"), live)
	assert.Equal(t, retained, s.progress(t))
	checkLive()

	s.deliverCurrent(t, orderedEvent(t, rev[4], ""), nil)
	s.empty(t)
	cleared := s.guardedProgress(t, rev[4], "")
	assert.True(t, cleared.Deleted)
	assert.False(t, cleared.LiveAfterDelete)
	for _, r := range rev[4:6] {
		s.deliverCurrent(t, orderedEvent(t, r, "A"), nil)
	}
	assert.Equal(t, cleared, s.progress(t))
	s.empty(t)
	replacement := orderedEvent(t, rev[7], "B")
	s.deliverCurrent(t, replacement, replacement)
	replaced := s.guardedProgress(t, rev[4], "")
	assert.True(t, replaced.LiveAfterDelete)
	s.deliverCurrent(t, orderedEvent(t, rev[6], "A"), replacement)
	assert.Equal(t, replaced, s.progress(t))
	assert.Equal(t, "B", s.row(t).DisplayName)
	assert.Equal(t, "example.org", s.row(t).Origin)
}

func TestLegacyProfileConfirmationFailure(t *testing.T) {
	for _, operation := range []string{"update", "delete"} {
		t.Run(operation, func(t *testing.T) {
			avatar := profileAvatarA
			s := legacyProfile(t, users.UpdateProfileInput{AvatarCID: &avatar})
			event := plainProfile(t, revA, "A")
			if operation == "delete" {
				event = orderedEvent(t, revA, "")
			}
			invalid := plainProfile(t, revB, "B")
			invalid.Commit.CID = "not-a-cid"
			for _, client := range []*http.Client{unavailableProfile(), currentProfile(invalid, nil)} {
				assert.ErrorIs(t, s.feed(nil, users.WithProfileBackfill(client)).HandleEvent(s.ctx, event), ErrUnresolvedReference)
				assert.Equal(t, users.ProfileProgress{Populated: true}, s.progress(t))
				assert.Equal(t, profileAvatarA, s.row(t).AvatarCID)
			}
			if operation == "delete" {
				s.deliverCurrent(t, event, nil)
				s.empty(t)
				cleared := s.guardedProgress(t, revA, "")
				assert.True(t, cleared.Deleted)
				assert.False(t, cleared.LiveAfterDelete)

				s.deliverCurrent(t, plainProfile(t, revB, "B"), nil)
				assert.Equal(t, cleared, s.progress(t))
				s.empty(t)
			}
		})
	}
}

func TestLegacyProfileSave(t *testing.T) {
	for _, mode := range []string{"revisioned", "revisionless"} {
		t.Run(mode, func(t *testing.T) {
			name, origin := "previous", "lemmy.world"
			s := legacyProfile(t, users.UpdateProfileInput{DisplayName: &name, Origin: &origin})
			rev := increasingTIDs(t, 3)
			// The PDS accepted the save, but by the time it returned a revision
			// a different record was current. Neither record may be imported.
			s.save(t, savedBridgeProfile(t, rev[0]), false, currentProfile(plainProfile(t, rev[1], "not delivered"), nil), nil)
			assert.Equal(t, users.ProfileProgress{Populated: true}, s.progress(t))
			assert.Equal(t, "previous", s.row(t).DisplayName)
			assert.Empty(t, readProfileBlobRows(t, s.db, orderedURI))
			saved := savedBridgeProfile(t, rev[2])
			s.save(t, saved, mode == "revisionless", currentProfile(saved, nil), nil)
			assert.Equal(t, "B", s.row(t).DisplayName)
			assert.Equal(t, "lemmy.world", s.row(t).Origin)
			if mode == "revisionless" {
				s.guardedProgress(t, "", "")
				s.deliverCurrent(t, orderedEvent(t, rev[1], "A"), saved)
				assert.Equal(t, "B", s.row(t).DisplayName)
				s.bound(t, "")
				return
			}
			s.bound(t, rev[2])
			assert.Empty(t, s.progress(t).Completed)
			s.deliverCurrent(t, saved, saved)
			assert.Equal(t, rev[2], s.progress(t).Completed)
			assert.Equal(t, "example.org", s.row(t).Origin)
		})
	}
}
