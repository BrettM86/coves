//go:build integration

package jetstream

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"Coves/internal/api/handlers/user"
	"Coves/internal/api/middleware"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/blobs"
	"Coves/internal/core/media"
	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The PDS has saved the record, but has not yet returned its commit. Run the
// competing transaction synchronously at that barrier, on the real store.
type profileSavePDS struct {
	pds.CommitClient
	t            *testing.T
	standing     *JetstreamEvent
	saved        *JetstreamEvent
	upload       *blobs.BlobRef
	revisionless bool
	beforeReturn func()
}

func (p *profileSavePDS) GetRecord(context.Context, string, string) (*pds.RecordResponse, error) {
	return &pds.RecordResponse{URI: orderedURI, CID: p.standing.Commit.CID, Value: p.standing.Commit.Record}, nil
}

func (p *profileSavePDS) UploadBlob(_ context.Context, data []byte, mime string) (*blobs.BlobRef, error) {
	require.NotEmpty(p.t, data)
	p.upload = &blobs.BlobRef{Type: "blob", Ref: map[string]string{"$link": profileAvatarA}, MimeType: mime, Size: len(data)}
	return p.upload, nil
}

func (p *profileSavePDS) PutRecordWithCommit(_ context.Context, collection, key string, value any, swap string) (*pds.RecordCommit, error) {
	require.Equal(p.t, CovesProfileCollection, collection)
	require.Equal(p.t, "self", key)
	require.Equal(p.t, p.standing.Commit.CID, swap)
	if p.upload != nil {
		p.saved.Commit.Record["avatar"] = map[string]any{"$type": "blob", "ref": p.upload.Ref, "mimeType": p.upload.MimeType, "size": p.upload.Size}
		setProfileCID(p.t, p.saved)
	}
	require.Equal(p.t, p.saved.Commit.Record, value)
	if p.beforeReturn != nil {
		p.beforeReturn()
	}
	commit := &pds.RecordCommit{URI: orderedURI, CID: p.saved.Commit.CID}
	if p.revisionless {
		return commit, pds.ErrNoCommit
	}
	commit.CommitRev = p.saved.Commit.Rev
	return commit, nil
}

func (s orderedProfiles) save(t *testing.T, saved *JetstreamEvent, revisionless bool, current *http.Client, beforeReturn func()) {
	t.Helper()
	standing := plainProfile(t, "", "previous")
	standing.Commit.Record = maps.Clone(saved.Commit.Record)
	standing.Commit.Record["displayName"] = "previous"
	setProfileCID(t, standing)
	remote := &profileSavePDS{t: t, standing: standing, saved: saved, revisionless: revisionless, beforeReturn: beforeReturn}
	s.edit(t, remote, current, map[string]any{"displayName": saved.Commit.Record["displayName"]})
}

func (s orderedProfiles) edit(t *testing.T, remote *profileSavePDS, current *http.Client, changes map[string]any) {
	t.Helper()
	pipeline, err := media.NewPipeline(media.Config{MaxConcurrent: 1, MaxLongEdge: media.DefaultMaxLongEdge})
	require.NoError(t, err)
	handler := user.NewUpdateProfileHandlerWithFactory(func(context.Context, *oauth.ClientSessionData) (pds.CommitClient, error) { return remote, nil }, pipeline).
		WithProfileIndexer(s.feed(nil, users.WithProfileBackfill(current)).userService)
	body, err := json.Marshal(changes)
	require.NoError(t, err)
	ctx := middleware.SetTestUserDID(s.ctx, debouncedUserDID)
	ctx = middleware.SetTestOAuthSession(ctx, &oauth.ClientSessionData{AccountDID: debouncedUserDID, HostURL: trustedBridgePDS})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/xrpc/social.coves.actor.updateProfile", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var response user.UpdateProfileResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Equal(t, remote.saved.Commit.CID, response.CID)
}

