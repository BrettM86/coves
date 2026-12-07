//go:build integration

package postgres

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"Coves/internal/core/adminreports"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A community appeal in the community's report queue: an author contesting
// the community's nsfw mark is its own `appeal` entry, listed beside the
// subject's report group and paged with it. It is not a community report:
// dismissing or removing never resolves it. It is hidden, but stays open,
// while the community has removed the subject. An instance appeal is never
// listed.

const (
	queueAppealAuthor = "did:plc:rqappealauthor"
	queueAppealReason = "the image is a painting"
)

// queueAppealPost seeds an accepted post by queueAppealAuthor in communityDID
// and returns its URI and indexed CID.
func queueAppealPost(t *testing.T, f communityQueueFixture, communityDID, rkey string) (string, string) {
	t.Helper()
	return queueAppealPostBy(t, f, communityDID, queueAppealAuthor, rkey)
}

// queueAppealPostBy is queueAppealPost by authorDID.
func queueAppealPostBy(t *testing.T, f communityQueueFixture, communityDID, authorDID, rkey string) (string, string) {
	t.Helper()
	uri := seedVisibilityPost(t, f.db, communityDID, authorDID, rkey, "post "+rkey, communityQueuePostCreated)
	seedVisibilityAdmission(t, f.db, communityDID, uri, posts.AdmissionStatusAccepted, "", "")
	return uri, "bafypostv2" + rkey
}

// communityAppeal marks the subject nsfw in communityDID through the content
// label repository, files its author's community appeal through the admin
// report repository and backdates the appeal to at. The repository finds the
// appealed mark itself: the report names no community and no action.
func (f communityQueueFixture) communityAppeal(t *testing.T, communityDID, subjectURI, subjectCID string, targetType adminreports.TargetType, at time.Time) *adminreports.Report {
	t.Helper()
	return f.communityAppealBy(t, queueAppealAuthor, communityDID, subjectURI, subjectCID, targetType, at)
}

// communityAppealBy is communityAppeal filed by appellantDID, the subject's
// author.
func (f communityQueueFixture) communityAppealBy(t *testing.T, appellantDID, communityDID, subjectURI, subjectCID string, targetType adminreports.TargetType, at time.Time) *adminreports.Report {
	t.Helper()
	appeal, err := f.fileCommunityAppeal(t, appellantDID, communityDID, subjectURI, subjectCID, targetType)
	require.NoError(t, err)
	require.NotZero(t, appeal.ID, "fixture: the community appeal is stored")
	adminReportBackdate(t, f.db, appeal.ID, at)
	return appeal
}

// fileCommunityAppeal marks the subject nsfw in communityDID and files
// appellantDID's community appeal of it through the admin report repository,
// returning the appeal and CreateCommunityAppeal's error.
func (f communityQueueFixture) fileCommunityAppeal(t *testing.T, appellantDID, communityDID, subjectURI, subjectCID string, targetType adminreports.TargetType) (*adminreports.Report, error) {
	t.Helper()
	cclErasureMark(t, f.db, communityDID, subjectURI, subjectCID)
	repo, ok := f.reports.(adminreports.CommunityAppealRepository)
	require.True(t, ok, "the admin report repository is the community appeal repository")
	cid := subjectCID
	appeal := &adminreports.Report{
		ReporterDID: appellantDID, TargetURI: subjectURI, TargetType: targetType,
		Reason: adminreports.ReasonAppeal, Explanation: queueAppealReason, Status: adminreports.StatusOpen,
		SubjectCID: &cid,
	}
	return appeal, repo.CreateCommunityAppeal(context.Background(), appeal)
}

// appealEntry is the queue entry of an open community appeal filed at at.
func appealEntry(appealID int64, subjectURI string, subjectType adminreports.TargetType, at time.Time) adminreports.CommunityQueueEntry {
	return adminreports.CommunityQueueEntry{
		EntryType: adminreports.CommunityQueueEntryAppeal,
		Appeal: &adminreports.CommunityQueueAppeal{
			AppealID: appealID, AppellantDID: queueAppealAuthor, Reason: queueAppealReason, CreatedAt: at,
		},
		SubjectURI:      subjectURI,
		SubjectType:     subjectType,
		Reasons:         []adminreports.Reason{},
		ReportCount:     0,
		FirstReportedAt: at,
		LastReportedAt:  at,
	}
}

// queuePosition names a queue entry by its type and subject.
func queuePosition(entry adminreports.CommunityQueueEntry) string {
	return string(entry.EntryType) + " " + entry.SubjectURI
}

