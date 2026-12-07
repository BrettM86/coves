//go:build integration

package moderation_test

import (
	"context"
	"database/sql"
	"strconv"
	"testing"

	"Coves/internal/core/adminreports"
	"Coves/internal/core/notifications"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community appeals against real Postgres: an author contesting rosteralpha's
// nsfw mark through adminreports' SubmitCommunityAppeal over the production
// admin report repository, and a community moderator denying it through the
// CommunityAppealDenialService with the real role authorizer. A denial writes
// one appealResolved row (denied) to the appellant in its transaction, naming
// the community and the denying moderator (chunk 05 B7); a new appeal bumps
// the community's moderators' communityReport groups, whose rows the
// postgres package's tests own.

const (
	communityAppealReason = "the image is a painting"

	// communityAppealEditedCID is the decodable CID a subject carries after
	// its author edits it.
	communityAppealEditedCID = "bafyreicy44vctf2bgqnn5wwzdern7bc2khwi7ku2r66bozl4x6bsrvuj2q"
)

// communityAppealDBFixture is the community label fixture with the admin
// report repository built for rosterInstanceDID, the appeal service over it
// and the community appeal denial service over it and the role authorizer.
type communityAppealDBFixture struct {
	*communityLabelDBFixture
	reports adminreports.Repository
	appeals adminreports.Service
	denials *adminreports.CommunityAppealDenialService
}

func newCommunityAppealDBFixture(t *testing.T) *communityAppealDBFixture {
	t.Helper()
	f := newCommunityLabelDBFixture(t)
	gates, err := notifications.NewModerationOutcomeGates(rosterInstanceDID, notifications.TrustNoBridgeHosts{})
	require.NoError(t, err)
	reports := postgres.NewAdminReportRepository(f.db, gates)
	reader, ok := reports.(adminreports.AppealSubjectReader)
	require.True(t, ok, "the admin report repository is the appeal subject reader")
	communityAppeals, ok := reports.(adminreports.CommunityAppealRepository)
	require.True(t, ok, "the admin report repository is the community appeal repository")
	denials, ok := reports.(adminreports.CommunityAppealDenialRepository)
	require.True(t, ok, "the admin report repository is the community appeal denial repository")
	return &communityAppealDBFixture{
		communityLabelDBFixture: f,
		reports:                 reports,
		appeals: adminreports.NewService(reports,
			adminreports.WithAppealSubjectReader(reader), adminreports.WithCommunityAppealRepository(communityAppeals)),
		denials: adminreports.NewCommunityAppealDenialService(denials, f.authorizer),
	}
}

// appealRequest is the author's community appeal of the subject at its
// indexed CID.
func appealRequest(subject labelDBSubject) adminreports.AppealRequest {
	return adminreports.AppealRequest{
		ReporterDID: postDBAuthor, SubjectURI: subject.URI, SubjectCID: subject.CID, Reason: communityAppealReason,
	}
}

// submitCommunityAppeal files the author's community appeal of the subject
// and requires it stored.
func (f *communityAppealDBFixture) submitCommunityAppeal(t *testing.T, subject labelDBSubject) int64 {
	t.Helper()
	appeal, err := f.appeals.SubmitCommunityAppeal(context.Background(), appealRequest(subject))
	require.NoError(t, err, "fixture: the author's community appeal is accepted")
	require.NotNil(t, appeal, "fixture: the community appeal is returned")
	require.NotZero(t, appeal.ID, "fixture: the community appeal is stored")
	return appeal.ID
}

// markedAppealSubject is a decodable rosteralpha post carrying rosteralpha's
// seeded nsfw mark, and the mark's label action.
func (f *communityAppealDBFixture) markedAppealSubject(t *testing.T) (labelDBSubject, string) {
	t.Helper()
	subject := f.seedDecodableLabelSubject(t, labelSubjectPost)
	f.seedMark(t, rosterCommunity, subject)
	actions := f.labelActionIDs(t, subject)
	require.Len(t, actions, 1, "fixture: one label action marks the subject")
	return subject, actions[0]
}

// notificationRowsOf counts recipientDID's notification rows, of any reason.
func (f *communityAppealDBFixture) notificationRowsOf(t *testing.T, recipientDID string) int {
	t.Helper()
	var count int
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE recipient_did = $1`, recipientDID).Scan(&count))
	return count
}

// communityAppealDetail is the moderation_detail of an appealResolved row
// for a rosteralpha appeal decided by moderatorDID; empty for an actorless
// grant, whose row names only the community.
func communityAppealDetail(moderatorDID string) map[string]any {
	detail := map[string]any{"labelScope": "community", "communityDid": "did:plc:rosteralpha"}
	if moderatorDID != "" {
		detail["moderatorDid"] = moderatorDID
	}
	return detail
}

// appealResolvedNotification is the appealResolved row the appellant gets
// when their appeal appealID of subject is decided with outcome.
func appealResolvedNotification(subject markedSubject, appealID int64, outcome string, detail map[string]any) storedModerationNotification {
	row := storedModerationNotification{
		Reason: "appealResolved", EventID: strconv.FormatInt(appealID, 10), SubjectURI: subject.URI,
		SubjectCID: validString(subject.CID), AppealOutcome: validString(outcome), Detail: detail,
	}
	if subject.Root != "" {
		row.RootPostURI = validString(subject.Root)
	}
	return row
}

// notificationRows counts every notification row, of any reason.
func (f *communityAppealDBFixture) notificationRows(t *testing.T) int {
	t.Helper()
	var count int
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM notifications`).Scan(&count))
	return count
}