func savedBridgeProfile(t *testing.T, rev string) *JetstreamEvent {
	t.Helper()
	saved := orderedEvent(t, rev, "B")
	avatar := profileBlob(profileAvatarA)
	avatar["size"] = float64(1)
	saved.Commit.Record["avatar"] = avatar
	saved.Commit.Record["description"] = "standing bio"
	setProfileCID(t, saved)
	return saved
}

func TestProfileWriteThroughCompletion(t *testing.T) {
	for _, mode := range []string{"ordered", "revisionless"} {
		for _, scenario := range []string{"admit", "clear", "feed first"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				s := orderedStore(t)
				s.seed(t, users.IndexSourceAccount)
				rev := increasingTIDs(t, 4)
				old := orderedEvent(t, rev[0], "A")
				s.deliverCurrent(t, old, old)
				require.Equal(t, "lemmy.world", s.row(t).Origin)
				saved := savedBridgeProfile(t, rev[3])
				wantOrigin := "example.org"
				if scenario == "clear" {
					saved = plainProfile(t, rev[3], "B")
					wantOrigin = ""
				}
				noRev := mode == "revisionless"
				var completed users.ProfileProgress
				s.save(t, saved, noRev, currentProfile(saved, nil), func() {
					if scenario == "feed first" {
						s.deliverCurrent(t, saved, saved)
						completed = s.progress(t)
					}
				})
				row := s.row(t)
				assert.Equal(t, "B", row.DisplayName)
				if scenario != "clear" {
					assert.Equal(t, "standing bio", row.Description)
					assert.Equal(t, profileAvatarA, row.AvatarCID)
					refs := readProfileBlobRows(t, s.db, orderedURI)
					require.Len(t, refs, 1)
					assert.True(t, refs[0].active)
					assert.Equal(t, profileAvatarA, refs[0].blobCID)
				}
				if scenario == "feed first" {
					assert.Equal(t, completed, s.progress(t), "late API copy must not reopen a completed snapshot")
				} else {
					assert.Equal(t, "lemmy.world", row.Origin, "retain admitted matches pending completion")
					p := s.progress(t)
					assert.NotEqual(t, rev[3], p.Completed)
					if noRev {
						s.bound(t, rev[0])
						assert.True(t, p.Guarded(), "older nonmatch cannot clear an unresolved origin")
					} else {
						s.bound(t, rev[3])
						assert.False(t, p.Deleted, "partial text is not a tombstone")
					}
					// An older origin and its different-text confirmation must not displace
					// partial API progress. A revisionless delivery cannot finish it either.
					stale := orderedEvent(t, rev[1], "stale")
					answer := saved
					if !noRev {
						answer = orderedEvent(t, rev[2], "different")
					}
					s.deliverCurrent(t, stale, answer)
					s.deliverCurrent(t, orderedEvent(t, "", "B"), saved)
					assert.Equal(t, p, s.progress(t))
					assert.Equal(t, "B", s.row(t).DisplayName)
					assert.Equal(t, "lemmy.world", s.row(t).Origin)
					s.deliverCurrent(t, saved, saved)
				}
				row = s.row(t)
				assert.Equal(t, wantOrigin, row.Origin)
				assert.Equal(t, "B", row.DisplayName)
				if scenario == "clear" {
					assert.Empty(t, row.OriginURL)
					assert.Empty(t, row.OriginUsername)
					assert.Empty(t, row.OriginSoftware)
				}
				if !noRev || scenario == "feed first" {
					s.bound(t, rev[3])
					assert.Equal(t, rev[3], s.progress(t).Completed)
				} else {
					s.bound(t, rev[0])
					assert.True(t, s.progress(t).Guarded(), "matching CID does not date a revisionless save")
				}
			})
		}
	}
}

