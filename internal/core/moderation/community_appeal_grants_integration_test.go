//go:build integration

package moderation_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"Coves/internal/core/adminreports"
	"Coves/internal/core/moderation"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A community appeal is granted by whatever ends the mark it contests, in the
// transaction that ends it: a moderator's or an acting admin's retraction
// completed locally, by the firehose copy of its commit or by the expiry
// sweep, a firehose delete of a record written outside Coves, and the demotion
// of a comment mark when the comment moves to another community's thread. The
// grant names the action that ended the mark and its actor (none for an
// actorless one) and writes one appealResolved row (granted) to the
// appellant in the same transaction, naming the community and, when the
// action has an actor, that actor as moderatorDid (PRD § 4.9). Instance and
// community appeals on one subject are granted independently.

// loseRetractResponse has M retract the subject's standing mark while the PDS
// commits the delete at head two and the response is lost: the procedure
// reads as unavailable, the intent stays open and the mark stays active.
func (f *communityLabelDBFixture) loseRetractResponse(t *testing.T, subject labelDBSubject) {
	t.Helper()
	f.repo.applyThenErr = errors.New("pds: connection reset by peer")

	_, err := f.retractContentLabel(rosterModerator, subject, f.labelVersion(t, subject), "retract-1")

	require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the lost response reads as unavailable")
	require.Equal(t, []storedIntent{{State: "open"}}, f.labelIntents(t, subject), "fixture: the intent stays open")
	require.True(t, f.labelDecision(t, subject).Active, "fixture: the mark stays active until the intent completes")
}

// instanceActionIDs is the ids of the instance-scope actions of kind (label
// or retract-label) about the subject, in insertion order.
func (f *communityLabelDBFixture) instanceActionIDs(t *testing.T, subject labelDBSubject, action string) []string {
	t.Helper()
	rows, err := f.db.Query(`
		SELECT id FROM moderation_actions
		WHERE subject_uri = $1 AND action = $2 AND scope_kind = 'instance'
		ORDER BY id
	`, subject.URI, action)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		out = append(out, id)
	}
	require.NoError(t, rows.Err())
	return out
}

// queuedAppealSubjects is the subject URIs of the appeal entries in
// rosteralpha's community queue.
func (f *communityAppealDBFixture) queuedAppealSubjects(t *testing.T) []string {
	t.Helper()
	page, err := postgres.NewCommunityReportQueueRepository(f.db).ListCommunityQueue(context.Background(), rosterCommunity, 50, "")
	require.NoError(t, err)
	out := []string{}
	for _, entry := range page.Entries {
		if entry.EntryType == adminreports.CommunityQueueEntryAppeal {
			out = append(out, entry.SubjectURI)
		}
	}
	return out
}

// openCommunityAppealOfThePost is the stored open appeal of rosteralpha's mark
// (label action labelActionID) on the seeded decodable post.
func openCommunityAppealOfThePost(appealID int64, labelActionID string) storedAppeal {
	return storedAppeal{
		ID: appealID, ReporterDID: "did:plc:rosterauthor", TargetType: "post", Reason: "appeal",
		Explanation: "the image is a painting", Status: "open",
		SubjectCID:       validString("bafyreihz23zwigwnoixwebzfjbdzgl57kkbghk2eubouvziyzgq5jwxhqq"),
		AppealedActionID: validString(labelActionID),
		CommunityDID:     validString("did:plc:rosteralpha"),
	}
}

// granted is the appeal resolved granted by resolvedBy (NULL for an
// actorless grant) through the action grantedBy.
func granted(appeal storedAppeal, resolvedBy sql.NullString, grantedBy string) storedAppeal {
	appeal.Status = "resolved"
	appeal.AppealOutcome = validString("granted")
	appeal.ResolvedBy = resolvedBy
	appeal.GrantedByID = validString(grantedBy)
	appeal.Resolved = true
	return appeal
}

