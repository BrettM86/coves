//go:build integration

package moderation_test

import (
	"context"
	"errors"
	"testing"

	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Recovery of community content label procedures against real Postgres: a
// lost PDS response settled by the firehose copy of the commit before any
// retry, a completed label's own copy delivered twice, and an unanswered
// write settled by the expiry sweep. The contentLabel events go through the
// production post consumer wired to chunk 01's content label repository; the
// community repo is faked, the index, intents, decisions and actions are real.

// loseLabelResponse has M mark the subject while the PDS commits the write at
// head one and the response is lost: the procedure reads as unavailable, the
// intent stays open, the record stands, and nothing is logged yet.
func (f *communityLabelDBFixture) loseLabelResponse(t *testing.T, subject labelDBSubject, version int64) {
	t.Helper()
	f.loseLabelResponseBy(t, rosterModerator, subject, version)
}

// loseLabelResponseBy is loseLabelResponse with actorDID marking the subject.
func (f *communityLabelDBFixture) loseLabelResponseBy(t *testing.T, actorDID string, subject labelDBSubject, version int64) {
	t.Helper()
	f.repo.applyThenErr = errors.New("pds: connection reset by peer")

	_, err := f.labelContent(actorDID, subject, version, "label-1")

	require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "the lost response reads as unavailable")
	require.Equal(t, []storedIntent{{State: "open"}}, f.labelIntents(t, subject), "the intent stays open")
	require.NotNil(t, f.labelRecord(subject), "the committed record stands in the community repo")
	require.Empty(t, f.labelActions(t, subject), "no action yet")
	require.Equal(t, version, f.labelVersion(t, subject), "the version is unchanged")
}

// B13: M's label commits at head one and the response is lost. The firehose
// copy of that commit (its rev, the CID the repo gave the record and the same
// body) arrives before any retry and completes the open intent with M: one
// local label action naming M, one version advance, the decision active. The
// same-key retry then returns the completed result and writes nothing.
func TestCommunityLabelFirehoseDB_LostLabelResponseFirehoseFirst(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedDecodableLabelSubject(t, kind)
			f.requireUnlabelled(t, subject)
			version := f.labelVersion(t, subject)
			f.loseLabelResponse(t, subject, version)
			record := f.labelRecord(subject)

			f.deliverContentLabel(t, "create", subject, rosterHeadOneRev, record.CID, record.Value)

			labelled := []storedLabelAction{localLabelAction(moderation.ActionLabel, rosterModerator, false, subject)}
			assert.Equal(t, labelled, f.labelActions(t, subject), "the copy logs one local label action naming M")
			assert.Equal(t, version+1, f.labelVersion(t, subject), "the version advanced once")
			assert.Equal(t, []storedIntent{{State: "completed", CommitRev: rosterHeadOneRev}}, f.labelIntents(t, subject),
				"the copy completes the intent at its rev")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists && decision.Active, "rosteralpha's nsfw label decision is active")
			ids := f.labelActionIDs(t, subject)
			require.Len(t, ids, 1, "one label action")
			assert.Equal(t, ids[0], decision.ActionID, "the decision points to the one action")

			result, err := f.labelContent(rosterModerator, subject, version, "label-1")

			require.NoError(t, err, "the same-key retry returns the completed result")
			require.NotNil(t, result)
			assert.Equal(t, ids[0], result.ActionID, "the result names the one action")
			assert.Equal(t, version+1, result.Version)
			assert.Equal(t, subject.RecordURI, result.RecordURI)
			assert.Equal(t, labelled, f.labelActions(t, subject), "the retry logs no action")
			assert.Equal(t, version+1, f.labelVersion(t, subject), "the retry leaves the version")
			assert.Equal(t, 1, f.labelWrites(), "the retry sends no second write")
		})
	}
}

