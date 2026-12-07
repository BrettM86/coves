//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"Coves/internal/core/accountstatus"
	"Coves/internal/core/adminreports"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/tests/fixtures"
	"Coves/tests/fixtures/accountstatusfixture"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// contentLabeled and appealResolved notifications over the real moderation
// store, the real admin report repository and the real list service: comment
// subjects, appeal outcomes, event identity, transactional rollback, deleted
// subjects and recipient gates.

const outcomeNotificationAdmin = "did:plc:outcomenotificationadmin"

// outcomeNotificationFixture is one database with a community, the moderation
// service over the postgres moderation store (instance fixtures.InstanceDID(),
// trusted-bridge host bridgeAPDSURL), and the appeal submission and appeal
// queue services over the admin report repository built the same way.
type outcomeNotificationFixture struct {
	db         *sql.DB
	community  string
	moderation moderation.Service
	appeals    adminreports.Service
	queue      adminreports.AppealQueueService
	list       notifications.ListService
	// results numbers the automatic labels' classification results.
	results int64
}

func newOutcomeNotificationFixture(t *testing.T) *outcomeNotificationFixture {
	t.Helper()
	db := testkit.DB(t)
	key, err := atcrypto.GeneratePrivateKeyK256()
	require.NoError(t, err)
	gates, err := notifications.NewModerationOutcomeGates(fixtures.InstanceDID(), bridgedNotificationHosts{})
	require.NoError(t, err)
	service := NewIndexedModerationServiceForTest(db,
		NewModerationRepository(db, gates),
		moderation.Config{
			InstanceDID: fixtures.InstanceDID(), IdempotencyRetention: 24 * time.Hour, MaxLiveIdempotencyKeys: 1000,
			LabelSigningKey: key, CursorSecret: "outcome-notification-flows-cursor-secret",
		})
	reportRepo := NewAdminReportRepository(db, gates)
	reader, ok := reportRepo.(adminreports.AppealSubjectReader)
	require.True(t, ok, "the admin report repository is the appeal subject reader")
	queueRepo, ok := reportRepo.(adminreports.AppealQueueRepository)
	require.True(t, ok, "the admin report repository is the appeal queue repository")
	readRepo, ok := NewNotificationRepository(db).(notifications.ReadRepository)
	require.True(t, ok, "the notification repository serves reads")
	return &outcomeNotificationFixture{
		db:         db,
		community:  visibilityCommunity(t, db, "outcome"+testkit.UniqueID(t)),
		moderation: service,
		appeals:    adminreports.NewService(reportRepo, adminreports.WithAppealSubjectReader(reader)),
		queue:      adminreports.NewAppealQueueService(queueRepo),
		list:       notifications.NewListService(readRepo, NewUserRepository(db), NewPostRepository(db), NewCommentRepository(db)),
	}
}

// author creates a native account and returns its DID.
func (f *outcomeNotificationFixture) author(t *testing.T, label string) string {
	t.Helper()
	id := testkit.UniqueID(t)
	did := "did:plc:" + label + id
	createTestUser(t, f.db, label+id+".test", did)
	return did
}

// post is an accepted post by authorDID in the fixture's community.
func (f *outcomeNotificationFixture) post(t *testing.T, authorDID string) moderation.StrongRef {
	t.Helper()
	rkey := testkit.TID()
	uri := seedVisibilityPost(t, f.db, f.community, authorDID, rkey, "Outcome notification post", time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))
	seedVisibilityAdmission(t, f.db, f.community, uri, posts.AdmissionStatusAccepted, "", "")
	return moderation.StrongRef{URI: uri, CID: postContentCID(t, f.db, uri)}
}

// comment is commenterDID's comment on root.
func (f *outcomeNotificationFixture) comment(t *testing.T, commenterDID string, root moderation.StrongRef) moderation.StrongRef {
	t.Helper()
	rkey := testkit.TID()
	uri := seedActorComment(t, f.db, commenterDID, root.URI, rkey, time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC))
	_, err := f.db.ExecContext(t.Context(), `UPDATE comments SET root_cid = $2, parent_cid = $2 WHERE uri = $1`, uri, root.CID)
	require.NoError(t, err)
	return moderation.StrongRef{URI: uri, CID: "bafycmt" + rkey}
}

// autoLabel applies an automatic nsfw label to subject under a new
// classification result and returns the label action.
func (f *outcomeNotificationFixture) autoLabel(t *testing.T, subject moderation.StrongRef) string {
	t.Helper()
	f.results++
	result, err := f.autoLabelUnder(t.Context(), subject, f.results)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, moderation.OutcomeApplied, result.Outcome, "fixture: the automatic label applies")
	require.NotNil(t, result.Action)
	return result.Action.ID
}

func (f *outcomeNotificationFixture) autoLabelUnder(ctx context.Context, subject moderation.StrongRef, resultID int64) (*moderation.MutationResult, error) {
	return f.moderation.AutoLabelContent(ctx, moderation.AutoLabelRequest{
		Subject: subject, ResultID: resultID, ModelID: "@cf/cloudflare/clef", PolicyVersion: "v1",
	})
}

// appeal is appellantDID's appeal of subject's active label.
func (f *outcomeNotificationFixture) appeal(t *testing.T, appellantDID string, subject moderation.StrongRef) *adminreports.Report {
	t.Helper()
	report, err := f.appeals.SubmitAppeal(t.Context(), adminreports.AppealRequest{
		ReporterDID: appellantDID, SubjectURI: subject.URI, SubjectCID: subject.CID, Reason: "the image is a painting",
	})
	require.NoError(t, err)
	require.NotNil(t, report)
	return report
}