// B6: an open community appeal of rosteralpha's mark on a post is granted by
// each path that ends the mark: the appeal is resolved granted, resolved by
// the retraction's actor (none for a delete written outside Coves), naming
// the retract-label action the action log holds for the deactivation. The
// grant writes one appealResolved row to the appellant naming the community
// and the retraction's actor (chunk 05 B7), and nothing else.
func TestCommunityAppealGrantDB_EveryPathThatEndsTheMarkGrantsTheAppeal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// deactivate ends rosteralpha's standing mark on the subject.
		deactivate     func(t *testing.T, f *communityAppealDBFixture, subject labelDBSubject)
		wantRetraction storedLabelAction
		wantResolvedBy sql.NullString
		// wantModerator is the appealResolved row's moderatorDid; empty for
		// an actorless grant.
		wantModerator string
	}{
		{
			name: "local retract completion by a moderator",
			deactivate: func(t *testing.T, f *communityAppealDBFixture, subject labelDBSubject) {
				_, err := f.retractContentLabel(rosterModerator, subject, f.labelVersion(t, subject), "retract-1")
				require.NoError(t, err, "M retracts the mark")
			},
			wantRetraction: storedLabelAction{
				Action: "retract-label", ActorDID: "did:plc:troublemaker456", ScopeKind: "community",
				ScopeCommunityDID: "did:plc:rosteralpha", LabelValue: "nsfw", Origin: "local",
			},
			wantResolvedBy: validString("did:plc:troublemaker456"),
			wantModerator:  "did:plc:troublemaker456",
		},
		{
			name: "local retract completion by an instance admin acting for the community",
			deactivate: func(t *testing.T, f *communityAppealDBFixture, subject labelDBSubject) {
				_, err := f.retractContentLabel(rosterAdmin, subject, f.labelVersion(t, subject), "retract-1")
				require.NoError(t, err, "the instance admin retracts the mark for rosteralpha")
			},
			wantRetraction: storedLabelAction{
				Action: "retract-label", ActorDID: "did:plc:rosteradmin", AdminActing: true, ScopeKind: "community",
				ScopeCommunityDID: "did:plc:rosteralpha", LabelValue: "nsfw", Origin: "local",
			},
			wantResolvedBy: validString("did:plc:rosteradmin"),
			wantModerator:  "did:plc:rosteradmin",
		},
		{
			name: "firehose copy of the retraction's commit completes it first",
			deactivate: func(t *testing.T, f *communityAppealDBFixture, subject labelDBSubject) {
				f.loseRetractResponse(t, subject)
				f.deliverContentLabel(t, "delete", subject, rosterHeadTwoRev, "", nil)
			},
			wantRetraction: storedLabelAction{
				Action: "retract-label", ActorDID: "did:plc:troublemaker456", ScopeKind: "community",
				ScopeCommunityDID: "did:plc:rosteralpha", LabelValue: "nsfw", Origin: "local",
			},
			wantResolvedBy: validString("did:plc:troublemaker456"),
			wantModerator:  "did:plc:troublemaker456",
		},
		{
			name: "expired-intent sweep completes the retraction",
			deactivate: func(t *testing.T, f *communityAppealDBFixture, subject labelDBSubject) {
				f.loseRetractResponse(t, subject)
				f.pastIntentExpiry()
				swept, err := f.service.SweepExpiredIntents(context.Background())
				require.NoError(t, err)
				require.Equal(t, 1, swept, "the sweep settles the one expired intent")
			},
			wantRetraction: storedLabelAction{
				Action: "retract-label", ActorDID: "did:plc:troublemaker456", ScopeKind: "community",
				ScopeCommunityDID: "did:plc:rosteralpha", LabelValue: "nsfw", Origin: "local",
			},
			wantResolvedBy: validString("did:plc:troublemaker456"),
			wantModerator:  "did:plc:troublemaker456",
		},
		{
			// The delete reaches the firehose with no rev, so it cannot be
			// matched to M's open intent: it ends the mark as an actorless
			// retract-label and grants the appeal with no resolver. M's
			// same-key retry then completes the intent, attributing that
			// retract-label to M, and M becomes the grant's resolver.
			name: "retry attributes an unmatched firehose delete's retraction to the moderator",
			deactivate: func(t *testing.T, f *communityAppealDBFixture, subject labelDBSubject) {
				version := f.labelVersion(t, subject)
				f.loseRetractResponse(t, subject)
				f.deliverContentLabel(t, "delete", subject, "", "", nil)
				actions := f.labelActions(t, subject)
				require.Len(t, actions, 2, "fixture: the unmatched delete logs one retract-label")
				require.Equal(t, "", actions[1].ActorDID, "fixture: the unmatched delete's retract-label is actorless")
				require.Equal(t, "inherited", actions[1].Origin, "fixture: the unmatched delete's retract-label is inherited")
				appeals := f.storedAppeals(t, subject)
				require.Len(t, appeals, 1)
				require.Equal(t, validString("granted"), appeals[0].AppealOutcome, "fixture: the delete grants the appeal")
				require.Equal(t, sql.NullString{}, appeals[0].ResolvedBy, "fixture: the actorless grant has no resolver")
				require.Equal(t, validString(f.labelActionIDs(t, subject)[1]), appeals[0].GrantedByID,
					"fixture: the delete's retract-label grants the appeal")

				_, err := f.retractContentLabel(rosterModerator, subject, version, "retract-1")
				require.NoError(t, err, "M's same-key retry completes the intent")
			},
			wantRetraction: storedLabelAction{
				Action: "retract-label", ActorDID: "did:plc:troublemaker456", ScopeKind: "community",
				ScopeCommunityDID: "did:plc:rosteralpha", LabelValue: "nsfw", Origin: "local",
			},
			wantResolvedBy: validString("did:plc:troublemaker456"),
			wantModerator:  "did:plc:troublemaker456",
		},
		{
			name: "firehose delete of a record written outside Coves",
			deactivate: func(t *testing.T, f *communityAppealDBFixture, subject labelDBSubject) {
				f.deliverContentLabel(t, "delete", subject, rosterHeadTwoRev, "", nil)
			},
			wantRetraction: storedLabelAction{
				Action: "retract-label", ScopeKind: "community",
				ScopeCommunityDID: "did:plc:rosteralpha", LabelValue: "nsfw", Origin: "inherited",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityAppealDBFixture(t)
			subject, labelActionID := f.markedAppealSubject(t)
			appealID := f.submitCommunityAppeal(t, subject)
			notificationsBefore := f.notificationRows(t)

			tt.deactivate(t, f, subject)

			actions := f.labelActions(t, subject)
			require.Len(t, actions, 2, "the action log holds the mark's label and one retract-label")
			wantRetraction := tt.wantRetraction
			wantRetraction.SubjectURI = subject.URI
			assert.Equal(t, wantRetraction, actions[1], "the deactivation logs one retract-label")
			retractActionID := f.labelActionIDs(t, subject)[1]
			assert.False(t, f.labelDecision(t, subject).Active, "the mark is no longer active")
			assert.Equal(t, []storedAppeal{
				granted(openCommunityAppealOfThePost(appealID, labelActionID), tt.wantResolvedBy, retractActionID),
			}, f.storedAppeals(t, subject), "the appeal is granted by the retract-label that ended the mark")
			assert.Equal(t, []storedModerationNotification{
				appealResolvedNotification(markedDecodablePost, appealID, "granted", communityAppealDetail(tt.wantModerator)),
			}, moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"),
				"the grant writes one appealResolved row to the appellant")
			assert.Equal(t, notificationsBefore+1, f.notificationRows(t), "the grant writes no other notification")
		})
	}
}

