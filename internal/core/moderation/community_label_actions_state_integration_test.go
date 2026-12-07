//go:build integration

package moderation_test

import (
	"context"
	"sync"
	"testing"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/moderation"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The community label state a retraction reads is the one of the community
// its mark resolved to, not the one the subject is shown in now; and a label
// or retract whose applyWrites loses the community repo head to an unrelated
// commit (a post acceptance) is re-issued under the new head while its own
// record is as the request found it.

const (
	// labelStateInterveningCID is an unrelated commit (another writer's) that
	// lands in rosteralpha's repo between the action's head read and its
	// applyWrites.
	labelStateInterveningCID = "bafyreiaheadinterveningaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// labelStateOtherRecordCID is a contentLabel record another writer left
	// at the subject's key.
	labelStateOtherRecordCID = "bafyreicontentlabelotherwriter"
)

// serviceBeforeFirstWrite is the fixture's service with change run once, after
// the first intent is stored and before its PDS write: another writer's
// commit landing after the action read the head and the record.
func (f *communityLabelDBFixture) serviceBeforeFirstWrite(change func()) *moderation.CommunityActionService {
	config := f.config
	var once sync.Once
	config.Hooks.BeforeWrite = func(context.Context) { once.Do(change) }
	return moderation.NewCommunityActionService(config)
}

// A marked comment the commenter re-creates under rosterbeta's post is shown
// in rosterbeta; its rosteralpha mark is demoted to held. A retraction
// resolves to rosteralpha (the latest decision) and reads rosteralpha's
// state: with no active mark there it is already applied at rosteralpha's
// version, not refused against rosterbeta's.
func TestCommunityLabelActionsDB_RetractOfAMovedCommentReadsTheMarksCommunity(t *testing.T) {
	t.Parallel()
	f := newCommunityLabelDBFixture(t)
	subject := f.seedLabelSubject(t, labelSubjectComment)
	_, err := f.labelContent(rosterModerator, subject, f.labelVersion(t, subject), "label-1")
	require.NoError(t, err, "M marks the comment")
	insertRosterCommunity(t, f.db, rosterBeta, "rosterbeta.test", true)
	betaPost := f.indexAcceptedPost(t, rosterBeta, postDBSeedFor("3kpostbeta1"))
	_, err = f.db.Exec(`
		UPDATE comments SET root_uri = $2, root_cid = $3, parent_uri = $2, parent_cid = $3 WHERE uri = $1
	`, subject.URI, betaPost.URI, betaPost.CID)
	require.NoError(t, err, "fixture: the comment is re-created under rosterbeta's post")
	require.NoError(t, postgres.NewCommunityContentLabelRepository(f.db, fixtures.ModerationOutcomeGates(t)).ApplyHeldForComment(context.Background(), subject.URI),
		"fixture: the moved comment's mark is reconciled")
	require.False(t, f.labelDecision(t, subject).Active, "fixture: rosteralpha's mark is demoted")
	version := f.labelVersion(t, subject)
	require.NotZero(t, version, "fixture: the comment has a rosteralpha version")
	writes := f.labelWrites()

	result, err := f.retractContentLabel(rosterModerator, subject, version, "retract-1")

	require.NoError(t, err, "the retraction reads rosteralpha's state, where the request resolved")
	require.NotNil(t, result)
	assert.True(t, result.AlreadyApplied, "rosteralpha has no active mark")
	assert.Equal(t, version, result.Version, "the result carries rosteralpha's version")
	assert.Equal(t, subject.RecordURI, result.RecordURI)
	assert.Equal(t, writes, f.labelWrites(), "nothing is written")
}

// A retraction repeated after its subject is no longer indexed at all (the
// comment row is gone) resolves to the community of the inactive decision
// and is already applied at that community's version.
func TestCommunityLabelActionsDB_RepeatRetractOfAnUnindexedSubject(t *testing.T) {
	t.Parallel()
	f := newCommunityLabelDBFixture(t)
	subject := f.seedLabelSubject(t, labelSubjectComment)
	_, err := f.labelContent(rosterModerator, subject, f.labelVersion(t, subject), "label-1")
	require.NoError(t, err, "M marks the comment")
	f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
	retracted, err := f.retractContentLabel(rosterModerator, subject, f.labelVersion(t, subject), "retract-1")
	require.NoError(t, err, "M retracts the mark")
	require.False(t, retracted.AlreadyApplied)
	_, err = f.db.Exec(`DELETE FROM comments WHERE uri = $1`, subject.URI)
	require.NoError(t, err, "fixture: the comment is no longer indexed")
	version := f.labelVersion(t, subject)
	require.Equal(t, retracted.Version, version)
	writes := f.labelWrites()

	again, err := f.retractContentLabel(rosterModerator, subject, version, "retract-2")

	require.NoError(t, err, "a repeat retract with no active mark is not a conflict")
	require.NotNil(t, again)
	assert.True(t, again.AlreadyApplied)
	assert.Equal(t, version, again.Version)
	assert.Equal(t, writes, f.labelWrites(), "nothing is written")
}

// A label or retract whose first applyWrites is refused because an unrelated
// commit moved the head, while the contentLabel record is as the request
// found it, is re-issued under the new head and succeeds: one decision
// change, the version advanced once, the intent completed.
func TestCommunityLabelActionsDB_SwapConflictWithTheRecordUnchangedRetries(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"label", "retract"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedLabelSubject(t, labelSubjectPost)
			intervening := pds.LatestCommit{CID: labelStateInterveningCID, Rev: "3krosterrev005"}
			if op == "retract" {
				f.seedMark(t, rosterCommunity, subject)
				intervening.Rev = "3krosterrev015"
			}
			version := f.labelVersion(t, subject)
			batches := len(f.repo.batchesSnapshot())
			service := f.serviceBeforeFirstWrite(func() { f.repo.landCommit(intervening) })

			var result *moderation.CommunityActionResult
			var err error
			if op == "label" {
				result, err = labelContentWith(service, rosterModerator, subject, subject.CID, version, "key-1")
			} else {
				result, err = retractContentLabelWith(service, rosterModerator, subject, version, "key-1")
			}

			require.NoError(t, err, "the record is unchanged, so the write is re-issued under the new head")
			require.NotNil(t, result)
			assert.False(t, result.AlreadyApplied)
			assert.Equal(t, version+1, result.Version, "the version advanced once")
			assert.Equal(t, version+1, f.labelVersion(t, subject))
			sent := f.repo.batchesSnapshot()[batches:]
			require.Len(t, sent, 2, "the refused batch and its re-issue")
			assert.Equal(t, labelStateInterveningCID, sent[1].swapCommit, "the re-issue is guarded by the new head")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists)
			assert.Equal(t, op == "label", decision.Active)
			if op == "label" {
				assert.NotNil(t, f.labelRecord(subject), "the record stands")
			} else {
				assert.Nil(t, f.labelRecord(subject), "the record is gone")
			}
			intents := f.labelIntents(t, subject)
			require.Len(t, intents, 1)
			assert.Equal(t, "completed", intents[0].State)
		})
	}
}