// grant is the admin's retraction of labelActionID, reviewed at subject.
func (f *outcomeNotificationFixture) grant(ctx context.Context, t *testing.T, subject moderation.StrongRef, labelActionID string) (*moderation.MutationResult, error) {
	t.Helper()
	version := moderationSubjectVersion(t, f.db, subject.URI)
	return f.moderation.RetractContentLabel(ctx, outcomeNotificationAdmin, moderation.RetractContentLabelRequest{
		ActionID: labelActionID, ReviewedSubject: &subject, ExpectedVersion: version,
		IdempotencyKey: "outcome-grant-" + subject.CID + "-" + version,
	})
}

// requireGranted grants and requires the retraction applied.
func (f *outcomeNotificationFixture) requireGranted(t *testing.T, subject moderation.StrongRef, labelActionID string) {
	t.Helper()
	result, err := f.grant(t.Context(), t, subject, labelActionID)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, moderation.OutcomeApplied, result.Outcome, "fixture: the admin retracts the label")
}

// deny is the admin's denial of appealID under idempotencyKey.
func (f *outcomeNotificationFixture) deny(ctx context.Context, appealID int64, idempotencyKey string) error {
	_, err := f.queue.DenyAppeal(ctx, adminreports.DenyAppealRequest{
		AppealID: appealID, AdminDID: outcomeNotificationAdmin, IdempotencyKey: idempotencyKey,
	})
	return err
}

// deletePost is the post consumer indexing the author's deletion of uri.
func (f *outcomeNotificationFixture) deletePost(t *testing.T, uri string) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `UPDATE posts SET deleted_at = NOW() WHERE uri = $1`, uri)
	require.NoError(t, err)
	seedWithdrawalMarker(t, f.db, uri, "authorDelete", nil)
}

// listed is recipientDID's listed notifications.
func (f *outcomeNotificationFixture) listed(t *testing.T, recipientDID string) []notifications.NotificationView {
	t.Helper()
	output, err := f.list.ListNotifications(t.Context(), recipientDID, "", 50)
	require.NoError(t, err)
	require.NotNil(t, output)
	return output.Notifications
}

// listedOf is recipientDID's listed notifications with reason.
func (f *outcomeNotificationFixture) listedOf(t *testing.T, recipientDID string, reason notifications.Reason) []notifications.NotificationView {
	t.Helper()
	var views []notifications.NotificationView
	for _, view := range f.listed(t, recipientDID) {
		if view.Reason == reason {
			views = append(views, view)
		}
	}
	return views
}