// B6: the grant shares the retraction's transaction. When the grant cannot be
// stored, or (chunk 05 B7) its appealResolved row cannot be written, M's
// retraction does not complete: the mark stays active, no retract-label is
// logged and the appeal stays open.
func TestCommunityAppealGrantDB_AFailedGrantRollsBackTheRetraction(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name               string
		table, failureWhen string
	}{
		{name: "the grant's appeal update fails", table: "admin_reports", failureWhen: "NEW.appeal_outcome = 'granted'"},
		{name: "the grant's appealResolved row fails", table: "notifications", failureWhen: "NEW.reason = 'appealResolved'"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityAppealDBFixture(t)
			subject, labelActionID := f.markedAppealSubject(t)
			appealID := f.submitCommunityAppeal(t, subject)
			notificationsBefore := f.notificationRows(t)
			timing := "BEFORE UPDATE"
			if tt.table == "notifications" {
				timing = "BEFORE INSERT"
			}
			testkit.ForceFailureOn(t, f.db, timing, tt.table, tt.failureWhen)

			_, err := f.retractContentLabel(rosterModerator, subject, f.labelVersion(t, subject), "retract-1")

			require.Error(t, err, "the failed grant fails the retraction")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Active, "the mark stays active")
			assert.Equal(t, labelActionID, decision.ActionID, "the mark is still the appealed label")
			assert.Equal(t, []string{labelActionID}, f.labelActionIDs(t, subject), "no retract-label is logged")
			assert.Equal(t, []storedAppeal{openCommunityAppealOfThePost(appealID, labelActionID)}, f.storedAppeals(t, subject),
				"the appeal stays open")
			assert.Equal(t, notificationsBefore, f.notificationRows(t), "nothing is notified")
		})
	}
}

