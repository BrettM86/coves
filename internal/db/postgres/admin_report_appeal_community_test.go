//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/adminreports"
	"Coves/internal/core/moderation"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedInstanceNSFWLabel stores an active instance nsfw label on the subject,
// in the subject's community communityDID at cid, and returns its action ID.
func seedInstanceNSFWLabel(t *testing.T, db *sql.DB, subjectURI, collection, communityDID, cid string) string {
	t.Helper()
	ctx := context.Background()
	labelActionID := testkit.TID()
	_, err := db.ExecContext(ctx, `
		INSERT INTO moderation_actions
			(id, actor_did, authority_did, scope_kind, subject_uri, subject_collection,
			 subject_community_did, observed_cid, action, label_value, origin, created_at)
		VALUES ($1, 'did:plc:apcqadmin', $2, 'instance', $3, $4, $5, $6, 'label', 'nsfw', 'local', NOW())
	`, labelActionID, fixtures.InstanceDID(), subjectURI, collection, communityDID, cid)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO moderation_decisions (authority_did, scope_kind, subject_uri, kind, value, active_action_id, active)
		VALUES ($1, 'instance', $2, 'label', 'nsfw', $3, true)
	`, fixtures.InstanceDID(), subjectURI, labelActionID)
	require.NoError(t, err)
	return labelActionID
}

// B11: an appeal is between the author and the instance admins. It never
// reaches a hosted community's moderator queue or its report notifications,
// and the community removing the comment does not resolve it.
func TestAdminReportAppeal_StaysOutOfTheCommunityQueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newReportNotificationFixture(t)
	community := f.rosteredCommunity(t, hostedCommunity, "apcq", 1)
	rootURI := seedVisibilityPost(t, f.db, community.DID, "did:plc:apcqauthor", "apcqroot", "root", communityQueuePostCreated)
	const commenterDID = "did:plc:apcqcommenter"
	commentURI := seedActorComment(t, f.db, commenterDID, rootURI, "apcqcomment", communityQueuePostCreated)
	const commentCID = "bafycmtapcqcomment"

	labelActionID := seedInstanceNSFWLabel(t, f.db, commentURI, moderation.CommentCollection, community.DID, commentCID)

	cid := commentCID
	appeal := &adminreports.Report{
		ReporterDID: commenterDID, TargetURI: commentURI, TargetType: adminreports.TargetTypeComment,
		Reason: adminreports.ReasonAppeal, Explanation: "the image is a painting", Status: adminreports.StatusOpen,
		SubjectCID: &cid, AppealedActionID: &labelActionID,
	}
	require.NoError(t, f.reports.CreateAppeal(ctx, appeal))
	require.NotZero(t, appeal.ID, "the appeal is stored")

	assert.Empty(t, f.list(t, community.DID), "the moderators' queue does not list the appeal")
	assert.Equal(t, 0, communityReportRows(t, f.db), "the appeal notifies no community moderator")
	f.assertNothingListed(t, community.recipients(), "an appeal is not a community report")

	// Contrast: a spam report on the same comment is in the queue.
	spam := f.report(t, "did:plc:apcqreporter", commentURI, adminreports.TargetTypeComment, adminreports.ReasonSpam, reportNotificationAt)
	require.Equal(t, []string{commentURI}, communityQueueSubjects(f.list(t, community.DID)),
		"fixture: the comment is in the community's queue")

	applied, err := NewCommunityCommentRemovalRepository(f.db, fixtures.ModerationOutcomeGates(t)).RecordRemoval(ctx, moderation.CommunityCommentRemoval{
		RepositoryDID: community.DID, RecordKey: "apcqremoval", RecordCID: "bafyreiapcqremoval",
		Rev: testkit.TID(), SubjectURI: commentURI, SubjectCID: commentCID, Code: "spam",
	})
	require.NoError(t, err)
	require.Equal(t, moderation.CommunityCommentRemovalApplied, applied, "fixture: the community removes the comment")

	assert.Equal(t, "resolved", readCommunityQueueReportState(t, f.db, spam.ID).Status,
		"fixture: the community removal resolves the community's report")
	assert.Equal(t, "open", readCommunityQueueReportState(t, f.db, appeal.ID).Status,
		"the community removal leaves the appeal open for the instance admins")
}

// Review r1 (a): denying a community appeal takes the erasure gate on the
// moderator. A moderator erased before the deny is refused as forbidden and
// the appeal stays open with no resolver, so the erased DID is never written
// back into resolved_by after account erasure cleared it.
func TestDenyOpenCommunityAppeal_RefusesAnErasedModerator(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCommunityQueueFixture(t)
	communityDID := hostedCommunity(t, f.db, "denyerased")
	postURI, postCID := queueAppealPost(t, f, communityDID, "denyerasedpost")
	appeal := f.communityAppeal(t, communityDID, postURI, postCID, adminreports.TargetTypePost, communityQueuePostCreated)

	const moderatorDID = "did:plc:denyerasedmoderator"
	_, err := f.db.ExecContext(ctx, `INSERT INTO deleted_accounts (did) VALUES ($1)`, moderatorDID)
	require.NoError(t, err, "fixture: the moderator's account is erased")

	repo, ok := f.reports.(adminreports.CommunityAppealDenialRepository)
	require.True(t, ok, "the admin report repository is the community appeal denial repository")
	denied, err := repo.DenyOpenCommunityAppeal(ctx, appeal.ID, moderatorDID, "deny-erased", time.Now())
	require.ErrorIs(t, err, adminreports.ErrCommunityQueueForbidden, "an erased moderator is refused")
	assert.False(t, denied)

	var status string
	var resolvedBy sql.NullString
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT status, resolved_by FROM admin_reports WHERE id = $1`, appeal.ID).Scan(&status, &resolvedBy))
	assert.Equal(t, "open", status, "the appeal stays open")
	assert.False(t, resolvedBy.Valid, "resolved_by stays NULL")
}
