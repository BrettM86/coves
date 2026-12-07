//go:build integration

package moderation_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Review finding: a community appeal granted by a retraction that completes,
// or is attributed, after the moderator's account was erased names no
// resolver. Account erasure clears admin_reports.resolved_by for the account,
// so a grant written after it must not write the erased DID back.

// sweepExpiredLabelIntent runs the intent sweep past the open retract intent's
// expiry and requires it to settle that one intent.
func (f *communityAppealDBFixture) sweepExpiredLabelIntent(t *testing.T) {
	t.Helper()
	f.pastIntentExpiry()
	swept, err := f.service.SweepExpiredIntents(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, swept, "the sweep settles the one expired intent")
}

// (b) M retracts the mark, the PDS commits the delete and the response is
// lost, then M's account is erased. When the firehose copy of the commit or
// the expiry sweep completes the retraction, the appeal is granted by its
// retract-label with no resolver.
func TestCommunityAppealGrantDB_CompletionAfterTheModeratorsErasureNamesNoResolver(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		complete func(t *testing.T, f *communityAppealDBFixture, subject labelDBSubject)
	}{
		{
			name: "firehose copy of the retraction's commit",
			complete: func(t *testing.T, f *communityAppealDBFixture, subject labelDBSubject) {
				f.deliverContentLabel(t, "delete", subject, rosterHeadTwoRev, "", nil)
			},
		},
		{
			name: "expired-intent sweep",
			complete: func(t *testing.T, f *communityAppealDBFixture, _ labelDBSubject) {
				f.sweepExpiredLabelIntent(t)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityAppealDBFixture(t)
			subject, labelActionID := f.markedAppealSubject(t)
			appealID := f.submitCommunityAppeal(t, subject)
			f.loseRetractResponse(t, subject)

			f.eraseModerator(t)
			tt.complete(t, f, subject)

			intents := f.labelIntents(t, subject)
			require.Len(t, intents, 1)
			require.Equal(t, "completed", intents[0].State, "the completion settles M's intent")
			assert.False(t, f.labelDecision(t, subject).Active, "the mark is no longer active")
			actionIDs := f.labelActionIDs(t, subject)
			require.Len(t, actionIDs, 2, "the action log holds the mark's label and one retract-label")
			assert.Equal(t, []storedAppeal{
				granted(openCommunityAppealOfThePost(appealID, labelActionID), sql.NullString{}, actionIDs[1]),
			}, f.storedAppeals(t, subject), "the appeal is granted with no resolver, not the erased moderator")
		})
	}
}

// (c) The firehose delete of M's retraction arrives with no rev, so it ends
// the mark as an actorless retract-label and grants the appeal with no
// resolver. M's account is then erased, and the expiry sweep completes M's
// intent, attributing that retract-label: the appeal still names no resolver
// and the appellant's appealResolved row names no moderator.
func TestCommunityAppealGrantDB_AttributionAfterTheModeratorsErasureNamesNoResolver(t *testing.T) {
	t.Parallel()
	f := newCommunityAppealDBFixture(t)
	subject, labelActionID := f.markedAppealSubject(t)
	appealID := f.submitCommunityAppeal(t, subject)
	f.loseRetractResponse(t, subject)
	f.deliverContentLabel(t, "delete", subject, "", "", nil)
	actionIDs := f.labelActionIDs(t, subject)
	require.Len(t, actionIDs, 2, "fixture: the unmatched delete logs one retract-label")
	require.Equal(t, "", f.labelActions(t, subject)[1].ActorDID, "fixture: the unmatched delete's retract-label is actorless")
	grantedWithoutResolver := []storedAppeal{
		granted(openCommunityAppealOfThePost(appealID, labelActionID), sql.NullString{}, actionIDs[1]),
	}
	require.Equal(t, grantedWithoutResolver, f.storedAppeals(t, subject), "fixture: the actorless grant has no resolver")

	f.eraseModerator(t)
	f.sweepExpiredLabelIntent(t)

	intents := f.labelIntents(t, subject)
	require.Len(t, intents, 1)
	require.Equal(t, "completed", intents[0].State, "the sweep settles M's intent")
	assert.Equal(t, actionIDs, f.labelActionIDs(t, subject), "the sweep logs no further action")
	assert.Equal(t, grantedWithoutResolver, f.storedAppeals(t, subject),
		"the attribution does not name the erased moderator as the appeal's resolver")
	assert.Equal(t, []storedModerationNotification{
		appealResolvedNotification(markedDecodablePost, appealID, "granted", communityAppealDetail("")),
	}, moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"),
		"the attribution does not name the erased moderator on the appellant's appealResolved row")
}
