//go:build integration

package comments_test

import (
	"context"
	"testing"

	"Coves/internal/core/classification"
	"Coves/internal/core/comments"
	"Coves/tests/fixtures"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storedCommentResult is the persisted result the labeler reads for every
// job: the comment's stored result at its indexed CID.
type storedCommentResult struct {
	ref classification.StoredResultRef
}

func (r storedCommentResult) StoredResultForJob(context.Context, int64) (classification.StoredResultRef, error) {
	return r.ref, nil
}

// A comment labelled automatically through the moderation auto-labeler is
// served with the instance's nsfw content label (I4).
func TestCommentAutomaticLabelIsServed(t *testing.T) {
	_, commentService, moderationService, _, comment, _ := moderationThreadFixture(t)
	labeler := classification.NewModerationAutoLabeler(
		storedCommentResult{ref: classification.StoredResultRef{ID: 7101, SubjectCID: moderatedCommentCID}}, moderationService)
	require.NotNil(t, labeler, "the moderation auto-labeler is built")

	outcome, err := labeler.AutoLabel(t.Context(), classification.AutoLabelCandidate{
		JobID: 7001, SubjectURI: comment.URI, SubjectCID: moderatedCommentCID, SubjectKind: classification.SubjectKindComment,
		ModelID: "@cf/cloudflare/clef", PolicyVersion: "v1",
	})
	require.NoError(t, err)
	require.Equal(t, classification.AutoLabelApplied, outcome)

	views, _, err := commentService.GetCommentViewsByURIs(t.Context(), []string{comment.URI}, "")
	require.NoError(t, err)
	require.Contains(t, views, comment.URI)
	assert.Equal(t, &comments.ModerationView{State: "clear", ContentLabels: []comments.ContentLabelView{{
		Value: "nsfw", Sources: []comments.ModerationSourceView{{AuthorityDID: fixtures.InstanceDID(), Scope: comments.ModerationScopeView{Kind: "instance"}}},
	}}}, views[comment.URI].Moderation)
}
