//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/adminreports"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A community appeal in the community report groups (PRD_COMMUNITY_MODERATOR_NSFW
// § 4.7, docs/NOTIFICATIONS.md "Community report groups"): a new community
// appeal bumps the communityReport group of every usable roster member of its
// community except the appellant, in the appeal's transaction. The group is
// served while the community holds an undecided appeal on a visible subject
// that the recipient did not file, and reportCount counts such appeals beside
// the open visible reports. Dismissals and community removals act on reports
// only.

var appealNotificationAt = time.Date(2026, 11, 3, 9, 30, 0, 0, time.UTC)

// reportGroups is recipientDID's listed communityReport groups. The
// appellant's own contentLabeled row, if the mark wrote one, is left out.
func (f reportNotificationFixture) reportGroups(t *testing.T, recipientDID string) []reportNotificationView {
	t.Helper()
	groups := []reportNotificationView{}
	for _, view := range f.listed(t, recipientDID) {
		if view.Reason == notifications.ReasonCommunityReport {
			groups = append(groups, view)
		}
	}
	return groups
}

// grantByOutsideDelete ends the community's mark on subjectURI with a
// firehose delete of the mark's record written outside Coves, granting its
// open appeal.
func (f reportNotificationFixture) grantByOutsideDelete(t *testing.T, communityDID, subjectURI string) {
	t.Helper()
	outcome, err := NewCommunityContentLabelRepository(f.db, fixtures.ModerationOutcomeGates(t)).DeleteContentLabel(
		context.Background(), communityDID, cclErasureRecordKey(subjectURI, "nsfw"), "3mcclerasure3")
	require.NoError(t, err)
	require.Equal(t, moderation.CommunityContentLabelRetracted, outcome, "fixture: the delete ends the mark")
}

// denyAppeal denies the community appeal as moderatorDID.
func (f reportNotificationFixture) denyAppeal(t *testing.T, appealID int64, moderatorDID string) {
	t.Helper()
	repo, ok := f.reports.(adminreports.CommunityAppealDenialRepository)
	require.True(t, ok, "the admin report repository is the community appeal denial repository")
	denied, err := repo.DenyOpenCommunityAppeal(context.Background(), appealID, moderatorDID, "deny-1", time.Now())
	require.NoError(t, err)
	require.True(t, denied, "fixture: the appeal is denied")
}

// B9: an author contests the community's mark on their post while the
// community's queue is empty. Every roster member but the appellant lists
// one unread group with one entry; the appellant, an outsider or one of the
// community's moderators, gets no group.
func TestCommunityReportNotification_CommunityAppealNotifiesTheRosterExceptTheAppellant(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		// appellant picks the post's author from the roster, or the outsider
		// queueAppealAuthor when it returns "".
		appellant func(community reportNotificationCommunity) string
	}{
		{name: "outside author", appellant: func(reportNotificationCommunity) string { return "" }},
		{name: "author moderating the community", appellant: func(c reportNotificationCommunity) string { return c.Moderators[1] }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newReportNotificationFixture(t)
			community := f.rosteredCommunity(t, hostedCommunity, "rnappeal", 2)
			appellant := tt.appellant(community)
			if appellant == "" {
				appellant = queueAppealAuthor
				createTestUser(t, f.db, "rnappealauthor.test", appellant)
			}
			postURI, postCID := queueAppealPostBy(t, f.communityQueueFixture, community.DID, appellant, "rnappealpost")
			f.assertNothingListed(t, community.recipients(), "fixture: the queue is empty")

			f.communityAppealBy(t, appellant, community.DID, postURI, postCID, adminreports.TargetTypePost, appealNotificationAt)

			for _, recipient := range community.recipients() {
				if recipient == appellant {
					continue
				}
				assert.Equal(t, unreadGroup(community.DID, 1), f.listed(t, recipient),
					"%s lists one unread group counting the appeal", recipient)
				assert.Equal(t, 1, f.unread(t, recipient), "%s has the group unread", recipient)
			}
			assert.Empty(t, f.reportGroups(t, appellant), "the appellant is not notified of their own appeal")
			assert.Equal(t, 0, storedCommunityReportRows(t, f.db, appellant, community.DID),
				"no group is stored for the appellant")
		})
	}
}