// storedAppeal is one appeal row of admin_reports.
type storedAppeal struct {
	ID                                    int64
	ReporterDID, TargetType, Reason       string
	Explanation, Status                   string
	SubjectCID, AppealedActionID          sql.NullString
	CommunityDID                          sql.NullString
	AppealOutcome, ResolvedBy             sql.NullString
	ResolutionIdempotencyKey, GrantedByID sql.NullString
	Resolved                              bool // resolved_at is set
}

// storedAppeals is the appeals of the subject, oldest first.
func (f *communityAppealDBFixture) storedAppeals(t *testing.T, subject labelDBSubject) []storedAppeal {
	t.Helper()
	rows, err := f.db.Query(`
		SELECT id, reporter_did, target_type, reason, COALESCE(explanation, ''), status, subject_cid,
		       appealed_action_id, community_did, appeal_outcome, resolved_by, resolution_idempotency_key,
		       granted_by_action_id, resolved_at IS NOT NULL
		FROM admin_reports WHERE target_uri = $1 AND reason = 'appeal' ORDER BY id
	`, subject.URI)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := []storedAppeal{}
	for rows.Next() {
		var appeal storedAppeal
		require.NoError(t, rows.Scan(&appeal.ID, &appeal.ReporterDID, &appeal.TargetType, &appeal.Reason,
			&appeal.Explanation, &appeal.Status, &appeal.SubjectCID, &appeal.AppealedActionID, &appeal.CommunityDID,
			&appeal.AppealOutcome, &appeal.ResolvedBy, &appeal.ResolutionIdempotencyKey, &appeal.GrantedByID,
			&appeal.Resolved))
		out = append(out, appeal)
	}
	require.NoError(t, rows.Err())
	return out
}

func validString(value string) sql.NullString { return sql.NullString{String: value, Valid: true} }

// B4: the author of a post or comment carrying rosteralpha's active nsfw mark
// appeals it: one open appeal names rosteralpha, the appealed version and the
// mark's label action. The appellant is notified of nothing and the mark
// stays.
func TestCommunityAppealDB_AuthorAppealsTheCommunityMark(t *testing.T) {
	t.Parallel()
	for _, kind := range labelSubjectKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newCommunityAppealDBFixture(t)
			subject := f.seedDecodableLabelSubject(t, kind)
			_, err := f.labelContent(rosterModerator, subject, f.labelVersion(t, subject), "label-1")
			require.NoError(t, err, "fixture: M marks the subject")
			actions := f.labelActionIDs(t, subject)
			require.Len(t, actions, 1, "fixture: one label action marks the subject")
			labelActionID := actions[0]
			appellantRowsBefore := f.notificationRowsOf(t, postDBAuthor)

			appeal, err := f.appeals.SubmitCommunityAppeal(context.Background(), appealRequest(subject))

			require.NoError(t, err)
			require.NotNil(t, appeal)
			assert.Equal(t, []storedAppeal{{
				ID: appeal.ID, ReporterDID: "did:plc:rosterauthor", TargetType: kind, Reason: "appeal",
				Explanation: "the image is a painting", Status: "open",
				SubjectCID:       validString(labelSubjectCIDs[kind]),
				AppealedActionID: validString(labelActionID),
				CommunityDID:     validString("did:plc:rosteralpha"),
			}}, f.storedAppeals(t, subject), "one open appeal of rosteralpha's mark at the appealed version")
			assert.Equal(t, appellantRowsBefore, f.notificationRowsOf(t, postDBAuthor), "the appeal notifies the appellant of nothing")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Active, "the mark stays active")
			assert.Equal(t, labelActionID, decision.ActionID)
		})
	}
}

