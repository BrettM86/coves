//go:build integration

package moderation_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/communities"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community content label procedures against real Postgres: who is refused,
// which subjects are markable, retracting a mark whatever became of its
// subject, independence from the other label sources, and the version and
// idempotency guards. The real community action store, resolvers and role
// authorizer run; the community's PDS repo is faked.

// labelProcedure is one of the two procedures over a subject: label at the
// subject's indexed CID, or retract.
type labelProcedure struct {
	name string
	// marked: the procedure acts on a subject whose mark stands.
	marked bool
	call   func(service *moderation.CommunityActionService, actorDID string, subject labelDBSubject, expectedVersion int64, key string) (*moderation.CommunityActionResult, error)
}

var labelProcedures = []labelProcedure{
	{
		name: "label",
		call: func(service *moderation.CommunityActionService, actorDID string, subject labelDBSubject, expectedVersion int64, key string) (*moderation.CommunityActionResult, error) {
			return labelContentWith(service, actorDID, subject, subject.CID, expectedVersion, key)
		},
	},
	{
		name:   "retract",
		marked: true,
		call:   retractContentLabelWith,
	},
}

// B6: a request by an account that may not moderate the subject's community
// is Forbidden, for both procedures (a retract acts on a mark indexed without
// the procedures): nothing reaches the community repo, no action or intent is
// written, and the decision and version are unchanged.
func TestCommunityLabelActionsDB_Forbidden(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// unhosted: the subject is a post in postDBUnhostedCommunity, where M
		// holds the moderator role; otherwise an accepted rosteralpha post.
		unhosted bool
		// arrange runs once the subject (and, for a retract, its mark) stands
		// and returns the acting DID.
		arrange func(t *testing.T, f *communityLabelDBFixture) string
		// removedAfterAuthorization: O removes M after M's request is
		// authorized and before its locked re-authorization.
		removedAfterAuthorization bool
	}{
		{
			name: "account holding no role",
			arrange: func(t *testing.T, f *communityLabelDBFixture) string {
				_, err := f.authorizer.Authorize(context.Background(), rosterCommunity, rosterOutsider, communities.RoleModerator)
				require.Error(t, err, "fixture: the outsider holds no role in rosteralpha")
				return rosterOutsider
			},
		},
		{
			name:                      "moderator removed between resolution and the locked re-authorization",
			arrange:                   func(*testing.T, *communityLabelDBFixture) string { return rosterModerator },
			removedAfterAuthorization: true,
		},
		{
			name: "moderator of another community",
			arrange: func(t *testing.T, f *communityLabelDBFixture) string {
				insertRosterCommunity(t, f.db, rosterBeta, "rosterbeta.test", true)
				f.grantModerator(t, rosterBeta, rosterOutsider, "3kbetamoderator1")
				_, err := f.authorizer.Authorize(context.Background(), rosterBeta, rosterOutsider, communities.RoleModerator)
				require.NoError(t, err, "fixture: the outsider moderates rosterbeta")
				return rosterOutsider
			},
		},
		{
			name: "instance-banned moderator",
			arrange: func(t *testing.T, f *communityLabelDBFixture) string {
				f.banAccount(t, rosterModerator)
				require.True(t, f.moderatorRowIndexed(t), "fixture: M still holds the moderator role")
				return rosterModerator
			},
		},
		{
			name:     "moderator of a community this instance does not host",
			unhosted: true,
			arrange: func(t *testing.T, f *communityLabelDBFixture) string {
				_, err := f.authorizer.Authorize(context.Background(), postDBUnhostedCommunity, rosterModerator, communities.RoleModerator)
				require.Error(t, err, "fixture: the authorizer refuses a community it does not host")
				return rosterModerator
			},
		},
		{
			name: "moderator of a community the instance removed",
			arrange: func(t *testing.T, f *communityLabelDBFixture) string {
				f.removeCommunityAtInstance(t, rosterCommunity)
				return rosterModerator
			},
		},
	}
	for _, tt := range tests {
		for _, procedure := range labelProcedures {
			t.Run(tt.name+"/"+procedure.name, func(t *testing.T) {
				t.Parallel()
				f := newCommunityLabelDBFixture(t)
				communityDID := rosterCommunity
				var subject labelDBSubject
				if tt.unhosted {
					communityDID = postDBUnhostedCommunity
					post := f.seedUnhostedCommunityPost(t, postDBSeedFor("3kpostbridged1"))
					subject = labelSubjectIn(communityDID, labelSubjectPost, post.URI, post.CID, post.URI)
					f.grantModerator(t, communityDID, rosterModerator, "3kbridgedmoderator1")
				} else {
					subject = f.seedLabelSubject(t, labelSubjectPost)
				}
				if procedure.marked {
					f.seedMark(t, communityDID, subject)
				}
				actor := tt.arrange(t, f)
				version := f.postVersionIn(t, communityDID, subject.URI)
				writesBefore := f.labelWrites()
				actionsBefore := f.labelActions(t, subject)
				decisionBefore := f.labelDecisionIn(t, communityDID, subject)

				var result *moderation.CommunityActionResult
				var err error
				if tt.removedAfterAuthorization {
					result, err = callWhileOwnerRemovesModerator(t, f, procedure, subject, version)
				} else {
					result, err = procedure.call(f.service, actor, subject, version, "label-forbidden-1")
				}

				assert.ErrorIs(t, err, moderation.ErrForbidden)
				assert.Nil(t, result, "a refused request has no result")
				assert.Equal(t, writesBefore, f.labelWrites(), "no contentLabel write reaches the community repo")
				assert.Equal(t, actionsBefore, f.labelActions(t, subject), "no label action is written")
				assert.Empty(t, f.labelIntents(t, subject), "no label intent is stored")
				assert.Equal(t, decisionBefore, f.labelDecisionIn(t, communityDID, subject), "the decision is unchanged")
				assert.Equal(t, version, f.postVersionIn(t, communityDID, subject.URI), "the version is unchanged")
				if communityDID == rosterCommunity {
					if procedure.marked {
						assert.NotNil(t, f.labelRecord(subject), "the mark's record still stands")
					} else {
						assert.Nil(t, f.labelRecord(subject), "no contentLabel record stands")
					}
				}
			})
		}
	}
}