// B9: deciding the only appeal, by a grant (the mark's record deleted) or a
// denial, empties the queue and the group is no longer served or counted.
func TestCommunityReportNotification_DecidingTheAppealClearsTheGroup(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		decide func(t *testing.T, f reportNotificationFixture, community reportNotificationCommunity, appeal *adminreports.Report)
	}{
		{name: "granted", decide: func(t *testing.T, f reportNotificationFixture, community reportNotificationCommunity, appeal *adminreports.Report) {
			f.grantByOutsideDelete(t, community.DID, appeal.TargetURI)
		}},
		{name: "denied", decide: func(t *testing.T, f reportNotificationFixture, community reportNotificationCommunity, appeal *adminreports.Report) {
			f.denyAppeal(t, appeal.ID, community.Moderators[0])
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newReportNotificationFixture(t)
			community := f.rosteredCommunity(t, hostedCommunity, "rndecide", 2)
			postURI, postCID := queueAppealPost(t, f.communityQueueFixture, community.DID, "rndecidepost")
			appeal := f.communityAppeal(t, community.DID, postURI, postCID, adminreports.TargetTypePost, appealNotificationAt)
			for _, recipient := range community.recipients() {
				assert.Equal(t, unreadGroup(community.DID, 1), f.listed(t, recipient),
					"%s lists the group for the open appeal", recipient)
			}

			tt.decide(t, f, community, appeal)

			f.assertNothingListed(t, community.recipients(), "the only appeal is decided")
		})
	}
}

// B9 (plan review r1 #2): a moderator who read their group (an outsider's
// report, still open) gets that same group back unread when an appeal is
// filed: one stored row, one unread notification, counting both entries.
func TestCommunityReportNotification_AppealMakesAReadGroupUnreadAgain(t *testing.T) {
	t.Parallel()
	f := newReportNotificationFixture(t)
	ctx := context.Background()
	community := f.rosteredCommunity(t, hostedCommunity, "rnreread", 2)
	reportedPost := seedVisibilityPost(t, f.db, community.DID, "did:plc:rnauthor", "rnrereadreported", "reported", communityQueuePostCreated)
	appealedURI, appealedCID := queueAppealPost(t, f.communityQueueFixture, community.DID, "rnrereadappealed")
	f.report(t, "did:plc:rnrereadreporter", reportedPost, adminreports.TargetTypePost, adminreports.ReasonSpam, reportNotificationAt)
	f.requireRosterNotified(t, community, community.recipients(), 1)
	seenModerator := community.Moderators[0]
	page, err := f.notifications.List(ctx, seenModerator, "", 50)
	require.NoError(t, err)
	require.Len(t, page.Notifications, 1, "fixture: the moderator has the group to mark seen")
	require.NoError(t, f.notifications.UpdateSeen(ctx, seenModerator, page.Notifications[0].SortAt.Add(time.Microsecond)))
	require.Equal(t, 0, f.unread(t, seenModerator), "fixture: marking seen past the group reads it")

	f.communityAppeal(t, community.DID, appealedURI, appealedCID, adminreports.TargetTypePost, appealNotificationAt)

	assert.Equal(t, unreadGroup(community.DID, 2), f.listed(t, seenModerator),
		"the appeal bumps the same group, unread again, counting the report and the appeal")
	assert.Equal(t, 1, f.unread(t, seenModerator), "the bumped group is the one unread notification")
	assert.Equal(t, 1, storedCommunityReportRows(t, f.db, seenModerator, community.DID), "one stored group")
}

// B9 (plan review r1 #3): a moderator whose group outlived an earlier,
// since-dismissed report files their own appeal. Their group is not revived;
// the other roster members are notified of it.
func TestCommunityReportNotification_OwnAppealDoesNotReviveTheAppellantsGroup(t *testing.T) {
	t.Parallel()
	f := newReportNotificationFixture(t)
	community := f.rosteredCommunity(t, hostedCommunity, "rnownappeal", 2)
	appellant := community.Moderators[0]
	reportedPost := seedVisibilityPost(t, f.db, community.DID, "did:plc:rnauthor", "rnownappealreported", "reported", communityQueuePostCreated)
	appealedURI, appealedCID := queueAppealPostBy(t, f.communityQueueFixture, community.DID, appellant, "rnownappealappealed")
	f.report(t, "did:plc:rnownappealreporter", reportedPost, adminreports.TargetTypePost, adminreports.ReasonSpam, reportNotificationAt)
	f.requireRosterNotified(t, community, community.recipients(), 1)
	f.dismiss(t, community.DID, reportedPost, community.Moderators[1], "rnownappeal-dismiss")
	f.assertNothingListed(t, community.recipients(), "fixture: the dismissal empties the queue")

	f.communityAppealBy(t, appellant, community.DID, appealedURI, appealedCID, adminreports.TargetTypePost, appealNotificationAt)

	assert.Empty(t, f.reportGroups(t, appellant), "the only queue entry is the moderator's own appeal")
	for _, recipient := range []string{community.Owner, community.Moderators[1]} {
		assert.Equal(t, unreadGroup(community.DID, 1), f.listed(t, recipient),
			"%s lists the group for the moderator's appeal", recipient)
		assert.Equal(t, 1, f.unread(t, recipient), "%s has the group unread", recipient)
	}
}