// storedRows counts recipientDID's stored notification rows with reason.
func (f *outcomeNotificationFixture) storedRows(t *testing.T, recipientDID, reason string) int {
	t.Helper()
	var count int
	require.NoError(t, f.db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM notifications WHERE recipient_did = $1 AND reason = $2`, recipientDID, reason).Scan(&count))
	return count
}

// storedOutcomeNotification is one stored notifications row's columns.
type storedOutcomeNotification struct {
	EventID       sql.NullString
	SubjectURI    sql.NullString
	SubjectCID    sql.NullString
	RootPostURI   sql.NullString
	AppealOutcome sql.NullString
	ActorDID      sql.NullString
	RecordURI     sql.NullString
	RecordCID     sql.NullString
}

// storedRow is recipientDID's one stored notification row with reason.
func (f *outcomeNotificationFixture) storedRow(t *testing.T, recipientDID, reason string) storedOutcomeNotification {
	t.Helper()
	require.Equal(t, 1, f.storedRows(t, recipientDID, reason), "one stored %s row", reason)
	var row storedOutcomeNotification
	require.NoError(t, f.db.QueryRowContext(t.Context(), `
		SELECT event_id, subject_uri, subject_cid, root_post_uri, appeal_outcome, actor_did, record_uri, record_cid
		FROM notifications WHERE recipient_did = $1 AND reason = $2`, recipientDID, reason).Scan(
		&row.EventID, &row.SubjectURI, &row.SubjectCID, &row.RootPostURI, &row.AppealOutcome,
		&row.ActorDID, &row.RecordURI, &row.RecordCID))
	return row
}

// valid is a non-NULL column value.
func valid(value string) sql.NullString { return sql.NullString{String: value, Valid: true} }

func (f *outcomeNotificationFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var count int
	require.NoError(t, f.db.QueryRowContext(t.Context(), query, args...).Scan(&count))
	return count
}

// activeLabels counts subjectURI's active instance nsfw label decisions.
func (f *outcomeNotificationFixture) activeLabels(t *testing.T, subjectURI string) int {
	t.Helper()
	return f.count(t, `
		SELECT count(*) FROM moderation_decisions
		WHERE subject_uri = $1 AND authority_did = $2 AND kind = 'label' AND value = 'nsfw' AND active
	`, subjectURI, fixtures.InstanceDID())
}

// appealStatus is the appeal's status and outcome.
func (f *outcomeNotificationFixture) appealStatus(t *testing.T, appealID int64) (string, sql.NullString) {
	t.Helper()
	var status string
	var outcome sql.NullString
	require.NoError(t, f.db.QueryRowContext(t.Context(),
		`SELECT status, appeal_outcome FROM admin_reports WHERE id = $1`, appealID).Scan(&status, &outcome))
	return status, outcome
}

// B5: an automatic label on a comment notifies the commenter with the comment
// as subject and its thread post as rootPost.
func TestModerationOutcomeNotification_CommentLabelNamesTheThreadPost(t *testing.T) {
	t.Parallel()
	f := newOutcomeNotificationFixture(t)
	root := f.post(t, f.author(t, "lblroot"))
	commenterDID := f.author(t, "lblcmt")
	comment := f.comment(t, commenterDID, root)

	f.autoLabel(t, comment)

	listed := f.listed(t, commenterDID)
	require.Len(t, listed, 1, "the commenter is notified of the automatic label once")
	notification := listed[0]
	assert.Equal(t, notifications.ReasonContentLabeled, notification.Reason)
	assert.Nil(t, notification.Author)
	assert.Nil(t, notification.Record)
	if assert.NotNil(t, notification.Subject, "the labelled comment is the subject") {
		assert.Equal(t, comment.URI, notification.Subject.URI)
		assert.Equal(t, comment.CID, notification.Subject.CID)
	}
	if assert.NotNil(t, notification.RootPost, "the comment's thread post is the root post") {
		assert.Equal(t, root.URI, notification.RootPost.URI)
		assert.Equal(t, root.CID, notification.RootPost.CID)
	}
}

// Characterization: the stored contentLabeled row of an automatic label on a
// postv2 post, a comment, and a legacy community-repo post whose URI repo is
// the community: the indexed author is the recipient, the event is the label
// action, no actor or record, the comment's thread post as root post, and no
// row for the community.
func TestModerationOutcomeNotification_AutomaticLabelStoredRow(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name string
		// subject seeds authorDID's subject and returns it with its thread
		// post URI (empty for a post).
		subject func(t *testing.T, f *outcomeNotificationFixture, authorDID string) (moderation.StrongRef, string)
	}{
		{name: "postv2 post", subject: func(t *testing.T, f *outcomeNotificationFixture, authorDID string) (moderation.StrongRef, string) {
			return f.post(t, authorDID), ""
		}},
		{name: "comment", subject: func(t *testing.T, f *outcomeNotificationFixture, authorDID string) (moderation.StrongRef, string) {
			root := f.post(t, f.author(t, "storedroot"))
			return f.comment(t, authorDID, root), root.URI
		}},
		{name: "legacy post in the community repo", subject: func(t *testing.T, f *outcomeNotificationFixture, authorDID string) (moderation.StrongRef, string) {
			rkey := testkit.TID()
			uri := seedLegacyPost(t, f.db, f.community, authorDID, rkey, "Legacy outcome post", time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))
			require.Equal(t, "at://"+f.community+"/social.coves.community.post/"+rkey, uri, "fixture: the URI repo is the community")
			return moderation.StrongRef{URI: uri, CID: "bafylegacy" + rkey}, ""
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newOutcomeNotificationFixture(t)
			authorDID := f.author(t, "stored")
			subject, rootURI := row.subject(t, f, authorDID)

			labelActionID := f.autoLabel(t, subject)

			stored := f.storedRow(t, authorDID, "contentLabeled")
			assert.Equal(t, valid(labelActionID), stored.EventID, "the event is the label action")
			assert.Equal(t, valid(subject.URI), stored.SubjectURI)
			assert.Equal(t, valid(subject.CID), stored.SubjectCID)
			if rootURI == "" {
				assert.False(t, stored.RootPostURI.Valid, "a post subject has no root post")
			} else {
				assert.Equal(t, valid(rootURI), stored.RootPostURI, "the comment's thread post is the root post")
			}
			assert.False(t, stored.AppealOutcome.Valid, "no appeal outcome")
			assert.False(t, stored.ActorDID.Valid, "no actor")
			assert.False(t, stored.RecordURI.Valid, "no record")
			assert.False(t, stored.RecordCID.Valid, "no record CID")
			assert.Zero(t, f.count(t, `SELECT count(*) FROM notifications WHERE recipient_did = $1`, f.community),
				"the community is never a recipient")
			assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM notifications WHERE reason = 'contentLabeled' AND subject_uri = $1`, subject.URI),
				"exactly one contentLabeled row for the subject")
		})
	}
}

// B6: a granted appeal (retractContentLabel) and a denied appeal (DenyAppeal)
// of a post or a comment each notify the appellant once with the outcome,
// served by the list service and carried on the wire as appealOutcome. A
// comment names its thread post as rootPost; a post names none.
func TestModerationOutcomeNotification_AppealOutcomeNotifiesTheAppellant(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name    string
		resolve func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, appeal *adminreports.Report)
		outcome string
	}{
		{
			name: "granted by retracting the label",
			resolve: func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, _ *adminreports.Report) {
				f.requireGranted(t, subject, labelActionID)
			},
			outcome: "granted",
		},
		{
			name: "denied",
			resolve: func(t *testing.T, f *outcomeNotificationFixture, _ moderation.StrongRef, _ string, appeal *adminreports.Report) {
				require.NoError(t, f.deny(t.Context(), appeal.ID, "outcome-deny"))
			},
			outcome: "denied",
		},
	} {
		for _, kind := range []string{"post", "comment"} {
			t.Run(row.name+"/"+kind, func(t *testing.T) {
				t.Parallel()
				f := newOutcomeNotificationFixture(t)
				authorDID := f.author(t, "appealer")
				var subject moderation.StrongRef
				var root *moderation.StrongRef
				if kind == "post" {
					subject = f.post(t, authorDID)
				} else {
					thread := f.post(t, f.author(t, "appealroot"))
					root = &thread
					subject = f.comment(t, authorDID, thread)
				}
				labelActionID := f.autoLabel(t, subject)
				appeal := f.appeal(t, authorDID, subject)

				row.resolve(t, f, subject, labelActionID, appeal)

				stored := f.storedRow(t, authorDID, "appealResolved")
				assert.Equal(t, valid(strconv.FormatInt(appeal.ID, 10)), stored.EventID, "the event is the appeal")
				assert.Equal(t, valid(row.outcome), stored.AppealOutcome)
				assert.Equal(t, valid(subject.URI), stored.SubjectURI)
				assert.Equal(t, valid(subject.CID), stored.SubjectCID, "the CID the label was at")
				if root == nil {
					assert.False(t, stored.RootPostURI.Valid)
				} else {
					assert.Equal(t, valid(root.URI), stored.RootPostURI)
				}
				assert.False(t, stored.ActorDID.Valid, "no actor")
				assert.False(t, stored.RecordURI.Valid, "no record")
				assert.False(t, stored.RecordCID.Valid, "no record CID")
				resolved := f.listedOf(t, authorDID, notifications.ReasonAppealResolved)
				require.Len(t, resolved, 1, "the appellant is notified of the outcome once")
				notification := resolved[0]
				assert.Equal(t, row.outcome, notification.AppealOutcome)
				assert.Nil(t, notification.Author)
				assert.Nil(t, notification.Record)
				if assert.NotNil(t, notification.Subject, "the appealed %s is the subject", kind) {
					assert.Equal(t, subject.URI, notification.Subject.URI)
					assert.Equal(t, subject.CID, notification.Subject.CID)
				}
				if root == nil {
					assert.Nil(t, notification.RootPost, "a post subject names no root post")
				} else if assert.NotNil(t, notification.RootPost, "the comment's thread post is the root post") {
					assert.Equal(t, root.URI, notification.RootPost.URI)
					assert.Equal(t, root.CID, notification.RootPost.CID)
				}
				encoded, err := json.Marshal(notification)
				require.NoError(t, err)
				var wire map[string]any
				require.NoError(t, json.Unmarshal(encoded, &wire))
				assert.Equal(t, row.outcome, wire["appealOutcome"], "the wire view carries appealOutcome")
				assert.Equal(t, "appealResolved", wire["reason"])
			})
		}
	}
}