// A label whose first applyWrites is refused because another writer created
// the contentLabel record since the request read it is StateConflict: the
// intent fails and nothing is re-issued.
func TestCommunityLabelActionsDB_SwapConflictWithTheRecordChangedConflicts(t *testing.T) {
	t.Parallel()
	f := newCommunityLabelDBFixture(t)
	subject := f.seedLabelSubject(t, labelSubjectPost)
	version := f.labelVersion(t, subject)
	batches := len(f.repo.batchesSnapshot())
	service := f.serviceBeforeFirstWrite(func() {
		f.repo.landCommit(pds.LatestCommit{CID: labelStateInterveningCID, Rev: "3krosterrev005"})
		f.repo.setPostRecord(moderation.ContentLabelCollection, subject.RecordKey, labelStateOtherRecordCID,
			labelRecordBody(subject, rosterSecondModerator))
	})

	result, err := labelContentWith(service, rosterModerator, subject, subject.CID, version, "key-1")

	require.ErrorIs(t, err, moderation.ErrStateConflict)
	assert.Nil(t, result)
	assert.Len(t, f.repo.batchesSnapshot()[batches:], 1, "the refused batch is not re-issued")
	assert.Equal(t, version, f.labelVersion(t, subject), "the version is unchanged")
	assert.False(t, f.labelDecision(t, subject).Exists, "no decision")
	intents := f.labelIntents(t, subject)
	require.Len(t, intents, 1)
	assert.Equal(t, "failed", intents[0].State)
}