// B4: a community appeal is refused, and nothing is stored or notified, when
// the caller is not the author, nothing is marked, the mark is a community's
// this instance does not host or has removed, the appealed version is not the
// indexed one, or the author's appeal of the mark is still open.
func TestCommunityAppealDB_Refusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// arrange seeds the subject and returns the request to refuse.
		arrange  func(t *testing.T, f *communityAppealDBFixture) (labelDBSubject, adminreports.AppealRequest)
		wantErr  error
		wantRows int
	}{
		{
			name: "caller is not the author", wantErr: adminreports.ErrNotSubjectAuthor,
			arrange: func(t *testing.T, f *communityAppealDBFixture) (labelDBSubject, adminreports.AppealRequest) {
				subject, _ := f.markedAppealSubject(t)
				request := appealRequest(subject)
				request.ReporterDID = rosterOutsider
				return subject, request
			},
		},
		{
			name: "no active mark", wantErr: adminreports.ErrNoActiveLabel,
			arrange: func(t *testing.T, f *communityAppealDBFixture) (labelDBSubject, adminreports.AppealRequest) {
				subject := f.seedDecodableLabelSubject(t, labelSubjectPost)
				return subject, appealRequest(subject)
			},
		},
		{
			name: "mark of a community this instance does not host", wantErr: adminreports.ErrNotAppealable,
			arrange: func(t *testing.T, f *communityAppealDBFixture) (labelDBSubject, adminreports.AppealRequest) {
				seed := postDBSeedFor("3kpostbridged1")
				seed.CID = labelSubjectCIDs[labelSubjectPost]
				post := f.seedUnhostedCommunityPost(t, seed)
				subject := labelSubjectIn(postDBUnhostedCommunity, labelSubjectPost, post.URI, post.CID, post.URI)
				f.seedMark(t, postDBUnhostedCommunity, subject)
				return subject, appealRequest(subject)
			},
		},
		{
			name: "mark of a community the instance removed", wantErr: adminreports.ErrNotAppealable,
			arrange: func(t *testing.T, f *communityAppealDBFixture) (labelDBSubject, adminreports.AppealRequest) {
				subject, _ := f.markedAppealSubject(t)
				f.removeCommunityAtInstance(t, rosterCommunity)
				require.True(t, f.labelDecision(t, subject).Active, "fixture: the mark is still recorded active")
				return subject, appealRequest(subject)
			},
		},
		{
			name: "subject edited since the appealed version", wantErr: adminreports.ErrSubjectChanged,
			arrange: func(t *testing.T, f *communityAppealDBFixture) (labelDBSubject, adminreports.AppealRequest) {
				subject, _ := f.markedAppealSubject(t)
				request := appealRequest(subject)
				f.editSubject(t, subject, communityAppealEditedCID)
				return subject, request
			},
		},
		{
			name: "the author's appeal of the mark is open", wantErr: adminreports.ErrAppealAlreadyOpen, wantRows: 1,
			arrange: func(t *testing.T, f *communityAppealDBFixture) (labelDBSubject, adminreports.AppealRequest) {
				subject, _ := f.markedAppealSubject(t)
				f.submitCommunityAppeal(t, subject)
				return subject, appealRequest(subject)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityAppealDBFixture(t)
			subject, request := tt.arrange(t, f)
			notificationsBefore := f.notificationRows(t)

			appeal, err := f.appeals.SubmitCommunityAppeal(context.Background(), request)

			assert.ErrorIs(t, err, tt.wantErr)
			assert.Nil(t, appeal, "a refused appeal returns nothing")
			assert.Len(t, f.storedAppeals(t, subject), tt.wantRows, "the refusal stores no appeal")
			assert.Equal(t, notificationsBefore, f.notificationRows(t), "the refusal writes no notification")
		})
	}
}