// B6: a replayed denial and a re-run of the same automatic label result write
// no second notification.
func TestModerationOutcomeNotification_ReplayedEventsNotifyOnce(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		reason string
		replay func(t *testing.T, f *outcomeNotificationFixture, authorDID string, subject moderation.StrongRef, labelActionID string)
	}{
		{
			name:   "DenyAppeal replayed with the same key",
			reason: "appealResolved",
			replay: func(t *testing.T, f *outcomeNotificationFixture, authorDID string, subject moderation.StrongRef, _ string) {
				appeal := f.appeal(t, authorDID, subject)
				require.NoError(t, f.deny(t.Context(), appeal.ID, "outcome-deny-replay"))
				require.Equal(t, 1, f.storedRows(t, authorDID, "appealResolved"), "the denial notifies the appellant")
				require.NoError(t, f.deny(t.Context(), appeal.ID, "outcome-deny-replay"), "the replay succeeds")
			},
		},
		{
			name:   "AutoLabelContent re-run for the same result",
			reason: "contentLabeled",
			replay: func(t *testing.T, f *outcomeNotificationFixture, _ string, subject moderation.StrongRef, _ string) {
				result, err := f.autoLabelUnder(t.Context(), subject, f.results)
				require.NoError(t, err)
				require.NotNil(t, result)
			},
		},
		{
			name:   "RetractContentLabel granting an appeal replayed with the same key",
			reason: "appealResolved",
			replay: func(t *testing.T, f *outcomeNotificationFixture, authorDID string, subject moderation.StrongRef, labelActionID string) {
				f.appeal(t, authorDID, subject)
				request := moderation.RetractContentLabelRequest{
					ActionID: labelActionID, ReviewedSubject: &subject,
					ExpectedVersion: moderationSubjectVersion(t, f.db, subject.URI), IdempotencyKey: "outcome-grant-replay",
				}
				result, err := f.moderation.RetractContentLabel(t.Context(), outcomeNotificationAdmin, request)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, moderation.OutcomeApplied, result.Outcome, "fixture: the admin retracts the label")
				require.Equal(t, 1, f.storedRows(t, authorDID, "appealResolved"), "the grant notifies the appellant")
				_, err = f.moderation.RetractContentLabel(t.Context(), outcomeNotificationAdmin, request)
				require.NoError(t, err, "the replay succeeds")
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newOutcomeNotificationFixture(t)
			authorDID := f.author(t, "replay")
			subject := f.post(t, authorDID)
			labelActionID := f.autoLabel(t, subject)

			row.replay(t, f, authorDID, subject, labelActionID)

			assert.Equal(t, 1, f.storedRows(t, authorDID, row.reason), "the replay writes no second notification")
			assert.Len(t, f.listedOf(t, authorDID, notifications.Reason(row.reason)), 1)
		})
	}
}

