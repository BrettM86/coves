//go:build integration

package moderation_test

import (
	"context"
	"errors"
	"testing"

	"Coves/internal/core/moderation"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community content label procedures meeting the subject author's account
// erasure, and the firehose matching a label intent by its record's CID,
// against real Postgres.

// eraseLabelSubjectAuthor erases the author of the seeded label subjects
// through the production user repository.
func (f *communityLabelDBFixture) eraseLabelSubjectAuthor(t *testing.T) {
	t.Helper()
	require.NoError(t, postgres.NewUserRepository(f.db).Delete(context.Background(), postDBAuthor),
		"fixture: the subject's author is erased")
}

// labelRecordRows is how many community_content_label_records rows name the
// subject.
func (f *communityLabelDBFixture) labelRecordRows(t *testing.T, subject labelDBSubject) int {
	t.Helper()
	var count int
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM community_content_label_records WHERE subject_uri = $1`,
		subject.URI).Scan(&count))
	return count
}

// M's label commits and the response is lost; the subject's author is then
// erased (a retry now finds no subject to resolve). Past the intent's expiry
// the sweep completes it without indexing a contentLabel record on the erased
// author's subject or applying a mark: no action, no decision.
func TestCommunityLabelErasureDB_SweepAfterTheAuthorsErasureIndexesNothing(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedLabelSubject(t, kind)
			version := f.labelVersion(t, subject)
			f.loseLabelResponse(t, subject, version)
			f.eraseLabelSubjectAuthor(t)
			require.Zero(t, f.labelRecordRows(t, subject), "the erasure leaves no record row")
			f.pastIntentExpiry()

			swept, err := f.service.SweepExpiredIntents(context.Background())

			require.NoError(t, err)
			assert.Equal(t, 1, swept, "the sweep settles the one expired intent")
			assert.Zero(t, f.labelRecordRows(t, subject), "no record row names the erased author's subject")
			assert.False(t, f.labelDecision(t, subject).Exists, "no label decision is made")
			assert.Empty(t, f.labelActions(t, subject), "no label action is logged")
			assert.Equal(t, []storedIntent{{State: "completed", CommitRev: rosterHeadOneRev}}, f.labelIntents(t, subject),
				"the intent completes at the committed rev")
		})
	}
}

// rosteralpha's mark stands (seedMark) and the subject's author is erased:
// the erasure deletes the record row but keeps the active decision and the
// record in the community repo. M's retraction deletes the record, retracts
// the stranded decision naming M and advances the version once; a second
// retraction finds no mark and is already applied, writing nothing.
func TestCommunityLabelErasureDB_RetractAfterTheAuthorsErasure(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedLabelSubject(t, kind)
			f.seedMark(t, rosterCommunity, subject)
			marked := f.labelActions(t, subject)
			f.eraseLabelSubjectAuthor(t)
			require.Zero(t, f.labelRecordRows(t, subject), "the erasure deletes the record row")
			require.True(t, f.labelDecision(t, subject).Active, "the erasure keeps the decision")
			version := f.labelVersion(t, subject)

			result, err := f.retractContentLabel(rosterModerator, subject, version, "retract-1")

			require.NoError(t, err, "M retracts the stranded mark")
			require.NotNil(t, result)
			assert.False(t, result.AlreadyApplied)
			assert.Nil(t, f.labelRecord(subject), "the record is deleted from the community repo")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists, "the decision row stays")
			assert.False(t, decision.Active, "the decision is retracted")
			retracted := append(append([]storedLabelAction(nil), marked...),
				localLabelAction(moderation.ActionRetractLabel, rosterModerator, false, subject))
			assert.Equal(t, retracted, f.labelActions(t, subject), "one local retract-label names M")
			assert.Equal(t, version+1, f.labelVersion(t, subject), "the version advanced once")
			assert.Equal(t, version+1, result.Version)
			writes := f.labelWrites()

			again, err := f.retractContentLabel(rosterModerator, subject, version+1, "retract-2")

			require.NoError(t, err, "a second retraction is answered")
			require.NotNil(t, again)
			assert.True(t, again.AlreadyApplied, "no mark is left to retract")
			assert.Equal(t, writes, f.labelWrites(), "the second retraction writes nothing")
			assert.Equal(t, retracted, f.labelActions(t, subject), "the second retraction logs nothing")
		})
	}
}

// rosteralpha's mark stands (seedMark, head one) and the subject's author is
// erased: the record row is deleted, the decision stays active. M's
// retraction deletes the record at head two and the response is lost. The
// firehose copy of the delete arrives first and finds no record row: the
// decision still active marks it as the intent's commit, so it completes the
// intent at head two. M's same-key retry is then answered from the completed
// intent, or past its expiry the sweep finds nothing open: either way the
// stranded decision is retracted, one local retract-label names M, and the
// version advances exactly once.
func TestCommunityLabelErasureDB_LostRetractAfterTheAuthorsErasureFirehoseFirst(t *testing.T) {
	t.Parallel()
	settlements := []struct {
		name   string
		settle func(t *testing.T, f *communityLabelDBFixture, subject labelDBSubject, version int64)
	}{
		{
			name: "same-key retry",
			settle: func(t *testing.T, f *communityLabelDBFixture, subject labelDBSubject, version int64) {
				result, err := f.retractContentLabel(rosterModerator, subject, version, "retract-1")
				require.NoError(t, err, "the same-key retry settles the retraction")
				require.NotNil(t, result)
				assert.Equal(t, version+1, result.Version)
			},
		},
		{
			name: "sweep",
			settle: func(t *testing.T, f *communityLabelDBFixture, subject labelDBSubject, version int64) {
				f.pastIntentExpiry()
				swept, err := f.service.SweepExpiredIntents(context.Background())
				require.NoError(t, err)
				assert.Zero(t, swept, "the firehose delete already completed the intent")
			},
		},
	}
	for _, settlement := range settlements {
		for _, kind := range labelSubjectKinds {
			t.Run(settlement.name+"/"+kind, func(t *testing.T) {
				t.Parallel()
				f := newCommunityLabelDBFixture(t)
				subject := f.seedLabelSubject(t, kind)
				f.seedMark(t, rosterCommunity, subject)
				marked := f.labelActions(t, subject)
				f.eraseLabelSubjectAuthor(t)
				require.Zero(t, f.labelRecordRows(t, subject), "the erasure deletes the record row")
				require.True(t, f.labelDecision(t, subject).Active, "the erasure keeps the decision")
				version := f.labelVersion(t, subject)
				f.repo.applyThenErr = errors.New("pds: connection reset by peer")

				_, err := f.retractContentLabel(rosterModerator, subject, version, "retract-1")

				require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "the lost response reads as unavailable")
				require.Equal(t, []storedIntent{{State: "open"}}, f.labelIntents(t, subject), "the intent stays open")
				require.Nil(t, f.labelRecord(subject), "the committed delete removed the record")

				_, err = postgres.NewCommunityContentLabelRepository(f.db, fixtures.ModerationOutcomeGates(t)).DeleteContentLabel(context.Background(),
					rosterCommunity, subject.RecordKey, rosterHeadTwoRev)
				require.NoError(t, err, "the firehose delete at head two is handled")

				settlement.settle(t, f, subject, version)

				decision := f.labelDecision(t, subject)
				assert.True(t, decision.Exists, "the decision row stays")
				assert.False(t, decision.Active, "the stranded decision is retracted")
				retracted := append(append([]storedLabelAction(nil), marked...),
					localLabelAction(moderation.ActionRetractLabel, rosterModerator, false, subject))
				assert.Equal(t, retracted, f.labelActions(t, subject), "one local retract-label names M")
				assert.Equal(t, version+1, f.labelVersion(t, subject), "the version advanced once")
				assert.Equal(t, []storedIntent{{State: "completed", CommitRev: rosterHeadTwoRev}}, f.labelIntents(t, subject),
					"the intent completes at the delete's rev")
			})
		}
	}
}

// M's label commits at head one and the response is lost. A different
// record under the same key, written in the same second for the same subject
// and value by another moderator, arrives from the firehose at a later rev:
// its CID is not the intent's record's, so it does not complete M's intent.
// It indexes as an actorless inherited mark and the intent stays open.
func TestCommunityLabelFirehoseDB_AnotherRecordDoesNotCompleteTheIntent(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedDecodableLabelSubject(t, kind)
			version := f.labelVersion(t, subject)
			f.loseLabelResponse(t, subject, version)
			other := labelRecordBody(subject, rosterSecondModerator)

			f.deliverContentLabel(t, "create", subject, rosterHeadTwoRev, labelBodyCID(t, other), other)

			assert.Equal(t, []storedIntent{{State: "open"}}, f.labelIntents(t, subject), "M's intent stays open")
			inherited := storedLabelAction{
				Action: moderation.ActionLabel, ScopeKind: "community", ScopeCommunityDID: rosterCommunity,
				SubjectURI: subject.URI, LabelValue: "nsfw", Origin: "inherited",
			}
			assert.Equal(t, []storedLabelAction{inherited}, f.labelActions(t, subject),
				"the other record's mark names no actor")
		})
	}
}
