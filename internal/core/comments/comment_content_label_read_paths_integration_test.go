//go:build integration

package comments_test

import (
	"strings"
	"testing"
	"time"

	"Coves/internal/core/comments"
	"Coves/internal/core/moderation"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every comment read path serves an instance nsfw label on a nested reply as
// moderation.contentLabels, serves a record self-label alone as no moderation,
// and keeps the removal placeholder unchanged for a labelled removed reply.
func TestCommentContentLabelReadPaths(t *testing.T) {
	db, commentService, moderationService, postURI, parent, authorDID := moderationThreadFixture(t)
	post, err := postgres.NewPostRepository(db).GetRawIndexedRow(t.Context(), postURI)
	require.NoError(t, err)
	now := time.Now()
	labelled := moderationThreadReply(t, db, authorDID, postURI, post.CID, parent, "instance labelled reply", now.Add(-3*time.Minute))
	selfLabelled := moderationThreadReply(t, db, authorDID, postURI, post.CID, parent, "self labelled reply", now.Add(-2*time.Minute))
	_, err = db.ExecContext(t.Context(), `UPDATE comments SET content_labels = '{"values":[{"val":"nsfw"}]}'::jsonb WHERE uri = $1`, selfLabelled)
	require.NoError(t, err)
	labelledRemoved := moderationThreadReply(t, db, authorDID, postURI, post.CID, parent, "labelled removed reply", now.Add(-time.Minute))
	communityRemoved := moderationThreadReply(t, db, authorDID, postURI, post.CID, parent, "labelled community removed reply", now.Add(-30*time.Second))
	admin := fixtures.DID(testkit.UniqueIDWithPrefix(t, "replylabeler"))

	// The community's removal, as the consumer records an inherited decision.
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO moderation_actions
		    (id, actor_did, authority_did, scope_kind, scope_community_did,
		     subject_uri, subject_collection, subject_community_did, subject_root_uri, observed_cid,
		     action, origin, created_at)
		VALUES ('label-read-community-remove', $1, $1, 'community', $1, $2, 'social.coves.community.comment', $1, $3, $4,
		        'apply-removal', 'inherited', NOW())
	`, post.CommunityDID, communityRemoved, postURI, moderatedCommentCID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO moderation_decisions
		    (authority_did, scope_kind, scope_community_did, subject_uri, kind, value, active_action_id, active)
		VALUES ($1, 'community', $1, $2, 'removal', NULL, 'label-read-community-remove', TRUE)
	`, post.CommunityDID, communityRemoved)
	require.NoError(t, err)

	removed, err := moderationService.RemoveContent(t.Context(), admin, moderation.RemoveContentRequest{
		Subject: moderation.StrongRef{URI: labelledRemoved, CID: moderatedCommentCID}, ExpectedVersion: "v0",
		IdempotencyKey: "remove-labelled-reply", Reason: moderationTestReason,
	})
	require.NoError(t, err)
	require.Equal(t, moderation.OutcomeApplied, removed.Outcome)
	for _, label := range []struct {
		uri, version, key string
	}{
		{labelled, "v0", "label-reply"},
		{labelledRemoved, "v1", "label-removed-reply"},
		{communityRemoved, "v0", "label-community-removed-reply"},
	} {
		result, err := moderationService.LabelContent(t.Context(), admin, moderation.LabelContentRequest{
			Subject: moderation.StrongRef{URI: label.uri, CID: moderatedCommentCID}, LabelValue: moderation.LabelNSFW,
			ExpectedVersion: label.version, IdempotencyKey: label.key,
		})
		// Non-fatal so every read-path row still reports what it serves.
		if assert.NoError(t, err, "labelContent on comment %s", label.uri) {
			assert.Equal(t, moderation.OutcomeApplied, result.Outcome)
		}
	}

	otherName := testkit.UniqueIDWithPrefix(t, "labelviewer")
	otherViewer := fixtures.DID(otherName)
	fixtures.User(t, db, otherName+".test", otherViewer)
	parentRkey := parent.URI[strings.LastIndex(parent.URI, "/")+1:]
	nestedViews := func(t *testing.T, request *comments.GetCommentsRequest) map[string]*comments.CommentView {
		t.Helper()
		response, err := commentService.GetComments(t.Context(), request)
		require.NoError(t, err)
		node := moderationThreadComment(t, response, parent.URI)
		views := make(map[string]*comments.CommentView)
		for _, reply := range node.Replies {
			views[reply.Comment.URI] = reply.Comment
		}
		return views
	}
	actorViews := func(t *testing.T, viewer *string) map[string]*comments.CommentView {
		t.Helper()
		response, err := commentService.GetActorComments(t.Context(), &comments.GetActorCommentsRequest{
			ActorDID: authorDID, Limit: 50, ViewerDID: viewer,
		})
		require.NoError(t, err)
		views := make(map[string]*comments.CommentView)
		for _, view := range response.Comments {
			views[view.URI] = view
		}
		return views
	}

	instanceNSFW := &comments.ModerationView{State: "clear", ContentLabels: []comments.ContentLabelView{{
		Value: "nsfw", Sources: []comments.ModerationSourceView{{AuthorityDID: fixtures.InstanceDID(), Scope: comments.ModerationScopeView{Kind: "instance"}}},
	}}}
	for _, row := range []struct {
		name          string
		read          func(t *testing.T) map[string]*comments.CommentView
		servesRemoved bool
		// servesCommunityRemoved: the author's own listing keeps a
		// community-removed comment with its body, so it keeps its label too.
		servesCommunityRemoved bool
	}{
		{name: "thread on the root post", servesRemoved: true, read: func(t *testing.T) map[string]*comments.CommentView {
			return nestedViews(t, &comments.GetCommentsRequest{PostURI: postURI, Sort: "new", Depth: 2, Limit: 10})
		}},
		{name: "subtree under the parent comment", servesRemoved: true, read: func(t *testing.T) map[string]*comments.CommentView {
			return nestedViews(t, &comments.GetCommentsRequest{PostURI: postURI, ParentRkey: parentRkey, Sort: "new", Depth: 1, Limit: 10})
		}},
		{name: "views by URI", servesRemoved: true, read: func(t *testing.T) map[string]*comments.CommentView {
			views, _, err := commentService.GetCommentViewsByURIs(t.Context(), []string{labelled, selfLabelled, labelledRemoved}, "")
			require.NoError(t, err)
			return views
		}},
		{name: "actor comments anonymous", read: func(t *testing.T) map[string]*comments.CommentView {
			return actorViews(t, nil)
		}},
		{name: "actor comments as a different viewer", read: func(t *testing.T) map[string]*comments.CommentView {
			return actorViews(t, &otherViewer)
		}},
		{name: "actor comments as the author", servesCommunityRemoved: true, read: func(t *testing.T) map[string]*comments.CommentView {
			return actorViews(t, &authorDID)
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			views := row.read(t)
			require.Contains(t, views, selfLabelled)
			assert.Nil(t, views[selfLabelled].Moderation, "a record self-label alone is not an instance decision")
			require.Contains(t, views, labelled)
			assert.Equal(t, instanceNSFW, views[labelled].Moderation)
			if row.servesCommunityRemoved {
				require.Contains(t, views, communityRemoved)
				assert.Equal(t, &comments.ModerationView{
					State: "removed",
					Sources: []comments.ModerationSourceView{{
						AuthorityDID: post.CommunityDID,
						Scope:        comments.ModerationScopeView{Kind: "community", CommunityDID: post.CommunityDID},
					}},
					ContentLabels: instanceNSFW.ContentLabels,
				}, views[communityRemoved].Moderation)
			}
			if !row.servesRemoved {
				assert.NotContains(t, views, labelledRemoved)
				return
			}
			require.Contains(t, views, labelledRemoved)
			removedView := views[labelledRemoved]
			require.NotNil(t, removedView.Moderation)
			assert.Equal(t, "removed", removedView.Moderation.State)
			assert.Empty(t, removedView.Moderation.ContentLabels)
			assert.Nil(t, removedView.Record)
		})
	}
}