// callWhileOwnerRemovesModerator runs M's request on a service that pauses it
// after authorization, removes M as O while it is paused, then resumes it and
// returns its outcome.
func callWhileOwnerRemovesModerator(t *testing.T, f *communityLabelDBFixture, procedure labelProcedure, subject labelDBSubject, version int64) (*moderation.CommunityActionResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	type outcome struct {
		result *moderation.CommunityActionResult
		err    error
	}
	paused := make(chan struct{})
	resume := make(chan struct{})
	service := f.serviceWithHooks(moderation.CommunityActionHooks{
		AfterAuthorize: func(context.Context) {
			close(paused)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		},
	})
	done := make(chan outcome, 1)
	go func() {
		result, err := procedure.call(service, rosterModerator, subject, version, "label-forbidden-1")
		done <- outcome{result, err}
	}()
	select {
	case <-paused:
	case got := <-done:
		t.Fatalf("M's request returned before pausing after authorization: %v", got.err)
	case <-ctx.Done():
		t.Fatal("M's request never reached the after-authorize pause")
	}

	_, err := f.remove(ctx, rosterOwner, "remove-role-m")
	require.NoError(t, err, "fixture: O removes M while M's request is paused")
	require.False(t, f.moderatorRowIndexed(t), "fixture: M no longer holds the moderator role")
	close(resume)

	select {
	case got := <-done:
		return got.result, got.err
	case <-ctx.Done():
		t.Fatal("M's request did not finish after resuming")
		return nil, nil
	}
}