// B8: a rosteralpha moderator, or an instance admin acting through the
// community, denies an open community appeal: it is resolved denied by them
// with the key, the mark stays and the appellant gets one appealResolved row
// (denied) naming the community and the caller (chunk 05 B7). The same key
// replays the stored result and writes nothing; another key is refused as
// already resolved. An appellant who moderates the community and denies
// their own appeal gets no row: nobody is notified of their own action.
func TestCommunityAppealDB_ModeratorDenies(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, callerDID string
		// selfDenial: the caller is the appellant, made a moderator of the
		// community after the appeal is filed; no row is written.
		selfDenial bool
	}{
		{name: "moderator", callerDID: rosterModerator},
		{name: "instance admin acting", callerDID: rosterAdmin},
		{name: "the appellant moderating the community", callerDID: postDBAuthor, selfDenial: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityAppealDBFixture(t)
			ctx := context.Background()
			subject, labelActionID := f.markedAppealSubject(t)
			appealID := f.submitCommunityAppeal(t, subject)
			if tt.selfDenial {
				f.grantModerator(t, rosterCommunity, postDBAuthor, "3kauthormoderator1")
			}
			notificationsBefore := f.notificationRows(t)
			request := adminreports.DenyCommunityAppealRequest{
				AppealID: strconv.FormatInt(appealID, 10), CallerDID: tt.callerDID, IdempotencyKey: "deny-1",
			}

			denied, err := f.denials.DenyAppeal(ctx, request)

			require.NoError(t, err)
			require.NotNil(t, denied, "the denial returns the decided appeal")
			assert.Equal(t, appealID, denied.ID)
			assert.Equal(t, adminreports.StatusResolved, denied.Status)
			if assert.NotNil(t, denied.AppealOutcome) {
				assert.Equal(t, "denied", *denied.AppealOutcome)
			}
			want := []storedAppeal{{
				ID: appealID, ReporterDID: "did:plc:rosterauthor", TargetType: "post", Reason: "appeal",
				Explanation: "the image is a painting", Status: "resolved",
				SubjectCID:               validString("bafyreihz23zwigwnoixwebzfjbdzgl57kkbghk2eubouvziyzgq5jwxhqq"),
				AppealedActionID:         validString(labelActionID),
				CommunityDID:             validString("did:plc:rosteralpha"),
				AppealOutcome:            validString("denied"),
				ResolvedBy:               validString(tt.callerDID),
				ResolutionIdempotencyKey: validString("deny-1"),
				Resolved:                 true,
			}}
			assert.Equal(t, want, f.storedAppeals(t, subject), "the appeal is resolved denied by the caller")
			decision := f.labelDecision(t, subject)
			assert.True(t, decision.Active, "the mark stays active")
			assert.Equal(t, labelActionID, decision.ActionID)
			wantRows := []storedModerationNotification{
				appealResolvedNotification(markedDecodablePost, appealID, "denied", communityAppealDetail(tt.callerDID)),
			}
			if tt.selfDenial {
				wantRows = []storedModerationNotification{}
			}
			assert.Equal(t, wantRows, moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"),
				"the denial writes one appealResolved row to the appellant, none for a self-denial")
			assert.Equal(t, notificationsBefore+len(wantRows), f.notificationRows(t), "the denial writes no other notification")

			replay, err := f.denials.DenyAppeal(ctx, request)
			require.NoError(t, err, "the same key replays the denial")
			require.NotNil(t, replay)
			assert.Equal(t, appealID, replay.ID)
			assert.Equal(t, adminreports.StatusResolved, replay.Status)
			assert.Equal(t, want, f.storedAppeals(t, subject), "the replay changes nothing")

			request.IdempotencyKey = "deny-2"
			again, err := f.denials.DenyAppeal(ctx, request)
			assert.ErrorIs(t, err, adminreports.ErrAppealAlreadyResolved, "another key is refused")
			assert.Nil(t, again)
			assert.Equal(t, want, f.storedAppeals(t, subject), "the refused denial changes nothing")
			assert.Equal(t, wantRows, moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"),
				"the replay and the refused denial write no appealResolved row")
			assert.Equal(t, notificationsBefore+len(wantRows), f.notificationRows(t), "the replay and the refused denial notify nobody")
		})
	}
}