// B5: an open community appeal and open reports on one post are two entries:
// the report group as before, and the appeal with its appellant and reason.
// An instance appeal of the same post is not listed.
func TestCommunityReportQueue_AppealIsItsOwnEntry(t *testing.T) {
	t.Parallel()
	f := newReportNotificationFixture(t)
	communityDID := hostedCommunity(t, f.db, "rqappeal")
	postURI, postCID := queueAppealPost(t, f.communityQueueFixture, communityDID, "rqappealed")

	f.report(t, "did:plc:rqreporter1", postURI, adminreports.TargetTypePost, adminreports.ReasonSpam, time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC))
	f.report(t, "did:plc:rqreporter2", postURI, adminreports.TargetTypePost, adminreports.ReasonHarassment, time.Date(2026, 11, 3, 9, 10, 0, 0, time.UTC))
	appeal := f.communityAppeal(t, communityDID, postURI, postCID, adminreports.TargetTypePost, time.Date(2026, 11, 3, 9, 20, 0, 0, time.UTC))

	instanceLabel := seedInstanceNSFWLabel(t, f.db, postURI, moderation.PostV2Collection, communityDID, postCID)
	cid := postCID
	instanceAppeal := &adminreports.Report{
		ReporterDID: queueAppealAuthor, TargetURI: postURI, TargetType: adminreports.TargetTypePost,
		Reason: adminreports.ReasonAppeal, Explanation: "the instance label is wrong", Status: adminreports.StatusOpen,
		SubjectCID: &cid, AppealedActionID: &instanceLabel,
	}
	require.NoError(t, f.reports.CreateAppeal(context.Background(), instanceAppeal), "fixture: the instance appeal is stored")
	adminReportBackdate(t, f.db, instanceAppeal.ID, time.Date(2026, 11, 3, 9, 30, 0, 0, time.UTC))

	assert.Equal(t, []adminreports.CommunityQueueEntry{
		appealEntry(appeal.ID, postURI, adminreports.TargetTypePost, time.Date(2026, 11, 3, 9, 20, 0, 0, time.UTC)),
		{
			EntryType:       adminreports.CommunityQueueEntryReport,
			SubjectURI:      postURI,
			SubjectType:     adminreports.TargetTypePost,
			Reasons:         []adminreports.Reason{adminreports.ReasonHarassment, adminreports.ReasonSpam},
			ReportCount:     2,
			FirstReportedAt: time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC),
			LastReportedAt:  time.Date(2026, 11, 3, 9, 10, 0, 0, time.UTC),
		},
	}, f.list(t, communityDID),
		"the community appeal is an entry of its own, newest first; the report group is unchanged and the "+
			"instance appeal is not listed")
}

// B5 (plan review r1 #2): paging one entry at a time across both entry types
// neither repeats nor skips. Entries run newest first, then by subject URI,
// then appeal before report, so an appeal and a report group on one post at
// the same instant page as appeal, then report. A cursor from before appeal
// entries existed (no entry type) is a report position.
func TestCommunityReportQueue_PagesAcrossAppealsAndReports(t *testing.T) {
	t.Parallel()
	f := newCommunityQueueFixture(t)
	ctx := context.Background()
	communityDID := hostedCommunity(t, f.db, "rqappealpage")
	tiedURI, tiedCID := queueAppealPost(t, f, communityDID, "rqappealpage1tied")
	newestURI, newestCID := queueAppealPost(t, f, communityDID, "rqappealpage2newest")
	oldestURI, _ := queueAppealPost(t, f, communityDID, "rqappealpage3oldest")
	tie := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)

	f.report(t, "did:plc:rqreporter1", oldestURI, adminreports.TargetTypePost, adminreports.ReasonSpam, time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC))
	f.report(t, "did:plc:rqreporter2", tiedURI, adminreports.TargetTypePost, adminreports.ReasonSpam, tie)
	f.communityAppeal(t, communityDID, tiedURI, tiedCID, adminreports.TargetTypePost, tie)
	f.communityAppeal(t, communityDID, newestURI, newestCID, adminreports.TargetTypePost, time.Date(2026, 11, 3, 11, 0, 0, 0, time.UTC))

	var traversed []string
	var cursors []string
	cursor := ""
	for page := 0; page < 6; page++ {
		result, err := f.queue.ListCommunityQueue(ctx, communityDID, 1, cursor)
		require.NoError(t, err)
		for _, entry := range result.Entries {
			traversed = append(traversed, queuePosition(entry))
		}
		cursor = result.Cursor
		cursors = append(cursors, cursor)
		if cursor == "" {
			break
		}
	}

	assert.Equal(t, []string{
		"appeal " + newestURI,
		"appeal " + tiedURI,
		"report " + tiedURI,
		"report " + oldestURI,
	}, traversed, "one entry per page, newest first, the tied appeal before the tied report group, none repeated or skipped")
	assert.Len(t, cursors, 4, "four pages")
	assert.Empty(t, cursor, "the traversal ends on an empty cursor")

	t.Run("a cursor without an entry type is a report position", func(t *testing.T) {
		legacy := base64.RawURLEncoding.EncodeToString([]byte(`{"t":"2026-11-03T10:00:00Z","u":"` + tiedURI + `"}`))
		result, err := f.queue.ListCommunityQueue(ctx, communityDID, 50, legacy)
		require.NoError(t, err)
		positions := make([]string, 0, len(result.Entries))
		for _, entry := range result.Entries {
			positions = append(positions, queuePosition(entry))
		}
		assert.Equal(t, []string{"report " + oldestURI}, positions,
			"after the tied report group come only older entries; the tied appeal sorts before it")
		assert.Empty(t, result.Cursor)
	})
}