// B7: label at CID A, appeal granted, edit to CID B, label at CID B, appeal
// granted: two contentLabeled and two appealResolved notifications, each keyed
// by its own label action or appeal.
func TestModerationOutcomeNotification_TwoLabelCyclesNotifyTwice(t *testing.T) {
	t.Parallel()
	const cidB = "bafyoutcomenotificationeditedcid"
	f := newOutcomeNotificationFixture(t)
	authorDID := f.author(t, "twocycle")
	subjectA := f.post(t, authorDID)
	labelA := f.autoLabel(t, subjectA)
	appealA := f.appeal(t, authorDID, subjectA)
	f.requireGranted(t, subjectA, labelA)
	editIndexedPost(t, f.db, subjectA.URI, cidB)
	subjectB := moderation.StrongRef{URI: subjectA.URI, CID: cidB}
	labelB := f.autoLabel(t, subjectB)
	appealB := f.appeal(t, authorDID, subjectB)
	f.requireGranted(t, subjectB, labelB)

	events := map[string][]string{}
	rows, err := f.db.QueryContext(t.Context(),
		`SELECT reason, event_id FROM notifications WHERE recipient_did = $1 ORDER BY reason, event_id`, authorDID)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	for rows.Next() {
		var reason, eventID string
		require.NoError(t, rows.Scan(&reason, &eventID))
		events[reason] = append(events[reason], eventID)
	}
	require.NoError(t, rows.Err())

	assert.ElementsMatch(t, []string{labelA, labelB}, events["contentLabeled"], "one contentLabeled per label action")
	assert.ElementsMatch(t, []string{strconv.FormatInt(appealA.ID, 10), strconv.FormatInt(appealB.ID, 10)},
		events["appealResolved"], "one appealResolved per appeal")
	assert.Len(t, events, 2, "no other notifications")

	// Each listed notification names the CID its label or appeal was at, not
	// the post's current CID B. The list is newest first.
	for _, reason := range []notifications.Reason{notifications.ReasonContentLabeled, notifications.ReasonAppealResolved} {
		var listedCIDs []string
		for _, view := range f.listedOf(t, authorDID, reason) {
			require.NotNil(t, view.Subject, "%s names its subject", reason)
			assert.Equal(t, subjectA.URI, view.Subject.URI)
			listedCIDs = append(listedCIDs, view.Subject.CID)
		}
		assert.Equal(t, []string{cidB, subjectA.CID}, listedCIDs, "%s subject CIDs, newest first", reason)
	}
}

// B8: a notification insert that fails inside the label, grant or deny
// transaction fails the call and commits nothing.
func TestModerationOutcomeNotification_FailedNotificationRollsBackTheOutcome(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name string
		// arrange brings the subject to the outcome; it returns the label
		// action (empty before the label) and the open appeal (nil without one).
		arrange func(t *testing.T, f *outcomeNotificationFixture, authorDID string, subject moderation.StrongRef) (string, *adminreports.Report)
		act     func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, appeal *adminreports.Report) error
		// committedLabels: label actions, active label decisions and published
		// label rows of the subject that stay committed.
		committedLabels int
	}{
		{
			name: "automatic label",
			arrange: func(*testing.T, *outcomeNotificationFixture, string, moderation.StrongRef) (string, *adminreports.Report) {
				return "", nil
			},
			act: func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, _ string, _ *adminreports.Report) error {
				_, err := f.autoLabelUnder(t.Context(), subject, 1)
				return err
			},
		},
		{
			name:    "grant",
			arrange: labelledAndAppealed,
			act: func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, _ *adminreports.Report) error {
				_, err := f.grant(t.Context(), t, subject, labelActionID)
				return err
			},
			committedLabels: 1,
		},
		{
			name:    "deny",
			arrange: labelledAndAppealed,
			act: func(t *testing.T, f *outcomeNotificationFixture, _ moderation.StrongRef, _ string, appeal *adminreports.Report) error {
				return f.deny(t.Context(), appeal.ID, "outcome-deny-forced-failure")
			},
			committedLabels: 1,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newOutcomeNotificationFixture(t)
			authorDID := f.author(t, "rollback")
			subject := f.post(t, authorDID)
			labelActionID, appeal := row.arrange(t, f, authorDID, subject)
			testkit.ForceFailureOn(t, f.db, "BEFORE INSERT", "notifications", "NEW.subject_uri = '"+subject.URI+"'")

			err := row.act(t, f, subject, labelActionID, appeal)

			require.Error(t, err, "the forced notification failure fails the call")
			assert.Equal(t, row.committedLabels, f.count(t,
				`SELECT count(*) FROM moderation_actions WHERE subject_uri = $1 AND action = 'label'`, subject.URI), "label actions")
			assert.Equal(t, row.committedLabels, f.activeLabels(t, subject.URI), "active label decisions")
			assert.Equal(t, row.committedLabels, f.count(t,
				`SELECT count(*) FROM labels WHERE uri = $1 AND val = 'nsfw' AND NOT neg`, subject.URI), "published labels")
			assert.Zero(t, f.count(t, `SELECT count(*) FROM moderation_actions WHERE subject_uri = $1 AND action = 'retract-label'`,
				subject.URI), "no retraction")
			assert.Zero(t, f.count(t, `SELECT count(*) FROM labels WHERE uri = $1 AND neg`, subject.URI), "no negation")
			if appeal != nil {
				status, outcome := f.appealStatus(t, appeal.ID)
				assert.Equal(t, "open", status, "the appeal stays open")
				assert.False(t, outcome.Valid, "the appeal has no outcome")
			}
		})
	}
}

// labelledAndAppealed labels the subject automatically and appeals it as its
// author.
func labelledAndAppealed(t *testing.T, f *outcomeNotificationFixture, authorDID string, subject moderation.StrongRef) (string, *adminreports.Report) {
	t.Helper()
	labelActionID := f.autoLabel(t, subject)
	return labelActionID, f.appeal(t, authorDID, subject)
}

// B9: the labelled post deleted by its author after the label keeps its
// contentLabeled notification, listed with the subject deleted.
func TestModerationOutcomeNotification_LabelledPostDeletedAfterwards(t *testing.T) {
	t.Parallel()
	f := newOutcomeNotificationFixture(t)
	authorDID := f.author(t, "lbldel")
	subject := f.post(t, authorDID)
	f.autoLabel(t, subject)

	f.deletePost(t, subject.URI)

	assert.Equal(t, 1, f.storedRows(t, authorDID, "contentLabeled"), "the notification row remains")
	labelled := f.listedOf(t, authorDID, notifications.ReasonContentLabeled)
	require.Len(t, labelled, 1, "the notification is still listed")
	if assert.NotNil(t, labelled[0].Subject) {
		assert.Equal(t, subject.URI, labelled[0].Subject.URI)
		assert.Equal(t, "deleted", labelled[0].Subject.Status)
	}
}