// B9: the group bump shares the appeal's transaction. When it fails, the
// appeal fails and nothing is stored.
func TestCommunityReportNotification_AFailedGroupBumpFailsTheAppeal(t *testing.T) {
	t.Parallel()
	f := newReportNotificationFixture(t)
	community := f.rosteredCommunity(t, hostedCommunity, "rnappealfail", 1)
	postURI, postCID := queueAppealPost(t, f.communityQueueFixture, community.DID, "rnappealfailpost")
	testkit.ForceFailureOn(t, f.db, "BEFORE INSERT", "notifications", "NEW.reason = 'communityReport'")

	_, err := f.fileCommunityAppeal(t, queueAppealAuthor, community.DID, postURI, postCID, adminreports.TargetTypePost)

	require.Error(t, err, "the failed group bump fails the appeal")
	var appeals int
	require.NoError(t, f.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM admin_reports WHERE reason = 'appeal' AND target_uri = $1`, postURI).Scan(&appeals))
	assert.Zero(t, appeals, "no appeal is stored")
	assert.Equal(t, 0, communityReportRows(t, f.db), "no group is stored")
}

// B10: one open report on post X and one undecided appeal on comment Y count
// two. The community removing Y hides the appeal (count one, report only); a
// dismissal of X's report leaves the group served for the appeal (count one).
func TestCommunityReportNotification_ReportCountIncludesUndecidedVisibleAppeals(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		act  func(t *testing.T, f reportNotificationFixture, community reportNotificationCommunity, reportedPost, appealedComment string)
	}{
		{name: "community removal of the appealed comment", act: func(t *testing.T, f reportNotificationFixture, community reportNotificationCommunity, _, appealedComment string) {
			applied, err := NewCommunityCommentRemovalRepository(f.db, fixtures.ModerationOutcomeGates(t)).RecordRemoval(context.Background(), moderation.CommunityCommentRemoval{
				RepositoryDID: community.DID, RecordKey: "rncountremoval", RecordCID: "bafyreirncountremoval",
				Rev: testkit.TID(), SubjectURI: appealedComment, SubjectCID: "bafycmtrncountcomment", Code: "spam",
			})
			require.NoError(t, err)
			require.Equal(t, moderation.CommunityCommentRemovalApplied, applied, "fixture: the community removes the comment")
		}},
		{name: "dismissal of the reported post", act: func(t *testing.T, f reportNotificationFixture, community reportNotificationCommunity, reportedPost, _ string) {
			f.dismiss(t, community.DID, reportedPost, community.Moderators[0], "rncount-dismiss")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newReportNotificationFixture(t)
			community := f.rosteredCommunity(t, hostedCommunity, "rncount", 2)
			reportedPost := seedVisibilityPost(t, f.db, community.DID, "did:plc:rnauthor", "rncountreported", "reported", communityQueuePostCreated)
			rootPost := seedVisibilityPost(t, f.db, community.DID, "did:plc:rnauthor", "rncountroot", "root", communityQueuePostCreated)
			appealedComment := seedActorComment(t, f.db, queueAppealAuthor, rootPost, "rncountcomment", communityQueuePostCreated)
			f.report(t, "did:plc:rncountreporter", reportedPost, adminreports.TargetTypePost, adminreports.ReasonSpam, reportNotificationAt)
			f.communityAppeal(t, community.DID, appealedComment, "bafycmtrncountcomment", adminreports.TargetTypeComment, appealNotificationAt)
			for _, recipient := range community.recipients() {
				assert.Equal(t, unreadGroup(community.DID, 2), f.listed(t, recipient),
					"%s's group counts the report and the appeal", recipient)
			}

			tt.act(t, f, community, reportedPost, appealedComment)

			for _, recipient := range community.recipients() {
				assert.Equal(t, unreadGroup(community.DID, 1), f.listed(t, recipient),
					"%s's group counts the one entry left visible", recipient)
			}
		})
	}
}

// Review r1 #1: a roster moderator's erasure in progress, holding the
// exclusive erasure gate and then waiting to lock the appealed post (as
// postgresUserRepo.Delete does for content the account voted on or replied
// to), does not deadlock against a new appeal that share-locks that post.
// The appeal tries each candidate's gate without waiting and skips the
// erasing moderator; the rest of the roster is notified.
func TestCommunityReportNotification_AppealDoesNotDeadlockWithARosterErasure(t *testing.T) {
	t.Parallel()
	f := newReportNotificationFixture(t)
	community := f.rosteredCommunity(t, hostedCommunity, "rnerasing", 2)
	erasingModerator := community.Moderators[0]
	postURI, postCID := queueAppealPost(t, f.communityQueueFixture, community.DID, "rnerasingpost")
	cclErasureMark(t, f.db, community.DID, postURI, postCID)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	eraser, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	require.NoError(t, err)
	defer func() { _ = eraser.Rollback() }()
	_, err = eraser.ExecContext(ctx, "SELECT pg_advisory_xact_lock("+ErasureLockKeySQL+")", erasingModerator)
	require.NoError(t, err, "fixture: the erasure holds the moderator's exclusive gate")
	_, err = eraser.ExecContext(ctx, `INSERT INTO deleted_accounts (did, deleted_at) VALUES ($1, NOW())`, erasingModerator)
	require.NoError(t, err, "fixture: the erasure writes its marker")

	repo, ok := f.reports.(adminreports.CommunityAppealRepository)
	require.True(t, ok, "the admin report repository is the community appeal repository")
	cid := postCID
	appeal := &adminreports.Report{
		ReporterDID: queueAppealAuthor, TargetURI: postURI, TargetType: adminreports.TargetTypePost,
		Reason: adminreports.ReasonAppeal, Explanation: queueAppealReason, Status: adminreports.StatusOpen,
		SubjectCID: &cid,
	}
	appealDone := make(chan error, 1)
	go func() { appealDone <- repo.CreateCommunityAppeal(ctx, appeal) }()

	// Wait until the appeal has finished or is waiting on the erasing
	// moderator's gate while holding its share lock on the post.
	var appealErr error
	appealFinished := false
	testkit.WaitFor(t, 5*time.Second, func() (bool, error) {
		select {
		case appealErr = <-appealDone:
			appealFinished = true
			return true, nil
		default:
		}
		var waiting bool
		err := f.db.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM pg_locks
				WHERE locktype = 'advisory' AND NOT granted
				  AND objid = ((`+ErasureLockKeySQL+`)::bigint & 4294967295)::oid)`,
			erasingModerator).Scan(&waiting)
		return waiting, err
	}, testkit.WithDescription("the appeal to finish or wait on the erasing moderator's gate"), testkit.WithPollInterval(10*time.Millisecond))

	_, eraserErr := eraser.ExecContext(ctx, `SELECT 1 FROM posts WHERE uri = $1 FOR NO KEY UPDATE`, postURI)
	require.NoError(t, eraser.Rollback())
	if !appealFinished {
		appealErr = <-appealDone
	}

	require.NoError(t, eraserErr, "the erasure locks the appealed post without a deadlock")
	require.NoError(t, appealErr, "the appeal completes without waiting on the erasure")
	assert.Equal(t, 0, storedCommunityReportRows(t, f.db, erasingModerator, community.DID),
		"the moderator being erased is not bumped")
	for _, recipient := range []string{community.Owner, community.Moderators[1]} {
		assert.Equal(t, unreadGroup(community.DID, 1), f.listed(t, recipient),
			"%s lists the group for the appeal", recipient)
	}
}