// B7: an open community appeal of rosteralpha's mark on a comment is granted,
// with no resolver, by the demotion that follows the comment's re-creation
// under rosterbeta's post, naming the demotion's retract-label. When the
// comment comes back and the mark is re-applied by a new label, the appeal
// stays granted, no second appeal exists and the queue lists no appeal. The
// grant writes one appealResolved row to the appellant naming only the
// community (chunk 05 B7); the re-application writes nothing.
func TestCommunityAppealGrantDB_ADemotedCommentMarkGrantsTheAppeal(t *testing.T) {
	t.Parallel()
	f := newCommunityAppealDBFixture(t)
	ctx := context.Background()
	labels := postgres.NewCommunityContentLabelRepository(f.db, fixtures.ModerationOutcomeGates(t))
	subject := f.seedDecodableLabelSubject(t, labelSubjectComment)
	f.seedMark(t, rosterCommunity, subject)
	labelActionIDs := f.labelActionIDs(t, subject)
	require.Len(t, labelActionIDs, 1, "fixture: one label action marks the comment")
	labelActionID := labelActionIDs[0]
	appealID := f.submitCommunityAppeal(t, subject)
	require.Equal(t, []string{subject.URI}, f.queuedAppealSubjects(t), "fixture: the queue lists the open appeal")
	notificationsBefore := f.notificationRows(t)
	var rootURI, rootCID, parentURI, parentCID string
	require.NoError(t, f.db.QueryRow(`SELECT root_uri, root_cid, parent_uri, parent_cid FROM comments WHERE uri = $1`,
		subject.URI).Scan(&rootURI, &rootCID, &parentURI, &parentCID))
	insertRosterCommunity(t, f.db, rosterBeta, "rosterbeta.test", true)
	betaPost := f.indexAcceptedPost(t, rosterBeta, postDBSeedFor("3kpostbeta1"))
	_, err := f.db.Exec(`
		UPDATE comments SET root_uri = $2, root_cid = $3, parent_uri = $2, parent_cid = $3 WHERE uri = $1
	`, subject.URI, betaPost.URI, betaPost.CID)
	require.NoError(t, err, "fixture: the comment is re-created under rosterbeta's post")

	require.NoError(t, labels.ApplyHeldForComment(ctx, subject.URI), "the moved comment's mark is reconciled")

	require.False(t, f.labelDecision(t, subject).Active, "rosteralpha's mark is demoted")
	actions := f.labelActions(t, subject)
	require.Len(t, actions, 2, "the action log holds the mark's label and the demotion's retract-label")
	assert.Equal(t, storedLabelAction{
		Action: "retract-label", ScopeKind: "community", ScopeCommunityDID: "did:plc:rosteralpha",
		SubjectURI: subject.URI, LabelValue: "nsfw", Origin: "inherited",
	}, actions[1], "the demotion is an actorless retract-label")
	demotionActionID := f.labelActionIDs(t, subject)[1]
	want := []storedAppeal{{
		ID: appealID, ReporterDID: "did:plc:rosterauthor", TargetType: "comment", Reason: "appeal",
		Explanation: "the image is a painting", Status: "resolved",
		SubjectCID:       validString("bafyreia6s4uvctfuoltdqnfn4wjjbhyni6kfldvljsosn4pwxtkg4jc7ba"),
		AppealedActionID: validString(labelActionID),
		CommunityDID:     validString("did:plc:rosteralpha"),
		AppealOutcome:    validString("granted"),
		GrantedByID:      validString(demotionActionID),
		Resolved:         true,
	}}
	assert.Equal(t, want, f.storedAppeals(t, subject), "the demotion grants the appeal with no resolver")
	wantRows := []storedModerationNotification{
		appealResolvedNotification(markedDecodableComment, appealID, "granted", communityAppealDetail("")),
	}
	assert.Equal(t, wantRows, moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"),
		"the demotion's grant writes one appealResolved row naming only the community")
	assert.Equal(t, notificationsBefore+1, f.notificationRows(t), "the grant writes no other notification")

	_, err = f.db.Exec(`
		UPDATE comments SET root_uri = $2, root_cid = $3, parent_uri = $4, parent_cid = $5 WHERE uri = $1
	`, subject.URI, rootURI, rootCID, parentURI, parentCID)
	require.NoError(t, err, "fixture: the comment comes back under rosteralpha's post")
	require.NoError(t, labels.ApplyHeldForComment(ctx, subject.URI), "the returned comment's mark is reconciled")

	decision := f.labelDecision(t, subject)
	require.True(t, decision.Active, "rosteralpha's mark is re-applied")
	actionIDs := f.labelActionIDs(t, subject)
	require.Len(t, actionIDs, 3, "the re-application logs a new label action")
	assert.Equal(t, actionIDs[2], decision.ActionID, "the mark is the new label")
	assert.Equal(t, want, f.storedAppeals(t, subject), "the appeal stays granted and no appeal is added")
	assert.Empty(t, f.queuedAppealSubjects(t), "the queue lists no appeal")
	assert.Equal(t, wantRows, moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"),
		"the re-application resolves no appeal")
	assert.Equal(t, notificationsBefore+1, f.notificationRows(t), "the re-application notifies nobody")
}

