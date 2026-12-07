//go:build integration

package postgres

import (
	"context"
	"testing"

	"Coves/internal/core/adminreports"
	"Coves/internal/core/moderation"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

	// An active instance nsfw label on the comment.
	labelActionID := testkit.TID()
	_, err := f.db.ExecContext(ctx, `
		INSERT INTO moderation_actions
			(id, actor_did, authority_did, scope_kind, subject_uri, subject_collection,
			 subject_community_did, observed_cid, action, label_value, origin, created_at)
		VALUES ($1, 'did:plc:apcqadmin', $2, 'instance', $3, $4, $5, $6, 'label', 'nsfw', 'local', NOW())
	`, labelActionID, fixtures.InstanceDID(), commentURI, moderation.CommentCollection, community.DID, commentCID)
	require.NoError(t, err)
	_, err = f.db.ExecContext(ctx, `
		INSERT INTO moderation_decisions (authority_did, scope_kind, subject_uri, kind, value, active_action_id, active)
		VALUES ($1, 'instance', $2, 'label', 'nsfw', $3, true)
	`, fixtures.InstanceDID(), commentURI, labelActionID)
	require.NoError(t, err)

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