func TestProfileWriteThroughFences(t *testing.T) {
	for _, scenario := range []string{"newer edit", "newer partial", "delete", "same endpoint refresh", "reinstatement", "mismatch", "missing", "during confirmation", "same CID replay"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 4)
			saved := savedBridgeProfile(t, rev[1])
			if scenario == "same CID replay" {
				saved = savedBridgeProfile(t, rev[3])
			}
			winner := plainProfile(t, rev[3], "winner")
			answer := saved
			var during func(context.Context)
			var wantText string
			var before users.ProfileProgress
			switch scenario {
			case "mismatch":
				answer = winner
			case "missing":
				answer = nil
			case "during confirmation":
				during = func(context.Context) {
					s.save(t, winner, true, currentProfile(winner, nil), nil)
					before = s.progress(t)
					wantText = "winner"
				}
			}
			noRev := scenario == "mismatch" || scenario == "missing" || scenario == "during confirmation" || scenario == "same CID replay"
			s.save(t, saved, noRev, currentProfile(answer, during), func() {
				switch scenario {
				case "newer edit":
					s.deliverCurrent(t, winner, winner)
					wantText = "winner"
				case "newer partial":
					s.save(t, winner, false, currentProfile(winner, nil), nil)
					wantText = "winner"
				case "delete":
					s.deliverCurrent(t, orderedEvent(t, rev[3], ""), nil)
				case "same endpoint refresh":
					_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
					require.NoError(t, err)
				case "reinstatement":
					require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
					s.login(t)
				}
				before = s.progress(t)
			})
			if scenario == "same CID replay" {
				require.Equal(t, "B", s.row(t).DisplayName)
				identical := savedBridgeProfile(t, rev[0])
				require.Equal(t, saved.Commit.CID, identical.Commit.CID)
				s.deliverCurrent(t, identical, saved)
				s.deliverCurrent(t, orderedEvent(t, rev[2], "between"), saved)
				s.bound(t, "")
				assert.True(t, s.progress(t).Guarded())
				assert.Equal(t, "B", s.row(t).DisplayName)
				assert.Equal(t, "example.org", s.row(t).Origin)
				return
			}
			if scenario == "during confirmation" {
				require.Equal(t, "winner", wantText, "missing current record check")
			}
			assert.Equal(t, before, s.progress(t))
			assert.Equal(t, wantText, s.row(t).DisplayName)
			assert.Empty(t, s.row(t).AvatarCID)
			assert.Empty(t, readProfileBlobRows(t, s.db, orderedURI))
		})
	}
}

func TestProfileWriteThroughReinstatedReplay(t *testing.T) {
	for _, state := range []string{"match", "mismatch", "tombstone"} {
		t.Run(state, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := testkit.TID()
			saved := savedBridgeProfile(t, rev)
			if state == "tombstone" {
				s.deliverCurrent(t, orderedEvent(t, rev, ""), nil)
			} else {
				s.deliverCurrent(t, saved, saved)
				require.Equal(t, rev, s.progress(t).Completed)
				require.Equal(t, "example.org", s.row(t).Origin)
			}
			require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
			s.login(t)
			remote := &profileSavePDS{t: t, standing: saved, saved: saved, revisionless: true}
			s.edit(t, remote, currentProfile(saved, nil), map[string]any{"displayName": "B"})
			require.Equal(t, "B", s.row(t).DisplayName)
			require.Empty(t, s.row(t).Origin)
			before := s.progress(t)
			require.Equal(t, "revisionless", before.Source)
			answer := saved
			if state == "mismatch" {
				answer = orderedEvent(t, "", "A")
			}
			s.deliverCurrent(t, saved, answer)
			if state == "match" {
				assert.Equal(t, "example.org", s.row(t).Origin)
			} else {
				assert.Empty(t, s.row(t).Origin)
				assert.Equal(t, before, s.progress(t))
			}
			assert.Equal(t, "B", s.row(t).DisplayName)
			assert.True(t, s.progress(t).Guarded())
			assert.Equal(t, state == "tombstone", s.progress(t).Deleted)
			s.bound(t, rev)
		})
	}
}