// B9: a post its author deleted after appealing: the grant or denial resolves
// the appeal and writes the appealResolved notification, listed with the
// subject deleted.
func TestModerationOutcomeNotification_AppealOutcomeOnADeletedPost(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name    string
		resolve func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, appeal *adminreports.Report)
		outcome string
	}{
		{
			name: "granted",
			resolve: func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, _ *adminreports.Report) {
				f.requireGranted(t, subject, labelActionID)
			},
			outcome: "granted",
		},
		{
			name: "denied",
			resolve: func(t *testing.T, f *outcomeNotificationFixture, _ moderation.StrongRef, _ string, appeal *adminreports.Report) {
				require.NoError(t, f.deny(t.Context(), appeal.ID, "outcome-deny-deleted"))
			},
			outcome: "denied",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newOutcomeNotificationFixture(t)
			authorDID := f.author(t, "apdel")
			subject := f.post(t, authorDID)
			labelActionID, appeal := labelledAndAppealed(t, f, authorDID, subject)
			f.deletePost(t, subject.URI)

			row.resolve(t, f, subject, labelActionID, appeal)

			status, outcome := f.appealStatus(t, appeal.ID)
			assert.Equal(t, "resolved", status)
			assert.Equal(t, sql.NullString{String: row.outcome, Valid: true}, outcome)
			assert.Equal(t, 1, f.storedRows(t, authorDID, "appealResolved"), "the outcome notification is written")
			resolved := f.listedOf(t, authorDID, notifications.ReasonAppealResolved)
			require.Len(t, resolved, 1, "the outcome notification is listed")
			assert.Equal(t, row.outcome, resolved[0].AppealOutcome)
			if assert.NotNil(t, resolved[0].Subject) {
				assert.Equal(t, subject.URI, resolved[0].Subject.URI)
				assert.Equal(t, "deleted", resolved[0].Subject.Status)
			}
		})
	}
}

// B10: a gated author (erasure marker with the indexed post retained, a
// trusted-bridge PDS, an instance account ban, a PDS account status
// restriction read under the gates' authority) gets no contentLabeled row and
// the label still commits, and an instance-banned appellant gets no
// appealResolved row from a grant or denial. The ungated rows are the
// positive controls.
func TestModerationOutcomeNotification_GatedAuthorIsNotNotified(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name string
		gate func(t *testing.T, f *outcomeNotificationFixture, authorDID string)
		want int
	}{
		{name: "ungated author", gate: func(*testing.T, *outcomeNotificationFixture, string) {}, want: 1},
		{name: "erasure marker, indexed post retained", gate: func(t *testing.T, f *outcomeNotificationFixture, authorDID string) {
			_, err := f.db.ExecContext(t.Context(), `INSERT INTO deleted_accounts (did) VALUES ($1)`, authorDID)
			require.NoError(t, err)
		}},
		{name: "author on a trusted-bridge PDS", gate: func(t *testing.T, f *outcomeNotificationFixture, authorDID string) {
			_, err := f.db.ExecContext(t.Context(), `UPDATE users SET pds_url = $2 WHERE did = $1`, authorDID, bridgeAPDSURL)
			require.NoError(t, err)
		}},
		{name: "author banned by the instance", gate: func(t *testing.T, f *outcomeNotificationFixture, authorDID string) {
			seedNotificationAccountBan(t, f.db, authorDID)
		}},
		{name: "author takendown at the PDS", gate: func(t *testing.T, f *outcomeNotificationFixture, authorDID string) {
			accountstatusfixture.Set(t, f.db, authorDID, accountstatus.Takendown)
		}},
		{name: "author with no users row", gate: func(t *testing.T, f *outcomeNotificationFixture, authorDID string) {
			_, err := f.db.ExecContext(t.Context(), `DELETE FROM users WHERE did = $1`, authorDID)
			require.NoError(t, err)
			require.Equal(t, 1, f.count(t, `SELECT count(*) FROM posts WHERE author_did = $1`, authorDID), "fixture: the post stays indexed")
		}},
		{name: "author is an aggregator", gate: func(t *testing.T, f *outcomeNotificationFixture, authorDID string) {
			_, err := f.db.ExecContext(t.Context(),
				`INSERT INTO aggregators (did, display_name, record_uri, record_cid) VALUES ($1, $2, $3, $4)`,
				authorDID, "Outcome notification aggregator", "at://"+authorDID+"/social.coves.aggregator.service/self", "bafyoutcomeaggregator")
			require.NoError(t, err)
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newOutcomeNotificationFixture(t)
			authorDID := f.author(t, "gated")
			subject := f.post(t, authorDID)
			row.gate(t, f, authorDID)

			labelActionID := f.autoLabel(t, subject)

			assert.Equal(t, row.want, f.storedRows(t, authorDID, "contentLabeled"))
			assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM moderation_actions WHERE id = $1`, labelActionID),
				"the label action commits")
			assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM labels WHERE uri = $1 AND val = 'nsfw' AND NOT neg AND action_id = $2`,
				subject.URI, labelActionID), "the label row commits")
		})
	}
	// An appellant the instance bans after appealing gets no appealResolved
	// row from the grant or the denial, which still commits. The unbanned
	// appellant is the positive control.
	for _, row := range []struct {
		name    string
		resolve func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, appeal *adminreports.Report)
		outcome string
	}{
		{
			name: "grant",
			resolve: func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, _ *adminreports.Report) {
				f.requireGranted(t, subject, labelActionID)
			},
			outcome: "granted",
		},
		{
			name: "deny",
			resolve: func(t *testing.T, f *outcomeNotificationFixture, _ moderation.StrongRef, _ string, appeal *adminreports.Report) {
				require.NoError(t, f.deny(t.Context(), appeal.ID, "outcome-deny-gated"))
			},
			outcome: "denied",
		},
	} {
		for _, ban := range []struct {
			name   string
			banned bool
			want   int
		}{
			{name: "appellant not banned", want: 1},
			{name: "appellant banned by the instance", banned: true},
		} {
			t.Run(row.name+"/"+ban.name, func(t *testing.T) {
				t.Parallel()
				f := newOutcomeNotificationFixture(t)
				authorDID := f.author(t, "gatedappeal")
				subject := f.post(t, authorDID)
				labelActionID, appeal := labelledAndAppealed(t, f, authorDID, subject)
				if ban.banned {
					seedNotificationAccountBan(t, f.db, authorDID)
				}

				row.resolve(t, f, subject, labelActionID, appeal)

				status, outcome := f.appealStatus(t, appeal.ID)
				assert.Equal(t, "resolved", status, "the resolution commits")
				assert.Equal(t, sql.NullString{String: row.outcome, Valid: true}, outcome)
				assert.Equal(t, ban.want, f.storedRows(t, authorDID, "appealResolved"))
			})
		}
	}
}