// Review r1 #2: an undecided appeal alone in the queue, on a subject the
// community removed, serves no group.
func TestCommunityReportNotification_AppealOnACommunityRemovedSubjectServesNoGroup(t *testing.T) {
	t.Parallel()
	f := newReportNotificationFixture(t)
	community := f.rosteredCommunity(t, hostedCommunity, "rnremovedonly", 2)
	rootPost := seedVisibilityPost(t, f.db, community.DID, "did:plc:rnauthor", "rnremovedonlyroot", "root", communityQueuePostCreated)
	appealedComment := seedActorComment(t, f.db, queueAppealAuthor, rootPost, "rnremovedonlycomment", communityQueuePostCreated)
	f.communityAppeal(t, community.DID, appealedComment, "bafycmtrnremovedonlycomment", adminreports.TargetTypeComment, appealNotificationAt)
	for _, recipient := range community.recipients() {
		require.Equal(t, unreadGroup(community.DID, 1), f.listed(t, recipient),
			"fixture: %s lists the group for the appeal", recipient)
	}

	applied, err := NewCommunityCommentRemovalRepository(f.db, fixtures.ModerationOutcomeGates(t)).RecordRemoval(context.Background(), moderation.CommunityCommentRemoval{
		RepositoryDID: community.DID, RecordKey: "rnremovedonlyremoval", RecordCID: "bafyreirnremovedonlyremoval",
		Rev: testkit.TID(), SubjectURI: appealedComment, SubjectCID: "bafycmtrnremovedonlycomment", Code: "spam",
	})
	require.NoError(t, err)
	require.Equal(t, moderation.CommunityCommentRemovalApplied, applied, "fixture: the community removes the comment")

	f.assertNothingListed(t, community.recipients(), "the only appeal is on a removed subject")
}