func TestProfileWriteThroughReinstatedInitialization(t *testing.T) {
	for _, state := range []string{"partial", "deleted"} {
		t.Run(state, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			revs := increasingTIDs(t, 2)
			saved := savedBridgeProfile(t, revs[0])
			s.save(t, saved, false, currentProfile(saved, nil), nil)
			require.Equal(t, "B", s.row(t).DisplayName)
			require.Empty(t, s.progress(t).Completed)
			s.bound(t, revs[0])
			if state == "deleted" {
				s.deliverCurrent(t, orderedEvent(t, revs[1], ""), nil)
			}
			require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
			s.login(t)
			applied, err := users.InitializeProfile(s.ctx, currentProfile(saved, nil), s.repo, debouncedUserDID, trustedBridgePDS, false)
			require.NoError(t, err)
			if state == "deleted" {
				assert.Nil(t, applied)
				s.empty(t)
				s.bound(t, revs[1])
				assert.True(t, s.progress(t).Deleted)
				return
			}
			s.bound(t, revs[0])
			assert.Empty(t, s.progress(t).Completed)
			assert.False(t, s.progress(t).Deleted)
			require.NotNil(t, applied)
			assert.True(t, s.progress(t).Guarded())
			assert.Equal(t, "B", s.row(t).DisplayName)
			assert.Equal(t, profileAvatarA, s.row(t).AvatarCID)
			assert.Empty(t, s.row(t).Origin)
		})
	}
}

func TestProfileWriteThroughRevisionlessInitialization(t *testing.T) {
	for _, tc := range []struct {
		state     string
		confirmed bool
	}{
		{"legacy", true}, {"legacy", false}, {"completed", true}, {"deleted", true}, {"deleted", false},
	} {
		confirmation := "unconfirmed"
		if tc.confirmed {
			confirmation = "confirmed"
		}
		t.Run(tc.state+"/"+confirmation, func(t *testing.T) {
			s := orderedStore(t)
			rev := testkit.TID()
			if tc.state == "legacy" {
				testkit.MigrateDownTo(t, s.db, 128)
			}
			s.seed(t, users.IndexSourceAccount)
			var completed string
			switch tc.state {
			case "legacy":
				require.NoError(t, NewRevGate(s.db).Advance(s.ctx, orderedURI, rev))
				testkit.MigrateUp(t, s.db)
			case "completed":
				prior := orderedEvent(t, rev, "A")
				s.deliverCurrent(t, prior, prior)
				completed = rev
			case "deleted":
				s.deliverCurrent(t, orderedEvent(t, rev, ""), nil)
			}
			before := s.progress(t)
			require.Equal(t, rev, before.Revision)
			require.Equal(t, tc.state == "deleted", before.Deleted)
			require.Equal(t, completed, before.Completed)
			// An unchanged save can return ErrNoCommit and never produce a feed copy.
			saved := savedBridgeProfile(t, "")
			remote := &profileSavePDS{t: t, standing: saved, saved: saved, revisionless: true}
			answer := saved
			if !tc.confirmed {
				answer = nil
			}
			s.edit(t, remote, currentProfile(answer, nil), map[string]any{"displayName": "B"})
			if tc.confirmed {
				require.Equal(t, "B", s.row(t).DisplayName)
				require.Equal(t, "revisionless", s.progress(t).Source)
			} else {
				require.Equal(t, before, s.progress(t))
				s.empty(t)
			}
			s.bound(t, rev)
			require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
			s.login(t)
			applied, err := users.InitializeProfile(s.ctx, currentProfile(saved, nil), s.repo, debouncedUserDID, trustedBridgePDS, false)
			require.NoError(t, err)
			s.bound(t, rev)
			progress := s.progress(t)
			assert.Equal(t, completed, progress.Completed)
			assert.Equal(t, before.Deleted, progress.Deleted)
			if !tc.confirmed {
				assert.Nil(t, applied)
				s.empty(t)
				return
			}
			require.NotNil(t, applied, "fresh initialization after a confirmed save must not require feed replay")
			assert.True(t, progress.Guarded())
			assert.Equal(t, "B", s.row(t).DisplayName)
			assert.Equal(t, profileAvatarA, s.row(t).AvatarCID)
			assert.Empty(t, s.row(t).Origin)
		})
	}
}

