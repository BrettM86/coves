//go:build integration

package moderation_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"Coves/internal/core/moderation"
	"Coves/internal/db/postgres"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Nobody is notified of their own community moderation action (PRD § 4.9,
// notifications PRD § 4.1): a moderator's mark on their own content held at
// completion and applied later, and the grant of a moderator's own community
// appeal, whether the grant names them at once or by late attribution.

// labelHeldBy has actorDID mark the subject while, between the intent and its
// PDS write, the post moves to rosterbeta: the completion finds the subject
// shown in another community, so the mark is held and the actor's label is
// logged without a decision.
func (f *communityLabelDBFixture) labelHeldBy(t *testing.T, actorDID string, subject labelDBSubject) {
	t.Helper()
	insertRosterCommunity(t, f.db, rosterBeta, "rosterbeta.test", true)
	service := f.serviceBeforeFirstWrite(func() {
		_, err := f.db.Exec(`UPDATE posts SET community_did = $2 WHERE uri = $1`, subject.URI, rosterBeta)
		require.NoError(t, err, "fixture: the post is shown in rosterbeta")
	})

	_, err := labelContentWith(service, actorDID, subject, subject.CID, f.labelVersion(t, subject), "label-1")

	require.NoError(t, err, "fixture: the mark completes")
	require.False(t, f.labelDecision(t, subject).Active, "fixture: the mark is held")
	require.Len(t, f.labelActionIDs(t, subject), 1, "fixture: the actor's label is logged")
}

// A mark held at its local completion and applied by a later reconcile is
// actorless at application. The subject's author is notified, naming only
// the community, unless the author is the moderator who completed the mark.
func TestCommunityLabelNotificationDB_AHeldMarkAppliedLaterNotifiesNobodyOfTheirOwnMark(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name     string
		actor    string
		wantRows func(eventID string) []storedModerationNotification
	}{
		{
			name: "moderator", actor: rosterModerator,
			wantRows: func(eventID string) []storedModerationNotification {
				return []storedModerationNotification{markNotification(markedDecodablePost, eventID, actorlessMarkDetail())}
			},
		},
		{
			name: "self-mark", actor: postDBAuthor,
			wantRows: func(string) []storedModerationNotification { return []storedModerationNotification{} },
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			now := f.databaseNow(t)
			f.setNotificationActivation(t, now.Add(-30*24*time.Hour))
			if row.actor == postDBAuthor {
				f.grantModerator(t, rosterCommunity, postDBAuthor, "3kauthormoderator1")
			}
			subject := f.seedDecodableLabelSubject(t, labelSubjectPost)
			// The PDS gives the actor's record its body's own CID.
			subject.WrittenCID = labelBodyCID(t, labelRecordBody(subject, row.actor))
			f.setLabelWriteCID(subject)
			f.labelHeldBy(t, row.actor, subject)
			require.Empty(t, f.markNotifications(t), "fixture: a held mark notifies nobody")
			// The fixture clock's createdAt is weeks old; an hour-old record
			// is fresh, so the actorless application notifies.
			_, err := f.db.Exec(`UPDATE community_content_label_records SET record_created_at = $2 WHERE subject_uri = $1`,
				subject.URI, now.Add(-time.Hour))
			require.NoError(t, err, "fixture: the record is an hour old")
			_, err = f.db.Exec(`UPDATE posts SET community_did = $2 WHERE uri = $1`, subject.URI, rosterCommunity)
			require.NoError(t, err, "fixture: the post is shown in rosteralpha again")

			require.NoError(t, postgres.NewCommunityContentLabelRepository(f.db, f.outcomeGates).ApplyHeldForPost(context.Background(), subject.URI))

			require.True(t, f.labelDecision(t, subject).Active, "the reconcile applies the held mark")
			ids := f.labelActionIDs(t, subject)
			require.Len(t, ids, 2, "the actor's label and the reconcile's application")
			assert.Equal(t, row.wantRows(ids[1]), f.markNotifications(t), "the author's rows after the application")
		})
	}
}

// The appellant moderates the community and retracts the mark they appealed:
// the retraction grants their appeal, resolved by them, and writes no
// appealResolved row.
func TestCommunityAppealGrantDB_TheAppellantsOwnRetractionNotifiesNobody(t *testing.T) {
	t.Parallel()
	f := newCommunityAppealDBFixture(t)
	subject, labelActionID := f.markedAppealSubject(t)
	appealID := f.submitCommunityAppeal(t, subject)
	f.grantModerator(t, rosterCommunity, postDBAuthor, "3kauthormoderator1")
	notificationsBefore := f.notificationRows(t)

	_, err := f.retractContentLabel(postDBAuthor, subject, f.labelVersion(t, subject), "retract-1")

	require.NoError(t, err, "the appellant retracts the mark")
	actionIDs := f.labelActionIDs(t, subject)
	require.Len(t, actionIDs, 2, "the mark's label and the appellant's retract-label")
	assert.Equal(t, []storedAppeal{
		granted(openCommunityAppealOfThePost(appealID, labelActionID), validString(postDBAuthor), actionIDs[1]),
	}, f.storedAppeals(t, subject), "the appeal is granted, resolved by the appellant")
	assert.Empty(t, moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"), "no appealResolved row")
	assert.Equal(t, notificationsBefore, f.notificationRows(t), "the retraction notifies nobody")
}

// The appellant moderates the community and retracts the mark they appealed;
// the response is lost and the delete reaches the firehose with no rev, so it
// ends the mark actorless and grants the appeal with a row naming only the
// community. The appellant's same-key retry attributes the retract-label to
// them: their own row is deleted, not stamped with their DID.
func TestCommunityAppealGrantDB_AttributingTheGrantToTheAppellantDeletesTheirRow(t *testing.T) {
	t.Parallel()
	f := newCommunityAppealDBFixture(t)
	subject, labelActionID := f.markedAppealSubject(t)
	appealID := f.submitCommunityAppeal(t, subject)
	f.grantModerator(t, rosterCommunity, postDBAuthor, "3kauthormoderator1")
	version := f.labelVersion(t, subject)
	f.repo.applyThenErr = errors.New("pds: connection reset by peer")
	_, err := f.retractContentLabel(postDBAuthor, subject, version, "retract-1")
	require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the lost response reads as unavailable")
	f.deliverContentLabel(t, "delete", subject, "", "", nil)
	require.False(t, f.labelDecision(t, subject).Active, "fixture: the unmatched delete ends the mark")
	require.Equal(t, []storedModerationNotification{
		appealResolvedNotification(markedDecodablePost, appealID, "granted", communityAppealDetail("")),
	}, moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"),
		"fixture: the actorless grant writes one row naming only the community")

	_, err = f.retractContentLabel(postDBAuthor, subject, version, "retract-1")

	require.NoError(t, err, "the appellant's same-key retry completes the intent")
	actionIDs := f.labelActionIDs(t, subject)
	require.Len(t, actionIDs, 2, "the mark's label and the attributed retract-label")
	assert.Equal(t, []storedAppeal{
		granted(openCommunityAppealOfThePost(appealID, labelActionID), validString(postDBAuthor), actionIDs[1]),
	}, f.storedAppeals(t, subject), "the attribution names the appellant as resolver")
	assert.Empty(t, moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"),
		"the attribution deletes the appellant's own appealResolved row")
}