// B9: a post carries the instance's nsfw label and rosteralpha's mark, and
// its author has appealed each. Retracting one authority's label grants only
// that authority's appeal: the other appeal stays open and the other label
// stays active.
func TestCommunityAppealGrantDB_InstanceAndCommunityAppealsAreGrantedIndependently(t *testing.T) {
	t.Parallel()

	// arrange labels the post at both authorities and appeals both, the
	// instance label first. It returns the post, the community and instance
	// label actions and the instance and community appeal IDs.
	arrange := func(t *testing.T, f *communityAppealDBFixture) (labelDBSubject, string, string, int64, int64) {
		t.Helper()
		subject, communityLabelActionID := f.markedAppealSubject(t)
		f.labelAtInstance(t, subject)
		instanceLabels := f.instanceActionIDs(t, subject, "label")
		require.Len(t, instanceLabels, 1, "fixture: one instance label action")
		instanceAppeal, err := f.appeals.SubmitAppeal(context.Background(), appealRequest(subject))
		require.NoError(t, err, "fixture: the author appeals the instance label")
		require.NotNil(t, instanceAppeal)
		communityAppealID := f.submitCommunityAppeal(t, subject)
		return subject, communityLabelActionID, instanceLabels[0], instanceAppeal.ID, communityAppealID
	}
	openInstanceAppeal := func(appealID int64, labelActionID string) storedAppeal {
		appeal := openCommunityAppealOfThePost(appealID, labelActionID)
		appeal.CommunityDID = sql.NullString{}
		return appeal
	}

	t.Run("instance retract", func(t *testing.T) {
		t.Parallel()
		f := newCommunityAppealDBFixture(t)
		ctx := context.Background()
		subject, communityLabelActionID, instanceLabelActionID, instanceAppealID, communityAppealID := arrange(t, f)
		service := f.instanceModeration(t).service
		state, err := service.GetSubjectState(ctx, subject.URI)
		require.NoError(t, err)

		result, err := service.RetractContentLabel(ctx, rosterAdmin, moderation.RetractContentLabelRequest{
			ActionID: instanceLabelActionID, ReviewedSubject: &moderation.StrongRef{URI: subject.URI, CID: subject.CID},
			ExpectedVersion: state.Version, IdempotencyKey: "label-db-instance-retract",
		})

		require.NoError(t, err, "the instance admin retracts the instance label")
		require.Equal(t, moderation.OutcomeApplied, result.Outcome)
		instanceRetractions := f.instanceActionIDs(t, subject, "retract-label")
		require.Len(t, instanceRetractions, 1, "one instance retract-label is logged")
		assert.Equal(t, []storedAppeal{
			granted(openInstanceAppeal(instanceAppealID, instanceLabelActionID),
				validString("did:plc:rosteradmin"), instanceRetractions[0]),
			openCommunityAppealOfThePost(communityAppealID, communityLabelActionID),
		}, f.storedAppeals(t, subject), "only the instance appeal is granted")
		assert.False(t, f.instanceDecisionActive(t, subject, "label"), "the instance label is retracted")
		decision := f.labelDecision(t, subject)
		assert.True(t, decision.Active, "rosteralpha's mark stays active")
		assert.Equal(t, communityLabelActionID, decision.ActionID)
	})

	t.Run("community retract", func(t *testing.T) {
		t.Parallel()
		f := newCommunityAppealDBFixture(t)
		subject, communityLabelActionID, instanceLabelActionID, instanceAppealID, communityAppealID := arrange(t, f)

		_, err := f.retractContentLabel(rosterModerator, subject, f.labelVersion(t, subject), "retract-1")

		require.NoError(t, err, "M retracts rosteralpha's mark")
		communityActions := f.labelActionIDs(t, subject)
		require.Len(t, communityActions, 2, "one community retract-label is logged")
		assert.Equal(t, []storedAppeal{
			openInstanceAppeal(instanceAppealID, instanceLabelActionID),
			granted(openCommunityAppealOfThePost(communityAppealID, communityLabelActionID),
				validString("did:plc:troublemaker456"), communityActions[1]),
		}, f.storedAppeals(t, subject), "only the community appeal is granted")
		assert.False(t, f.labelDecision(t, subject).Active, "rosteralpha's mark is retracted")
		assert.True(t, f.instanceDecisionActive(t, subject, "label"), "the instance label stays active")
	})
}
