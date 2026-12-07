//go:build integration

package moderation_test

import (
	"testing"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community content label procedures against real Postgres: the real
// community action store, post and comment resolvers, content label resolver
// and role authorizer, the community's PDS repo faked. Outcomes are read back
// from the fake repo, the database and the production read paths, as soon as
// the call returns: no firehose copy is delivered.

// B3, B4: moderator M marks an accepted post, or a comment in a rosteralpha
// thread, nsfw. When LabelContent returns, the contentLabel record stands in
// the community repo at the derived key naming M, the result names it with the
// version advanced by one and the label action, the served view carries
// rosteralpha's community-scope nsfw source, and one local label action names
// M.
func TestCommunityLabelActionsDB_ModeratorLabels(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedLabelSubject(t, kind)
			f.requireUnlabelled(t, subject)
			versionBefore := f.labelVersion(t, subject)
			writesBefore := f.pdsWrites()

			result, err := f.labelContent(rosterModerator, subject, versionBefore, "label-1")

			require.NoError(t, err)
			require.NotNil(t, result, "LabelContent returns its result")
			record := f.labelRecord(subject)
			if assert.NotNil(t, record, "the contentLabel record stands in the community repo") {
				assert.Equal(t, subject.RecordURI, record.URI, "at the key derived from the subject and nsfw")
				assert.Equal(t, subject.WrittenCID, record.CID)
				assert.Equal(t, labelRecordBody(subject, rosterModerator), record.Value,
					"the record names the subject strongRef, nsfw, its createdAt and the moderator")
			}
			assert.Equal(t, writesBefore+1, f.pdsWrites(), "one write to the community repo")
			assert.Equal(t, subject.RecordURI, result.RecordURI, "the result names the contentLabel record")
			assert.Equal(t, versionBefore+1, result.Version, "the result carries the version advanced by one")
			assert.Equal(t, versionBefore+1, f.labelVersion(t, subject), "the subject's community version advanced by one")
			assert.False(t, result.AlreadyApplied)
			assert.NotEmpty(t, result.ActionID, "the result names the label action")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists && decision.Active, "rosteralpha's nsfw label decision is active")
			assert.Equal(t, result.ActionID, decision.ActionID, "the decision points to the label action")
			assert.Contains(t, f.servedLabelSources(t, subject), communityNSFWSource,
				"the served view carries rosteralpha's nsfw mark when LabelContent returns")
			assert.Equal(t, []storedLabelAction{
				localLabelAction(moderation.ActionLabel, rosterModerator, false, subject),
			}, f.labelActions(t, subject), "one local label action names the moderator")
		})
	}
}