func TestProfileWriteThroughStaleSession(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	const moved = "https://moved.example.org"
	_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, moved)
	require.NoError(t, err)
	require.Equal(t, moved, s.row(t).PDSURL)
	before := s.progress(t)
	saved := savedBridgeProfile(t, testkit.TID())
	s.save(t, saved, false, currentProfile(saved, nil), nil)
	s.empty(t)
	assert.Empty(t, readProfileBlobRows(t, s.db, orderedURI))
	assert.Equal(t, moved, s.row(t).PDSURL)
	assert.Equal(t, before, s.progress(t))
}

func TestProfileWriteThroughFirstProgress(t *testing.T) {
	for _, state := range []string{"backfill", "reinstated"} {
		t.Run(state, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			prior := plainProfile(t, "", "A")
			if state == "backfill" {
				s.initialize(t, prior)
			} else {
				require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
				s.login(t)
			}
			before := s.progress(t)
			name := s.row(t).DisplayName
			saved := savedBridgeProfile(t, testkit.TID())
			s.save(t, saved, false, currentProfile(prior, nil), nil)
			require.Equal(t, before, s.progress(t))
			require.Equal(t, name, s.row(t).DisplayName)
			require.Empty(t, s.row(t).AvatarCID)
			require.Empty(t, readProfileBlobRows(t, s.db, orderedURI))
			s.save(t, saved, false, currentProfile(saved, nil), nil)
			partial := s.progress(t)
			require.Equal(t, "ordered", partial.Source)
			require.Equal(t, saved.Commit.Rev, partial.Revision)
			require.False(t, partial.Deleted)
			require.Empty(t, partial.Completed)
			require.Equal(t, "B", s.row(t).DisplayName)
			require.Empty(t, s.row(t).Origin)
			s.deliverCurrent(t, saved, saved)
			assert.Equal(t, saved.Commit.Rev, s.progress(t).Completed)
			assert.Equal(t, "example.org", s.row(t).Origin)
		})
	}
}

func TestProfileWriteThroughUploadedAvatar(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	standing := plainProfile(t, testkit.TID(), "A")
	s.deliverCurrent(t, standing, standing)
	saved := plainProfile(t, "", "B")
	remote := &profileSavePDS{t: t, standing: standing, saved: saved, revisionless: true}
	s.edit(t, remote, currentProfile(saved, nil), map[string]any{"displayName": "B", "avatarBlob": testkit.TestJPEG(4, 4), "avatarMimeType": "image/jpeg"})
	require.NotNil(t, remote.upload)
	s.bound(t, standing.Commit.Rev)
	assert.Equal(t, "B", s.row(t).DisplayName)
	assert.Equal(t, profileAvatarA, s.row(t).AvatarCID)
	refs := readProfileBlobRows(t, s.db, orderedURI)
	require.Len(t, refs, 1)
	assert.True(t, refs[0].active)
	assert.Equal(t, profileAvatarA, refs[0].blobCID)
}

func TestProfileWriteThroughRollback(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	saved := savedBridgeProfile(t, testkit.TID())
	before := s.progress(t)
	_, err := s.db.ExecContext(s.ctx, `CREATE FUNCTION reject_save() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'failed profile commit'; END $$;
 CREATE CONSTRAINT TRIGGER reject_save AFTER INSERT OR UPDATE ON jetstream_record_revs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_save()`)
	require.NoError(t, err)
	s.save(t, saved, false, currentProfile(saved, nil), nil)
	assert.Equal(t, before, s.progress(t))
	s.empty(t)
	assert.Empty(t, readProfileBlobRows(t, s.db, orderedURI))
	_, err = s.db.ExecContext(s.ctx, `DROP TRIGGER reject_save ON jetstream_record_revs`)
	require.NoError(t, err)
	s.deliverCurrent(t, saved, saved)
	s.bound(t, saved.Commit.Rev)
	assert.Equal(t, saved.Commit.Rev, s.progress(t).Completed)
	assert.Equal(t, "B", s.row(t).DisplayName)
	assert.Equal(t, "example.org", s.row(t).Origin)
	assert.Equal(t, profileAvatarA, s.row(t).AvatarCID)
}