// holdErasureLock takes recipientDID's exclusive erasure lock on its own
// connection, as account erasure does, until the test ends.
func holdErasureLock(t *testing.T, db *sql.DB, recipientDID string) {
	t.Helper()
	connection, err := db.Conn(t.Context())
	require.NoError(t, err)
	_, err = connection.ExecContext(t.Context(), "SELECT pg_advisory_lock("+ErasureLockKeySQL+")", recipientDID)
	require.NoError(t, err)
	t.Cleanup(func() {
		var unlocked bool
		assert.NoError(t, connection.QueryRowContext(context.Background(),
			"SELECT pg_advisory_unlock("+ErasureLockKeySQL+")", recipientDID).Scan(&unlocked))
		assert.True(t, unlocked)
		assert.NoError(t, connection.Close())
	})
}

// B11: while the recipient's account erasure holds its exclusive erasure
// lock, an automatic label, a grant and a denial for that recipient each
// finish without waiting on the lock, commit, and write no notification. The
// unlocked rows are the positive controls.
func TestModerationOutcomeNotification_ErasureInProgressSkipsTheNotification(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name    string
		reason  string
		arrange func(t *testing.T, f *outcomeNotificationFixture, authorDID string, subject moderation.StrongRef) (string, *adminreports.Report)
		act     func(ctx context.Context, t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, appeal *adminreports.Report)
		// committed checks the outcome committed.
		committed func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, appeal *adminreports.Report)
	}{
		{
			name:   "automatic label",
			reason: "contentLabeled",
			arrange: func(*testing.T, *outcomeNotificationFixture, string, moderation.StrongRef) (string, *adminreports.Report) {
				return "", nil
			},
			act: func(ctx context.Context, t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, _ string, _ *adminreports.Report) {
				result, err := f.autoLabelUnder(ctx, subject, 1)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, moderation.OutcomeApplied, result.Outcome)
			},
			committed: func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, _ *adminreports.Report) {
				assert.Equal(t, 1, f.activeLabels(t, subject.URI), "the label commits")
			},
		},
		{
			name:    "grant",
			reason:  "appealResolved",
			arrange: labelledAndAppealed,
			act: func(ctx context.Context, t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, _ *adminreports.Report) {
				result, err := f.grant(ctx, t, subject, labelActionID)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, moderation.OutcomeApplied, result.Outcome)
			},
			committed: func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, appeal *adminreports.Report) {
				assert.Zero(t, f.activeLabels(t, subject.URI), "the retraction commits")
				status, outcome := f.appealStatus(t, appeal.ID)
				assert.Equal(t, "resolved", status)
				assert.Equal(t, sql.NullString{String: "granted", Valid: true}, outcome)
			},
		},
		{
			name:    "deny",
			reason:  "appealResolved",
			arrange: labelledAndAppealed,
			act: func(ctx context.Context, t *testing.T, f *outcomeNotificationFixture, _ moderation.StrongRef, _ string, appeal *adminreports.Report) {
				require.NoError(t, f.deny(ctx, appeal.ID, "outcome-deny-during-erasure"))
			},
			committed: func(t *testing.T, f *outcomeNotificationFixture, _ moderation.StrongRef, appeal *adminreports.Report) {
				status, outcome := f.appealStatus(t, appeal.ID)
				assert.Equal(t, "resolved", status)
				assert.Equal(t, sql.NullString{String: "denied", Valid: true}, outcome)
			},
		},
	} {
		for _, lock := range []struct {
			name string
			held bool
			want int
		}{
			{name: "erasure lock held", held: true, want: 0},
			{name: "no erasure in progress", want: 1},
		} {
			t.Run(row.name+"/"+lock.name, func(t *testing.T) {
				t.Parallel()
				f := newOutcomeNotificationFixture(t)
				authorDID := f.author(t, "erasing")
				subject := f.post(t, authorDID)
				labelActionID, appeal := row.arrange(t, f, authorDID, subject)
				if lock.held {
					holdErasureLock(t, f.db, authorDID)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()

				row.act(ctx, t, f, subject, labelActionID, appeal)

				require.NoError(t, ctx.Err(), "the call finishes without waiting on the erasure lock")
				row.committed(t, f, subject, appeal)
				assert.Equal(t, lock.want, f.storedRows(t, authorDID, row.reason))
			})
		}
	}
}