// B5: an appeal is not a community report. Dismissing the subject's reports
// and the community's removal of the subject resolve the reports and leave
// the appeal open; while the subject is removed the appeal is not listed.
func TestCommunityReportQueue_DismissAndRemovalLeaveTheAppealOpen(t *testing.T) {
	t.Parallel()
	f := newCommunityQueueFixture(t)
	ctx := context.Background()
	communityDID := hostedCommunity(t, f.db, "rqappealkeep")
	rootURI := seedVisibilityPost(t, f.db, communityDID, "did:plc:rqauthor", "rqappealkeeproot", "root", communityQueuePostCreated)
	commentURI := seedActorComment(t, f.db, queueAppealAuthor, rootURI, "rqappealkeepcomment", communityQueuePostCreated)
	const commentCID = "bafycmtrqappealkeepcomment"

	spam := f.report(t, "did:plc:rqreporter1", commentURI, adminreports.TargetTypeComment, adminreports.ReasonSpam, time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC))
	appealedAt := time.Date(2026, 11, 3, 9, 10, 0, 0, time.UTC)
	appeal := f.communityAppeal(t, communityDID, commentURI, commentCID, adminreports.TargetTypeComment, appealedAt)

	dismissed, err := f.queue.DismissCommunitySubject(ctx, adminreports.DismissCommunitySubjectRequest{
		CommunityDID: communityDID, SubjectURI: commentURI, ModeratorDID: communityQueueModerator, IdempotencyKey: "rqappealkeep",
	})
	require.NoError(t, err)
	assert.Equal(t, adminreports.DismissResult{DismissedCount: 1}, dismissed, "the dismissal reaches the spam report only")
	assert.Equal(t, "dismissed", readCommunityQueueReportState(t, f.db, spam.ID).Status)
	assert.Equal(t, communityQueueReportState{Status: "open"}, readCommunityQueueReportState(t, f.db, appeal.ID),
		"the dismissal leaves the appeal open")
	assert.Equal(t, []adminreports.CommunityQueueEntry{
		appealEntry(appeal.ID, commentURI, adminreports.TargetTypeComment, appealedAt),
	}, f.list(t, communityDID), "the appeal is still listed after the reports are dismissed")

	harassment := f.report(t, "did:plc:rqreporter2", commentURI, adminreports.TargetTypeComment, adminreports.ReasonHarassment, time.Date(2026, 11, 3, 9, 20, 0, 0, time.UTC))
	applied, err := NewCommunityCommentRemovalRepository(f.db, fixtures.ModerationOutcomeGates(t)).RecordRemoval(ctx, moderation.CommunityCommentRemoval{
		RepositoryDID: communityDID, RecordKey: "rqappealkeepremoval", RecordCID: "bafyreirqappealkeepremoval",
		Rev: testkit.TID(), SubjectURI: commentURI, SubjectCID: commentCID, Code: "spam",
	})
	require.NoError(t, err)
	require.Equal(t, moderation.CommunityCommentRemovalApplied, applied, "fixture: the community removes the comment")

	assert.Equal(t, "resolved", readCommunityQueueReportState(t, f.db, harassment.ID).Status,
		"fixture: the removal resolves the community's report")
	assert.Equal(t, communityQueueReportState{Status: "open"}, readCommunityQueueReportState(t, f.db, appeal.ID),
		"the removal leaves the appeal open")
	assert.Empty(t, f.list(t, communityDID), "while the community has removed the comment its appeal is not listed")
}