// B5: a repeat label of a marked subject is already applied and changes
// nothing; a second moderator M2 retracts the mark (record deleted, decision
// inactive, served source dropped, one retract-label naming M2); a further
// retract with a new key is already applied.
func TestCommunityLabelActionsDB_RepeatAndRetract(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := f.seedLabelSubject(t, kind)
			f.requireUnlabelled(t, subject)
			versionBefore := f.labelVersion(t, subject)

			labelled, err := f.labelContent(rosterModerator, subject, versionBefore, "label-1")
			require.NoError(t, err, "M marks the subject")
			require.NotNil(t, labelled)
			markedVersion := versionBefore + 1
			require.Equal(t, markedVersion, labelled.Version, "the mark advanced the version by one")
			labelActions := []storedLabelAction{localLabelAction(moderation.ActionLabel, rosterModerator, false, subject)}
			require.Equal(t, labelActions, f.labelActions(t, subject), "one label action")
			f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})

			// Repeat label: already applied, nothing written.
			writesBefore := f.pdsWrites()
			repeat, err := f.labelContent(rosterModerator, subject, markedVersion, "label-2")
			require.NoError(t, err)
			require.NotNil(t, repeat)
			assert.True(t, repeat.AlreadyApplied, "a repeat label of a marked subject is already applied")
			assert.Equal(t, markedVersion, repeat.Version, "the repeat leaves the version")
			assert.Equal(t, markedVersion, f.labelVersion(t, subject), "the stored version is unchanged")
			assert.Equal(t, writesBefore, f.pdsWrites(), "the repeat writes nothing to the community repo")
			assert.Equal(t, labelActions, f.labelActions(t, subject), "the repeat logs no action")

			// M2 retracts the mark.
			retracted, err := f.retractContentLabel(rosterSecondModerator, subject, markedVersion, "retract-1")
			require.NoError(t, err)
			require.NotNil(t, retracted, "RetractContentLabel returns its result")
			assert.False(t, retracted.AlreadyApplied)
			assert.Equal(t, subject.RecordURI, retracted.RecordURI, "the result names the contentLabel record")
			assert.Equal(t, markedVersion+1, retracted.Version, "the retract advanced the version by one")
			assert.Equal(t, markedVersion+1, f.labelVersion(t, subject))
			assert.NotEmpty(t, retracted.ActionID, "the result names the retract-label action")
			assert.Nil(t, f.labelRecord(subject), "the contentLabel record is gone from the community repo")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Exists, "the decision row stays")
			assert.False(t, decision.Active, "rosteralpha's nsfw label decision is inactive")
			assert.NotContains(t, f.servedLabelSources(t, subject), communityNSFWSource,
				"the served view drops rosteralpha's mark when RetractContentLabel returns")
			assert.Equal(t, append(append([]storedLabelAction(nil), labelActions...),
				localLabelAction(moderation.ActionRetractLabel, rosterSecondModerator, false, subject)),
				f.labelActions(t, subject), "one retract-label action names the second moderator")

			// Retract again with a new key: no mark, already applied.
			writesBefore = f.pdsWrites()
			again, err := f.retractContentLabel(rosterSecondModerator, subject, markedVersion+1, "retract-2")
			require.NoError(t, err)
			require.NotNil(t, again)
			assert.True(t, again.AlreadyApplied, "a retract with no mark is already applied")
			assert.Equal(t, markedVersion+1, again.Version, "the version is unchanged")
			assert.Equal(t, markedVersion+1, f.labelVersion(t, subject))
			assert.Equal(t, writesBefore, f.pdsWrites(), "nothing is written to the community repo")
			assert.Len(t, f.labelActions(t, subject), 2, "no further action")
		})
	}
}

// B7: the instance admin, holding no role, labels for rosteralpha. The action
// is admin acting and names the admin, and LabelLimits do not bind the admin:
// with one label per moderator and per community per hour, the admin marks two
// posts.
func TestCommunityLabelActionsDB_InstanceAdminActs(t *testing.T) {
	t.Parallel()
	f := newCommunityLabelDBFixture(t)
	first := f.seedLabelSubject(t, labelSubjectPost)
	second := f.seedLabelPost(t, postDBSeedFor("3kpostbeta1"))
	f.requireUnlabelled(t, first)
	f.requireUnlabelled(t, second)
	service := f.serviceWithLabelLimits(moderation.CommunityRemovalLimits{PerModerator: 1, PerCommunity: 1, Window: time.Hour})

	for i, subject := range []labelDBSubject{first, second} {
		if i == 1 {
			f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
		}
		versionBefore := f.labelVersion(t, subject)
		require.EqualValues(t, postDBSeededVersion, versionBefore, "fixture: the post's community version")

		result, err := labelContentWith(service, rosterAdmin, subject, subject.CID, versionBefore, "admin-label-"+subject.RecordKey)

		require.NoErrorf(t, err, "the admin's label %d is not rate limited", i+1)
		require.NotNil(t, result)
		assert.False(t, result.AlreadyApplied)
		assert.Equal(t, subject.RecordURI, result.RecordURI)
		assert.Equal(t, versionBefore+1, result.Version)
		assert.NotEmpty(t, result.ActionID)
		record := f.labelRecord(subject)
		if assert.NotNil(t, record, "the admin's contentLabel record stands") {
			assert.Equal(t, labelRecordBody(subject, rosterAdmin), record.Value, "the record names the acting admin")
		}
		assert.Contains(t, f.servedLabelSources(t, subject), communityNSFWSource)
		assert.Equal(t, []storedLabelAction{
			localLabelAction(moderation.ActionLabel, rosterAdmin, true, subject),
		}, f.labelActions(t, subject), "one admin-acting label action names the admin")
	}
}