// B13: rosteralpha's mark stands (seedMark, head one); M's retraction deletes
// the record at head two and the response is lost. The firehose copy of the
// delete arrives before any retry and completes the open intent with M: one
// local retract-label action naming M, one version advance, the decision
// inactive. The same-key retry then returns the completed result and writes
// nothing.
func TestCommunityLabelFirehoseDB_LostRetractResponseFirehoseFirst(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedDecodableLabelSubject(t, kind)
			f.seedMark(t, rosterCommunity, subject)
			version := f.labelVersion(t, subject)
			marked := f.labelActions(t, subject)
			writesBefore := f.labelWrites()
			f.repo.applyThenErr = errors.New("pds: connection reset by peer")

			_, err := f.retractContentLabel(rosterModerator, subject, version, "retract-1")

			require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "the lost response reads as unavailable")
			require.Equal(t, []storedIntent{{State: "open"}}, f.labelIntents(t, subject), "the intent stays open")
			require.Nil(t, f.labelRecord(subject), "the committed delete removed the record")
			require.Equal(t, marked, f.labelActions(t, subject), "no action yet")

			f.deliverContentLabel(t, "delete", subject, rosterHeadTwoRev, "", nil)

			retracted := append(append([]storedLabelAction(nil), marked...),
				localLabelAction(moderation.ActionRetractLabel, rosterModerator, false, subject))
			assert.Equal(t, retracted, f.labelActions(t, subject), "the copy logs one local retract-label action naming M")
			assert.Equal(t, version+1, f.labelVersion(t, subject), "the version advanced once")
			assert.Equal(t, []storedIntent{{State: "completed", CommitRev: rosterHeadTwoRev}}, f.labelIntents(t, subject),
				"the copy completes the intent at its rev")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists, "the decision row stays")
			assert.False(t, decision.Active, "rosteralpha's nsfw label decision is inactive")
			ids := f.labelActionIDs(t, subject)
			require.Len(t, ids, len(retracted))

			result, err := f.retractContentLabel(rosterModerator, subject, version, "retract-1")

			require.NoError(t, err, "the same-key retry returns the completed result")
			require.NotNil(t, result)
			assert.Equal(t, ids[len(ids)-1], result.ActionID, "the result names the retract-label action")
			assert.Equal(t, version+1, result.Version)
			assert.Equal(t, subject.RecordURI, result.RecordURI)
			assert.Equal(t, retracted, f.labelActions(t, subject), "the retry logs no action")
			assert.Equal(t, version+1, f.labelVersion(t, subject), "the retry leaves the version")
			assert.Equal(t, writesBefore+1, f.labelWrites(), "the retry sends no second write")
		})
	}
}

// B13: M's label completes locally; its firehose copy then arrives twice and
// changes nothing: one action, the same version, the decision still active on
// that action.
func TestCommunityLabelFirehoseDB_LocalLabelThenItsCopyTwice(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedDecodableLabelSubject(t, kind)
			f.requireUnlabelled(t, subject)
			version := f.labelVersion(t, subject)

			result, err := f.labelContent(rosterModerator, subject, version, "label-1")

			require.NoError(t, err, "M marks the subject")
			require.NotNil(t, result)
			record := f.labelRecord(subject)
			require.NotNil(t, record, "the record stands in the community repo")
			labelled := []storedLabelAction{localLabelAction(moderation.ActionLabel, rosterModerator, false, subject)}
			require.Equal(t, labelled, f.labelActions(t, subject), "one label action")
			require.Equal(t, version+1, f.labelVersion(t, subject))

			for i := 0; i < 2; i++ {
				f.deliverContentLabel(t, "create", subject, rosterHeadOneRev, record.CID, record.Value)
			}

			assert.Equal(t, labelled, f.labelActions(t, subject), "the copies log no action")
			assert.Equal(t, version+1, f.labelVersion(t, subject), "the copies leave the version")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists && decision.Active, "the decision stays active")
			assert.Equal(t, result.ActionID, decision.ActionID, "the decision still points to M's action")
			assert.Equal(t, []storedIntent{{State: "completed", CommitRev: rosterHeadOneRev}}, f.labelIntents(t, subject))
		})
	}
}

// B13: M's label commits at head one and the response is lost; no retry and
// no firehose copy arrive. Past the intent's expiry the sweep completes it
// once: one local label action naming M, one version advance, the decision
// active. A second sweep changes nothing.
func TestCommunityLabelFirehoseDB_SweepCompletesALostLabel(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedDecodableLabelSubject(t, kind)
			f.requireUnlabelled(t, subject)
			version := f.labelVersion(t, subject)
			f.loseLabelResponse(t, subject, version)
			f.pastIntentExpiry()

			swept, err := f.service.SweepExpiredIntents(context.Background())

			require.NoError(t, err)
			assert.Equal(t, 1, swept, "the sweep settles the one expired intent")
			labelled := []storedLabelAction{localLabelAction(moderation.ActionLabel, rosterModerator, false, subject)}
			assert.Equal(t, labelled, f.labelActions(t, subject), "one local label action names M")
			assert.Equal(t, version+1, f.labelVersion(t, subject), "the version advanced once")
			assert.Equal(t, []storedIntent{{State: "completed", CommitRev: rosterHeadOneRev}}, f.labelIntents(t, subject),
				"the sweep completes the intent at the committed rev")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists && decision.Active, "rosteralpha's nsfw label decision is active")
			ids := f.labelActionIDs(t, subject)

			swept, err = f.service.SweepExpiredIntents(context.Background())

			require.NoError(t, err)
			assert.Equal(t, 0, swept, "a second sweep finds nothing to settle")
			assert.Equal(t, ids, f.labelActionIDs(t, subject), "the second sweep logs no action")
			assert.Equal(t, version+1, f.labelVersion(t, subject), "the second sweep leaves the version")
			assert.Equal(t, 1, f.labelWrites(), "nothing is written again")
		})
	}
}