// holdRowLock locks the row lockSQL selects (with args) on its own
// transaction until release, and returns that transaction's backend PID.
func holdRowLock(t *testing.T, db *sql.DB, lockSQL string, args ...any) (holderPID int, release func()) {
	t.Helper()
	holder, err := db.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Rollback() })
	require.NoError(t, holder.QueryRowContext(t.Context(), `SELECT pg_backend_pid()`).Scan(&holderPID))
	_, err = holder.ExecContext(t.Context(), lockSQL, args...)
	require.NoError(t, err)
	return holderPID, func() { require.NoError(t, holder.Commit()) }
}

// docs/NOTIFICATIONS.md § Activity time: a label, grant or denial that waits
// on a lock while the recipient marks notifications seen writes a row that is
// newer than that seen_at, so it stays unread.
func TestModerationOutcomeNotification_WriteAfterALockWaitIsUnread(t *testing.T) {
	t.Parallel()
	subjectLock := `SELECT version FROM moderation_subjects WHERE subject_uri = $1 FOR UPDATE`
	for _, row := range []struct {
		name    string
		reason  notifications.Reason
		arrange func(t *testing.T, f *outcomeNotificationFixture, authorDID string, subject moderation.StrongRef) (string, *adminreports.Report)
		// lock holds the row the outcome waits on.
		lock func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, appeal *adminreports.Report) (int, func())
		// act returns the outcome call, which runs on another goroutine and
		// so must not use t.
		act func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, appeal *adminreports.Report) func(ctx context.Context) error
	}{
		{
			name:   "automatic label waiting on the subject lock",
			reason: notifications.ReasonContentLabeled,
			arrange: func(t *testing.T, f *outcomeNotificationFixture, _ string, subject moderation.StrongRef) (string, *adminreports.Report) {
				_, err := f.db.ExecContext(t.Context(), `
					INSERT INTO moderation_subjects (subject_uri, version) VALUES ($1, 0)
					ON CONFLICT (subject_uri) DO NOTHING`, subject.URI)
				require.NoError(t, err)
				return "", nil
			},
			lock: func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, _ *adminreports.Report) (int, func()) {
				return holdRowLock(t, f.db, subjectLock, subject.URI)
			},
			act: func(_ *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, _ string, _ *adminreports.Report) func(context.Context) error {
				return func(ctx context.Context) error {
					_, err := f.autoLabelUnder(ctx, subject, 1)
					return err
				}
			},
		},
		{
			name:    "grant waiting on the subject lock",
			reason:  notifications.ReasonAppealResolved,
			arrange: labelledAndAppealed,
			lock: func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, _ *adminreports.Report) (int, func()) {
				return holdRowLock(t, f.db, subjectLock, subject.URI)
			},
			act: func(t *testing.T, f *outcomeNotificationFixture, subject moderation.StrongRef, labelActionID string, _ *adminreports.Report) func(context.Context) error {
				version := moderationSubjectVersion(t, f.db, subject.URI)
				return func(ctx context.Context) error {
					_, err := f.moderation.RetractContentLabel(ctx, outcomeNotificationAdmin, moderation.RetractContentLabelRequest{
						ActionID: labelActionID, ReviewedSubject: &subject, ExpectedVersion: version,
						IdempotencyKey: "outcome-grant-after-lock-wait",
					})
					return err
				}
			},
		},
		{
			name:    "denial waiting on the appeal row lock",
			reason:  notifications.ReasonAppealResolved,
			arrange: labelledAndAppealed,
			lock: func(t *testing.T, f *outcomeNotificationFixture, _ moderation.StrongRef, appeal *adminreports.Report) (int, func()) {
				return holdRowLock(t, f.db, `SELECT id FROM admin_reports WHERE id = $1 FOR UPDATE`, appeal.ID)
			},
			act: func(_ *testing.T, f *outcomeNotificationFixture, _ moderation.StrongRef, _ string, appeal *adminreports.Report) func(context.Context) error {
				return func(ctx context.Context) error {
					return f.deny(ctx, appeal.ID, "outcome-deny-after-lock-wait")
				}
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newOutcomeNotificationFixture(t)
			authorDID := f.author(t, "lockwait")
			subject := f.post(t, authorDID)
			labelActionID, appeal := row.arrange(t, f, authorDID, subject)
			act := row.act(t, f, subject, labelActionID, appeal)
			holderPID, release := row.lock(t, f, subject, appeal)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			done := make(chan error, 1)
			go func() { done <- act(ctx) }()
			require.Eventually(t, func() bool {
				var waiting bool
				err := f.db.QueryRowContext(ctx,
					`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holderPID).Scan(&waiting)
				return err == nil && waiting
			}, 10*time.Second, 10*time.Millisecond, "fixture: the outcome waits on the held lock")
			// Mark seen at a database time well past the start of the outcome,
			// so a small application/database clock skew cannot order them.
			var blockedAt, seenAt time.Time
			require.NoError(t, f.db.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&blockedAt))
			for attempt := 0; !seenAt.After(blockedAt.Add(500 * time.Millisecond)); attempt++ {
				require.Less(t, attempt, 1000000, "database clock never advanced")
				require.NoError(t, f.db.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&seenAt))
			}
			readRepository, ok := NewNotificationRepository(f.db).(notifications.ReadRepository)
			require.True(t, ok)
			require.NoError(t, readRepository.UpdateSeen(ctx, authorDID, seenAt))
			release()
			require.NoError(t, <-done, "the outcome commits after the lock is released")

			views := f.listedOf(t, authorDID, row.reason)
			require.Len(t, views, 1)
			assert.False(t, views[0].IsRead, "an outcome written after seen_at advanced is unread")
		})
	}
}
