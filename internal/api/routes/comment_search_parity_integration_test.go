//go:build integration

package routes_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"Coves/internal/api/routes"
	"Coves/internal/core/communities"
	"Coves/internal/core/communityFeeds"
	"Coves/internal/core/moderation"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	commentsAPI "Coves/internal/api/handlers/comments"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

// commentSearchParityFields are the label and moderation fields a search
// result must serve exactly as the endpoint that owns the item serves them.
// A field the response omits is nil.
func commentSearchParityFields(t *testing.T, item map[string]any) map[string]any {
	t.Helper()
	fields := map[string]any{"labels": nil, "moderation": item["moderation"], "viewer.moderation": nil, "viewer.communityModeration": nil}
	if record, ok := item["record"]; ok {
		fields["labels"] = moderationAcceptanceObject(t, record)["labels"]
	}
	if rawViewer, ok := item["viewer"]; ok {
		viewer := moderationAcceptanceObject(t, rawViewer)
		fields["viewer.moderation"] = viewer["moderation"]
		fields["viewer.communityModeration"] = viewer["communityModeration"]
	}
	return fields
}

// A searchComments result carries the same labels, moderation and viewer
// moderation actions as the endpoints that own its items: the root post as
// searchPosts serves it, the comment as comment.getComments serves it, for an
// instance admin and for a community moderator.
func TestCommentSearchLabelsAndModerationMatchOwningEndpoints(t *testing.T) {
	f := newContentLabelRouteFixture(t)
	ctx := t.Context()

	authorizer, roles := f.hostedRoleAuthorizer(t)
	const ownerDID = "did:plc:dddddddddddddddddddddddd" // the fixture community's owner
	moderatorName := testkit.UniqueIDWithPrefix(t, "csmod")
	moderatorDID := fixtures.DID(moderatorName)
	fixtures.User(t, f.db, moderatorName+".test", moderatorDID)
	for _, grant := range []struct{ subjectDID, role string }{
		{ownerDID, communities.RoleOwner},
		{moderatorDID, communities.RoleModerator},
	} {
		require.NoError(t, roles.UpsertCommunityRole(ctx, communities.CommunityRole{
			CommunityDID: f.communityDID, SubjectDID: grant.subjectDID, Role: grant.role,
			RecordKey: communities.RoleRecordKey(grant.subjectDID), RecordCID: "bafyreicommentsearchrole",
			RecordCreatedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
		}))
	}
	viewer := moderation.NewCommunityViewer(authorizer, roles, f.authority, postgres.NewActiveCommunityMarkReader(f.db))

	// The root post: an author self-label and its community's mark.
	postURI := f.insertPost("an axolotl post with labels")
	_, err := f.db.ExecContext(ctx,
		`UPDATE posts SET content_labels = '{"values":[{"val":"nsfw"}]}'::jsonb WHERE uri = $1`, postURI)
	require.NoError(t, err)
	f.markByCommunity(t, postURI, f.postCID)
	// The comment: an author self-label and its community's mark.
	const commentCID = "bafyreicommentsearchparitycomment"
	commentURI := moderationAcceptanceInsertComment(t, f.db, f.authorDID, postURI, f.postCID, postURI, f.postCID,
		commentCID, "an axolotl comment with labels")
	_, err = f.db.ExecContext(ctx,
		`UPDATE comments SET content_labels = '{"values":[{"val":"nsfw"}]}'::jsonb WHERE uri = $1`, commentURI)
	require.NoError(t, err)
	f.markByCommunity(t, commentURI, commentCID)

	mux := chi.NewRouter()
	restriction := postgres.WithAccountRestrictionAuthority(f.instanceDID)
	feedService := communityFeeds.NewCommunityFeedService(
		postgres.NewCommunityFeedRepository(f.db, "comment-search-parity-cursor-secret", restriction), f.communityService)
	routes.RegisterCommunityFeedRoutes(mux, feedService, nil, nil, f.optionalAuth, f.authority, f.instanceDID,
		routes.WithCommunityViewerModeration(viewer))
	thread := commentsAPI.NewGetCommentsHandler(commentsAPI.NewServiceAdapter(f.commentService), nil, f.authority, f.instanceDID).
		WithCommunityViewerModeration(viewer)
	mux.Handle("/xrpc/social.coves.community.comment.getComments",
		commentsAPI.OptionalAuthMiddleware(f.optionalAuth, thread.HandleGetComments))
	mountCommentSearch(f, mux, routes.WithCommunityViewerModeration(viewer))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	get := func(t *testing.T, target, token string) map[string]any {
		t.Helper()
		return moderationAcceptanceBody(t, moderationAcceptanceRequest(t, server.Client(), http.MethodGet, server.URL+target, token, nil))
	}
	searchCommentsTarget := "/xrpc/social.coves.feed.searchComments?" + url.Values{"q": {"axolotl"}}.Encode()
	searchPostsTarget := "/xrpc/social.coves.feed.searchPosts?" + url.Values{"q": {"axolotl"}}.Encode()
	threadTarget := "/xrpc/social.coves.community.comment.getComments?" + url.Values{"post": {postURI}, "sort": {"new"}}.Encode()

	for _, v := range []struct {
		name  string
		token string
		admin bool
	}{
		{name: "instance admin", token: f.adminToken, admin: true},
		{name: "community moderator", token: f.signIn(moderatorDID)},
	} {
		t.Run(v.name, func(t *testing.T) {
			wantPost := commentSearchParityFields(t, viewerModerationFeedPost(postURI)(t, get(t, searchPostsTarget, v.token)))
			wantComment := commentSearchParityFields(t, viewerModerationThreadComment(commentURI)(t, get(t, threadTarget, v.token)))
			// The owning endpoints serve every field this scene sets up, so
			// the parity below cannot pass on absent fields.
			for what, fields := range map[string]map[string]any{"post": wantPost, "comment": wantComment} {
				require.NotNilf(t, fields["labels"], "fixture: the %s's self-label is served", what)
				require.NotNilf(t, fields["moderation"], "fixture: the %s's community mark is served", what)
				require.NotNilf(t, fields["viewer.communityModeration"], "fixture: the %s's community actions are served to the %s", what, v.name)
				if v.admin {
					require.NotNilf(t, fields["viewer.moderation"], "fixture: the %s's instance actions are served to the admin", what)
				}
			}

			var result map[string]any
			for _, entry := range moderationAcceptanceArray(t, get(t, searchCommentsTarget, v.token)["comments"]) {
				candidate := moderationAcceptanceObject(t, entry)
				if moderationAcceptanceObject(t, candidate["comment"])["uri"] == commentURI {
					result = candidate
				}
			}
			require.NotNilf(t, result, "searchComments must find %s", commentURI)
			searchPost := moderationAcceptanceObject(t, result["post"])
			require.Equal(t, postURI, searchPost["uri"])
			searchComment := moderationAcceptanceObject(t, result["comment"])

			require.Equal(t, wantPost, commentSearchParityFields(t, searchPost),
				"the result's post must carry searchPosts' labels and moderation for this viewer")
			require.Equal(t, wantComment, commentSearchParityFields(t, searchComment),
				"the result's comment must carry comment.getComments' labels and moderation for this viewer")
		})
	}
}