// B7 (chunk 05): the denial's appealResolved row shares its transaction. When
// the row cannot be written, the denial fails and the appeal stays open.
func TestCommunityAppealDB_AFailedRowRollsBackTheDenial(t *testing.T) {
	t.Parallel()
	f := newCommunityAppealDBFixture(t)
	subject, labelActionID := f.markedAppealSubject(t)
	appealID := f.submitCommunityAppeal(t, subject)
	before := f.storedAppeals(t, subject)
	require.Equal(t, []storedAppeal{openCommunityAppealOfThePost(appealID, labelActionID)}, before,
		"fixture: the appeal is open")
	testkit.ForceFailureOn(t, f.db, "BEFORE INSERT", "notifications", "NEW.reason = 'appealResolved'")

	denied, err := f.denials.DenyAppeal(context.Background(), adminreports.DenyCommunityAppealRequest{
		AppealID: strconv.FormatInt(appealID, 10), CallerDID: rosterModerator, IdempotencyKey: "deny-1",
	})

	require.Error(t, err, "the failed appealResolved row fails the denial")
	assert.Nil(t, denied)
	assert.Equal(t, before, f.storedAppeals(t, subject), "the appeal stays open")
	assert.Empty(t, moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"), "no row")
}

// B8: a community appeal is decided only through the community. A caller
// without a role there is forbidden, and the instance admins' denyAppeal does
// not find it; either way it stays open and nothing is notified. The instance
// admins' listAppeals does not list it.
func TestCommunityAppealDB_DenialRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		deny    func(t *testing.T, f *communityAppealDBFixture, appealID int64) error
		wantErr error
	}{
		{
			name: "caller without a role in the community", wantErr: adminreports.ErrCommunityQueueForbidden,
			deny: func(t *testing.T, f *communityAppealDBFixture, appealID int64) error {
				_, err := f.denials.DenyAppeal(context.Background(), adminreports.DenyCommunityAppealRequest{
					AppealID: strconv.FormatInt(appealID, 10), CallerDID: rosterOutsider, IdempotencyKey: "deny-1",
				})
				return err
			},
		},
		{
			name: "instance admins' moderation.denyAppeal", wantErr: adminreports.ErrAppealNotFound,
			deny: func(t *testing.T, f *communityAppealDBFixture, appealID int64) error {
				queue, ok := f.reports.(adminreports.AppealQueueRepository)
				require.True(t, ok, "the admin report repository is the appeal queue repository")
				_, err := adminreports.NewAppealQueueService(queue).DenyAppeal(context.Background(), adminreports.DenyAppealRequest{
					AppealID: appealID, AdminDID: rosterAdmin, IdempotencyKey: "deny-1",
				})
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityAppealDBFixture(t)
			subject, labelActionID := f.markedAppealSubject(t)
			appealID := f.submitCommunityAppeal(t, subject)
			before := f.storedAppeals(t, subject)
			require.Len(t, before, 1)
			require.Equal(t, "open", before[0].Status, "fixture: the appeal is open")
			notificationsBefore := f.notificationRows(t)

			err := tt.deny(t, f, appealID)

			assert.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, before, f.storedAppeals(t, subject), "the appeal stays open")
			assert.Equal(t, labelActionID, f.labelDecision(t, subject).ActionID, "the mark is unchanged")
			assert.Equal(t, notificationsBefore, f.notificationRows(t), "nothing is notified")
		})
	}

	t.Run("instance admins' listAppeals", func(t *testing.T) {
		t.Parallel()
		f := newCommunityAppealDBFixture(t)
		subject, _ := f.markedAppealSubject(t)
		appealID := f.submitCommunityAppeal(t, subject)
		queue, ok := f.reports.(adminreports.AppealQueueRepository)
		require.True(t, ok, "the admin report repository is the appeal queue repository")

		listed, _, err := queue.ListOpenAppeals(context.Background(), 100, "")

		require.NoError(t, err)
		listedIDs := []int64{}
		for _, appeal := range listed {
			listedIDs = append(listedIDs, appeal.ID)
		}
		assert.NotContains(t, listedIDs, appealID, "the instance admins' queue does not list a community appeal")
	})
}

// B8: the community's denyAppeal does not find an instance appeal: a
// rosteralpha moderator cannot decide an appeal of the instance's label.
func TestCommunityAppealDB_CommunityDenialDoesNotFindAnInstanceAppeal(t *testing.T) {
	t.Parallel()
	f := newCommunityAppealDBFixture(t)
	ctx := context.Background()
	subject := f.seedDecodableLabelSubject(t, labelSubjectPost)
	f.labelAtInstance(t, subject)
	instanceAppeal, err := f.appeals.SubmitAppeal(ctx, appealRequest(subject))
	require.NoError(t, err, "fixture: the author appeals the instance label")
	require.NotNil(t, instanceAppeal)
	before := f.storedAppeals(t, subject)
	require.Len(t, before, 1)
	require.Equal(t, "open", before[0].Status, "fixture: the instance appeal is open")
	notificationsBefore := f.notificationRows(t)

	denied, err := f.denials.DenyAppeal(ctx, adminreports.DenyCommunityAppealRequest{
		AppealID: strconv.FormatInt(instanceAppeal.ID, 10), CallerDID: rosterModerator, IdempotencyKey: "deny-1",
	})

	assert.ErrorIs(t, err, adminreports.ErrAppealNotFound)
	assert.Nil(t, denied)
	assert.Equal(t, before, f.storedAppeals(t, subject), "the instance appeal stays open")
	assert.True(t, f.instanceDecisionActive(t, subject, "label"), "the instance label stays")
	assert.Equal(t, notificationsBefore, f.notificationRows(t), "nothing is notified")
}