// B8: which subjects a moderator may mark. A subject that is not indexed in
// the community, deleted by its author, removed by the community or the
// instance, not admitted, or reviewed at a stale CID is refused and nothing is
// written; pending and pending-reacceptance posts, and a nested comment whose
// parent chain reaches rosteralpha's post while its root names rosterbeta's,
// are marked in rosteralpha.
func TestCommunityLabelActionsDB_LabelRefusalsAndAdmission(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// subject seeds the subject in the state under test.
		subject func(t *testing.T, f *communityLabelDBFixture) labelDBSubject
		// reviewedCID, when set, is the CID the moderator reviewed.
		reviewedCID string
		wantErr     error // nil: the subject is marked
	}{
		{
			name: "post not indexed",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				uri := "at://" + postDBAuthor + "/" + moderation.PostV2Collection + "/3kpostunindexed1"
				var indexed int
				require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM posts WHERE uri = $1`, uri).Scan(&indexed))
				require.Zero(t, indexed, "fixture: the post is not indexed")
				subject := labelSubjectFor(labelSubjectPost, uri, "bafyreipost3kpostunindexed1", uri)
				f.setLabelWriteCID(subject)
				return subject
			},
			wantErr: moderation.ErrPostNotFound,
		},
		{
			name: "post deleted by its author",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				subject := f.seedLabelSubject(t, labelSubjectPost)
				f.authorDeletes(t, subject)
				return subject
			},
			wantErr: moderation.ErrPostNotFound,
		},
		{
			name: "comment deleted by its author",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				subject := f.seedLabelSubject(t, labelSubjectComment)
				f.authorDeletes(t, subject)
				return subject
			},
			wantErr: moderation.ErrCommentNotFound,
		},
		{
			name: "post reviewed at a stale CID",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				return f.seedLabelSubject(t, labelSubjectPost)
			},
			reviewedCID: "bafyreipoststalereviewedcid",
			wantErr:     moderation.ErrContentChanged,
		},
		{
			name: "post removed by the community",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				subject := f.seedLabelSubject(t, labelSubjectPost)
				f.removeByCommunity(t, subject)
				return subject
			},
			wantErr: moderation.ErrSubjectRemoved,
		},
		{
			name: "post removed by the instance",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				subject := f.seedLabelSubject(t, labelSubjectPost)
				f.removeAtInstance(t, subject)
				return subject
			},
			wantErr: moderation.ErrSubjectRemoved,
		},
		{
			name: "comment removed by the community",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				subject := f.seedLabelSubject(t, labelSubjectComment)
				f.removeByCommunity(t, subject)
				return subject
			},
			wantErr: moderation.ErrSubjectRemoved,
		},
		{
			name: "comment removed by the instance",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				subject := f.seedLabelSubject(t, labelSubjectComment)
				f.removeAtInstance(t, subject)
				return subject
			},
			wantErr: moderation.ErrSubjectRemoved,
		},
		{
			name: "post rejected by the community",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				subject := f.seedLabelSubject(t, labelSubjectPost)
				f.setAdmissionStatus(t, subject, posts.AdmissionStatusRejected, "")
				return subject
			},
			wantErr: moderation.ErrPostNotFound,
		},
		{
			name: "post with no admission row",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				subject := f.seedLabelSubject(t, labelSubjectPost)
				result, err := f.db.Exec(`DELETE FROM community_post_admissions WHERE community_did = $1 AND post_uri = $2`,
					rosterCommunity, subject.URI)
				require.NoError(t, err)
				affected, err := result.RowsAffected()
				require.NoError(t, err)
				require.EqualValues(t, 1, affected, "fixture: the post's admission row is gone")
				return subject
			},
			wantErr: moderation.ErrPostNotFound,
		},
		{
			name: "pending post",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				subject := f.seedLabelSubject(t, labelSubjectPost)
				f.setAdmissionStatus(t, subject, posts.AdmissionStatusPending, "")
				return subject
			},
		},
		{
			name: "post pending reacceptance",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				subject := f.seedLabelSubject(t, labelSubjectPost)
				f.setAdmissionStatus(t, subject, posts.AdmissionStatusPendingReacceptance, "bafyreipostolderacceptedcid")
				return subject
			},
		},
		{
			name: "nested comment whose parent chain reaches rosteralpha while its root names rosterbeta",
			subject: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				thread := f.seedThread(t)
				insertRosterCommunity(t, f.db, rosterBeta, "rosterbeta.test", true)
				betaPost := f.indexAcceptedPost(t, rosterBeta, postDBSeedFor("3kpostbeta1"))
				nested := f.indexComment(t, "3kcommentnested1", "bafyreiacommentnested1", "a nested reply",
					betaPost.URI, betaPost.CID, thread.Comment.URI, thread.Comment.CID, "")
				subject := labelSubjectFor(labelSubjectComment, nested.URI, nested.CID, thread.Post.URI)
				f.setLabelWriteCID(subject)
				return subject
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := tt.subject(t, f)
			require.False(t, f.labelDecision(t, subject).Exists, "fixture: the subject has no community label decision")
			require.Nil(t, f.labelRecord(subject), "fixture: no contentLabel record stands for the subject")
			require.Empty(t, f.labelActions(t, subject), "fixture: no label action")
			version := f.labelVersion(t, subject)
			reviewedCID := subject.CID
			if tt.reviewedCID != "" {
				reviewedCID = tt.reviewedCID
			}

			result, err := labelContentWith(f.service, rosterModerator, subject, reviewedCID, version, "label-1")

			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				assert.Nil(t, result, "a refused label has no result")
				assert.Zero(t, f.labelWrites(), "no contentLabel write reaches the community repo")
				assert.Nil(t, f.labelRecord(subject), "no contentLabel record stands")
				assert.Empty(t, f.labelActions(t, subject), "no label action is written")
				assert.Empty(t, f.labelIntents(t, subject), "no label intent is stored")
				assert.False(t, f.labelDecision(t, subject).Exists, "no label decision is written")
				assert.Equal(t, version, f.labelVersion(t, subject), "the version is unchanged")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result, "LabelContent returns its result")
			assert.False(t, result.AlreadyApplied)
			assert.Equal(t, subject.RecordURI, result.RecordURI, "the record is in rosteralpha's repo")
			assert.Equal(t, version+1, result.Version, "the version advanced by one")
			assert.Equal(t, 1, f.labelWrites(), "one contentLabel write")
			record := f.labelRecord(subject)
			if assert.NotNil(t, record, "the contentLabel record stands in rosteralpha's repo") {
				assert.Equal(t, labelRecordBody(subject, rosterModerator), record.Value)
			}
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists && decision.Active, "rosteralpha's nsfw label decision is active")
			assert.False(t, f.labelDecisionIn(t, rosterBeta, subject).Exists, "no other community's decision")
			assert.Equal(t, []storedLabelAction{
				localLabelAction(moderation.ActionLabel, rosterModerator, false, subject),
			}, f.labelActions(t, subject), "one local label action names M")
		})
	}
}

// B9: a mark outlives what becomes of its subject. Once a marked post or
// comment is removed by the community or the instance, or deleted by its
// author, a moderator retracts the mark: the record is deleted and the
// decision ends. The same key and request then returns the stored result
// with nothing written, and a fresh retract is already applied rather than
// not found.
func TestCommunityLabelActionsDB_RetractAfterTheSubjectIsGone(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		kind   string
		become func(f *communityLabelDBFixture, t *testing.T, subject labelDBSubject)
	}{
		{name: "post removed by the community", kind: labelSubjectPost, become: (*communityLabelDBFixture).removeByCommunity},
		{name: "post removed by the instance", kind: labelSubjectPost, become: (*communityLabelDBFixture).removeAtInstance},
		{name: "post deleted by its author", kind: labelSubjectPost, become: (*communityLabelDBFixture).authorDeletes},
		{name: "comment removed by the community", kind: labelSubjectComment, become: (*communityLabelDBFixture).removeByCommunity},
		{name: "comment removed by the instance", kind: labelSubjectComment, become: (*communityLabelDBFixture).removeAtInstance},
		{name: "comment deleted by its author", kind: labelSubjectComment, become: (*communityLabelDBFixture).authorDeletes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedLabelSubject(t, tt.kind)
			f.requireUnlabelled(t, subject)
			labelled, err := f.labelContent(rosterModerator, subject, f.labelVersion(t, subject), "label-1")
			require.NoError(t, err, "M marks the subject")
			require.NotNil(t, labelled)
			f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
			tt.become(f, t, subject)
			require.True(t, f.labelDecision(t, subject).Active, "fixture: the mark is active before the retract")
			require.NotNil(t, f.labelRecord(subject), "fixture: the mark's record stands before the retract")
			f.setCommitHead(pds.LatestCommit{CID: commentDBHeadThreeCID, Rev: rosterHeadThreeRev})
			version := f.labelVersion(t, subject)

			retracted, err := f.retractContentLabel(rosterModerator, subject, version, "retract-1")

			require.NoError(t, err, "the mark is retracted whatever became of its subject")
			require.NotNil(t, retracted, "RetractContentLabel returns its result")
			assert.False(t, retracted.AlreadyApplied)
			assert.Equal(t, subject.RecordURI, retracted.RecordURI)
			assert.Equal(t, version+1, retracted.Version, "the retract advanced the version by one")
			assert.NotEmpty(t, retracted.ActionID)
			assert.Nil(t, f.labelRecord(subject), "the contentLabel record is gone from the community repo")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists, "the decision row stays")
			assert.False(t, decision.Active, "rosteralpha's nsfw label decision is inactive")
			actions := []storedLabelAction{
				localLabelAction(moderation.ActionLabel, rosterModerator, false, subject),
				localLabelAction(moderation.ActionRetractLabel, rosterModerator, false, subject),
			}
			assert.Equal(t, actions, f.labelActions(t, subject), "one retract-label action names M")
			writes := f.labelWrites()

			replay, err := f.retractContentLabel(rosterModerator, subject, version, "retract-1")

			require.NoError(t, err, "the same key and request replays")
			assert.Equal(t, retracted, replay, "the replay returns the stored result")
			assert.Equal(t, writes, f.labelWrites(), "the replay writes nothing to the community repo")
			assert.Equal(t, actions, f.labelActions(t, subject), "the replay logs no action")

			again, err := f.retractContentLabel(rosterModerator, subject, version+1, "retract-2")

			require.NoError(t, err, "a fresh retract of the gone subject is not refused as not found")
			require.NotNil(t, again)
			assert.True(t, again.AlreadyApplied, "with no mark the retract is already applied")
			assert.Equal(t, version+1, again.Version, "the version is unchanged")
			assert.Equal(t, writes, f.labelWrites(), "nothing is written to the community repo")
			assert.Equal(t, actions, f.labelActions(t, subject), "no further action")
		})
	}
}

// B10: the community mark is independent of the author's self-label and the
// instance's nsfw label. A moderator marks a self-labelled subject the instance
// has labelled; the author then edits it and the moderator retracts the mark.
// After each step the instance label is still active and the self-label still
// served.
func TestCommunityLabelActionsDB_IndependentOfTheOtherSources(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedLabelSubject(t, kind)
			f.selfLabel(t, subject)
			f.labelAtInstance(t, subject)
			f.requireUnlabelled(t, subject)
			require.Contains(t, f.servedSelfLabels(t, subject), "nsfw", "fixture: the author's self-label is served")
			requireOtherSources := func(step string) {
				t.Helper()
				assert.True(t, f.instanceDecisionActive(t, subject, "label"), "%s: the instance label is still active", step)
				assert.Contains(t, f.servedSelfLabels(t, subject), "nsfw", "%s: the self-label is still served", step)
			}

			labelled, err := f.labelContent(rosterModerator, subject, f.labelVersion(t, subject), "label-1")

			require.NoError(t, err, "M marks the self-labelled, instance-labelled subject")
			require.NotNil(t, labelled)
			assert.False(t, labelled.AlreadyApplied, "the community mark is its own decision")
			assert.True(t, f.labelDecision(t, subject).Active, "rosteralpha's mark is active")
			assert.Contains(t, f.servedLabelSources(t, subject), communityNSFWSource)
			requireOtherSources("after the mark")

			edited := f.editSubject(t, subject, "bafyreisubjecteditedcid")
			f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})

			retracted, err := f.retractContentLabel(rosterModerator, edited, f.labelVersion(t, edited), "retract-1")

			require.NoError(t, err, "M retracts the mark on the edited subject")
			require.NotNil(t, retracted)
			assert.False(t, retracted.AlreadyApplied, "the mark stood across the edit")
			assert.False(t, f.labelDecision(t, subject).Active, "rosteralpha's mark is inactive")
			assert.Nil(t, f.labelRecord(subject), "the contentLabel record is gone")
			assert.NotContains(t, f.servedLabelSources(t, subject), communityNSFWSource)
			requireOtherSources("after the retract")
		})
	}
}

// B11: the version and idempotency guards. A stale expectedVersion is a state
// conflict and writes nothing. Once a label commits, its key replays only the
// identical request: a different expectedVersion or reviewed CID under the
// same key is an idempotency conflict, and the identical request returns the
// stored result with no second write.
func TestCommunityLabelActionsDB_VersionAndIdempotency(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedLabelSubject(t, kind)
			f.requireUnlabelled(t, subject)
			version := f.labelVersion(t, subject)

			stale, err := f.labelContent(rosterModerator, subject, version+1, "label-stale")

			assert.ErrorIs(t, err, moderation.ErrStateConflict, "a stale expectedVersion is a state conflict")
			assert.Nil(t, stale)
			assert.Zero(t, f.labelWrites(), "the stale request writes nothing to the community repo")
			assert.Empty(t, f.labelActions(t, subject), "the stale request logs no action")
			assert.Empty(t, f.labelIntents(t, subject), "the stale request stores no intent")
			assert.Equal(t, version, f.labelVersion(t, subject), "the version is unchanged")

			labelled, err := f.labelContent(rosterModerator, subject, version, "label-1")
			require.NoError(t, err, "M marks the subject")
			require.NotNil(t, labelled)
			actions := []storedLabelAction{localLabelAction(moderation.ActionLabel, rosterModerator, false, subject)}
			require.Equal(t, actions, f.labelActions(t, subject), "one label action")
			require.Equal(t, 1, f.labelWrites(), "one contentLabel write")

			_, err = f.labelContent(rosterModerator, subject, version+1, "label-1")
			assert.ErrorIs(t, err, moderation.ErrIdempotencyConflict, "the key with another expectedVersion")

			_, err = labelContentWith(f.service, rosterModerator, subject, "bafyreianotherreviewedcid", version, "label-1")
			assert.ErrorIs(t, err, moderation.ErrIdempotencyConflict, "the key with only the reviewed CID changed")

			replay, err := f.labelContent(rosterModerator, subject, version, "label-1")
			require.NoError(t, err, "the identical request replays")
			assert.Equal(t, labelled, replay, "the replay returns the stored result")
			assert.Equal(t, 1, f.labelWrites(), "no second contentLabel write")
			assert.Equal(t, actions, f.labelActions(t, subject), "no further action")
			assert.Equal(t, version+1, f.labelVersion(t, subject), "the version advanced once")
		})
	}
}

// B11: the label's write commits at head one and the response is lost. The
// same-key retry, before any firehose copy or intent expiry, completes the
// open intent: one label action naming M, one version advance, no second
// write.
func TestCommunityLabelActionsDB_RetryAfterALostResponse(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedLabelSubject(t, kind)
			f.requireUnlabelled(t, subject)
			version := f.labelVersion(t, subject)
			f.repo.applyThenErr = errors.New("pds: connection reset by peer")

			_, err := f.labelContent(rosterModerator, subject, version, "label-1")

			assert.ErrorIs(t, err, moderation.ErrModerationUnavailable, "the lost response reads as unavailable")
			assert.Equal(t, []storedIntent{{State: "open"}}, f.labelIntents(t, subject), "the intent stays open")
			assert.Equal(t, 1, f.labelWrites(), "the write reached the community repo")
			assert.NotNil(t, f.labelRecord(subject), "the committed record stands")
			assert.Empty(t, f.labelActions(t, subject), "no action yet")
			assert.Equal(t, version, f.labelVersion(t, subject), "the version is unchanged")

			result, err := f.labelContent(rosterModerator, subject, version, "label-1")

			require.NoError(t, err, "the same-key retry settles the lost commit")
			require.NotNil(t, result, "the retry returns its result")
			assert.False(t, result.AlreadyApplied, "the retry completed this intent's own change")
			assert.Equal(t, subject.RecordURI, result.RecordURI)
			assert.Equal(t, version+1, result.Version, "the version advanced once")
			assert.Equal(t, version+1, f.labelVersion(t, subject))
			assert.Equal(t, 1, f.labelWrites(), "the retry sends no second write")
			assert.Equal(t, []storedLabelAction{
				localLabelAction(moderation.ActionLabel, rosterModerator, false, subject),
			}, f.labelActions(t, subject), "one label action names M")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists && decision.Active, "rosteralpha's nsfw label decision is active")
			assert.Equal(t, result.ActionID, decision.ActionID, "the result names the one action")
			assert.Equal(t, []storedIntent{{State: "completed", CommitRev: rosterHeadOneRev}}, f.labelIntents(t, subject),
				"the intent completed at the committed rev")
		})
	}
}
