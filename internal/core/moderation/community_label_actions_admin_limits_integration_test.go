//go:build integration

package moderation_test

import (
	"testing"
	"time"

	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An instance admin is exempt from LabelLimits: with the community already at
// its limit from a moderator's label in the window, the admin's label still
// writes the record, logs one admin-acting action and marks the subject.
func TestCommunityLabelActionsDB_InstanceAdminExemptFromLabelLimits(t *testing.T) {
	t.Parallel()
	f := newCommunityLabelDBFixture(t)
	service := f.serviceWithLabelLimits(moderation.CommunityRemovalLimits{PerModerator: 1, PerCommunity: 1, Window: time.Hour})
	insertLabelRateAction(t, f, "admin-exempt-prior-label", moderation.ActionLabel, rosterModerator,
		labelRatePriorURI("3klabelprior1"), rosterClockStart)
	f.clock.Set(labelRateAttemptAt)

	moderatorSubject := f.seedLabelPost(t, postDBSeedFor("3kadminexempta"))
	_, err := labelContentWith(service, rosterSecondModerator, moderatorSubject, moderatorSubject.CID,
		f.labelVersion(t, moderatorSubject), "admin-exempt-moderator-"+moderatorSubject.RecordKey)
	require.ErrorIs(t, err, moderation.ErrRateLimited, "fixture: the community is at its label limit")

	subject := f.seedLabelPost(t, postDBSeedFor("3kadminexemptb"))
	f.requireUnlabelled(t, subject)
	version := f.labelVersion(t, subject)

	result, err := labelContentWith(service, rosterAdmin, subject, subject.CID, version, "admin-exempt-"+subject.RecordKey)

	require.NoError(t, err, "the admin's label is not rate limited by the community's limit")
	require.NotNil(t, result)
	assert.Equal(t, version+1, result.Version)
	assert.Equal(t, []storedLabelAction{
		localLabelAction(moderation.ActionLabel, rosterAdmin, true, subject),
	}, f.labelActions(t, subject), "one admin-acting label action names the admin")
	decision := f.labelDecision(t, subject)
	assert.True(t, decision.Exists && decision.Active, "the subject is marked")
}
