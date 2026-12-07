//go:build integration

package routes_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"Coves/internal/api/handlers/actor"
	"Coves/internal/api/handlers/post"
	"Coves/internal/api/routes"
	"Coves/internal/core/comments"
	"Coves/internal/core/communities"
	"Coves/internal/core/feedgen"
	"Coves/internal/core/moderation"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/fixtures/accountbanfixture"
	"Coves/tests/testkit"

	commentsAPI "Coves/internal/api/handlers/comments"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

// The community moderation actions a viewer may take, served over the real
// role authorizer and role index: the hosting query, the indexed roster and
// the in-force instance account ban decide them.
func TestCommunityViewerModerationReadsOverTheRealAuthorizer(t *testing.T) {
	f := newContentLabelRouteFixture(t)
	ctx := t.Context()
	db := f.db

	// The fixture community becomes hosted; the reader is built exactly as
	// cmd/server wiring.go builds it.
	authorizer, roles := f.hostedRoleAuthorizer(t)
	hosted := postgres.NewHostedCommunityQuery(db)

	// A community this instance indexes but does not host.
	const unhostedDID = "did:plc:uuuuuuuuuuuuuuuuuuuuuuuu"
	unhostedName := testkit.UniqueIDWithPrefix(t, "unhosted")
	_, err := db.ExecContext(ctx, `
		INSERT INTO communities (did, name, owner_did, created_by_did, hosted_by_did, handle, created_at)
		VALUES ($1, $2, $1, $1, $3, $4, NOW())
	`, unhostedDID, unhostedName, f.instanceDID, unhostedName+".coves.social")
	require.NoError(t, err)
	isHosted, err := hosted.IsHostedCommunity(ctx, unhostedDID)
	require.NoError(t, err)
	require.False(t, isHosted, "fixture: the second community must not be hosted")

	const ownerDID = "did:plc:dddddddddddddddddddddddd" // the fixture community's owner
	user := func(prefix string) string {
		name := testkit.UniqueIDWithPrefix(t, prefix)
		did := fixtures.DID(name)
		fixtures.User(t, db, name+".test", did)
		return did
	}
	moderatorDID := user("cvmod")
	bannedModeratorDID := user("cvbannedmod")
	moderatorAuthorDID := user("cvmodauthor")

	grant := func(communityDID, subjectDID, role string) {
		t.Helper()
		require.NoError(t, roles.UpsertCommunityRole(ctx, communities.CommunityRole{
			CommunityDID: communityDID, SubjectDID: subjectDID, Role: role,
			RecordKey: communities.RoleRecordKey(subjectDID), RecordCID: "bafyreicommunityviewerrole",
			RecordCreatedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
		}))
	}
	grant(f.communityDID, ownerDID, communities.RoleOwner)
	for _, did := range []string{moderatorDID, bannedModeratorDID, moderatorAuthorDID} {
		grant(f.communityDID, did, communities.RoleModerator)
	}
	grant(unhostedDID, unhostedDID, communities.RoleOwner)
	grant(unhostedDID, moderatorDID, communities.RoleModerator)
	grant(unhostedDID, bannedModeratorDID, communities.RoleModerator)

	accountbanfixture.New(db).Ban(t, bannedModeratorDID, nil)

	viewer := moderation.NewCommunityViewer(authorizer, roles, f.authority, postgres.NewActiveCommunityMarkReader(db))
	mux := chi.NewRouter()
	getPost := post.NewGetHandler(f.postService, nil, nil).WithViewerModeration(f.authority, f.instanceDID).
		WithCommunityViewerModeration(viewer)
	mux.With(f.optionalAuth.OptionalAuth).Get("/xrpc/social.coves.community.post.get", getPost.HandleGet)
	// communityFeed.getCommunity is a getFeed alias; sort new is the
	// production new generator over the real post hydrator.
	restriction := postgres.WithAccountRestrictionAuthority(f.instanceDID)
	feedRegistry := feedgen.NewRegistry(f.instanceDID, feedgen.NewBuiltin(postgres.NewNewGenerator(db, restriction)))
	feedService := feedgen.NewService(feedRegistry, postgres.NewPostHydrator(db, restriction),
		postgres.NewCursorSigner("community-viewer-moderation-cursor-secret"))
	routes.RegisterFeedRoutes(mux, feedService, feedRegistry, f.communityService, nil, nil, f.optionalAuth, f.authority, f.instanceDID,
		routes.WithCommunityViewerModeration(viewer))
	actorComments := actor.NewGetCommentsHandler(f.commentService, f.userService, nil).WithViewerModeration(f.authority, f.instanceDID).
		WithCommunityViewerModeration(viewer)
	mux.With(f.optionalAuth.OptionalAuth).Get("/xrpc/social.coves.actor.getComments", actorComments.HandleGetComments)
	thread := commentsAPI.NewGetCommentsHandler(commentsAPI.NewServiceAdapter(f.commentService), nil, f.authority, f.instanceDID).
		WithCommunityViewerModeration(viewer)
	mux.Handle("/xrpc/social.coves.community.comment.getComments",
		commentsAPI.OptionalAuthMiddleware(f.optionalAuth, thread.HandleGetComments))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	// Posts in the hosted community.
	livePost := f.insertPost("community viewer live post")
	moderatorPost := f.insertPostBy(moderatorAuthorDID, "community viewer post by a moderator")
	instanceRemovedPost := f.insertPost("community viewer instance-removed post")
	doublyRemovedPost := f.insertPost("community viewer post removed by instance and community")
	// removeByInstance removes a post or comment through the admin route at
	// its current instance version.
	removeByInstance := func(uri, cid string) {
		t.Helper()
		removed := moderationAcceptanceBody(t, f.post(t, moderationRouteRemovePath, f.adminToken, map[string]any{
			"subject": map[string]string{"uri": uri, "cid": cid}, "expectedVersion": f.instanceVersion(t, uri),
			"idempotencyKey": testkit.UniqueIDWithPrefix(t, "remove"), "reason": "social.coves.moderation.defs#reasonSpam",
		}))
		require.Equal(t, "applied", removed["outcome"])
	}
	removePostByCommunity := func(uri string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `
			UPDATE community_post_admissions SET status = 'removed', decision_code = 'communityRule', decision_at = NOW(), updated_at = NOW()
			WHERE community_did = $1 AND post_uri = $2
		`, f.communityDID, uri)
		require.NoError(t, err)
	}
	for _, uri := range []string{instanceRemovedPost, doublyRemovedPost} {
		removeByInstance(uri, f.postCID)
	}
	removePostByCommunity(doublyRemovedPost)
	// Posts the community marked nsfw, indexed through the real content label
	// store: one its community then removed, one the instance then removed,
	// and one whose mark was retracted (an inactive decision row).
	markedCommunityRemovedPost := f.insertPost("community viewer marked post its community removed")
	f.markByCommunity(t, markedCommunityRemovedPost, f.postCID)
	removePostByCommunity(markedCommunityRemovedPost)
	markedInstanceRemovedPost := f.insertPost("community viewer marked post the instance removed")
	f.markByCommunity(t, markedInstanceRemovedPost, f.postCID)
	removeByInstance(markedInstanceRemovedPost, f.postCID)
	retractedMarkPost := f.insertPost("community viewer post whose mark was retracted")
	f.retractCommunityMark(t, f.markByCommunity(t, retractedMarkPost, f.postCID))
	require.Zero(t, f.activeCommunityMarks(t, retractedMarkPost), "fixture: the retracted mark is inactive")
	// A live post the community marked, and a live post an instance admin
	// labeled nsfw through the admin route, on the same feed page: an
	// instance label is neither a community mark nor an instance removal.
	markedLivePost := f.insertPost("community viewer live post its community marked")
	f.markByCommunity(t, markedLivePost, f.postCID)
	instanceLabeledPost := f.insertPost("community viewer live post an instance admin labeled")
	f.label(t, instanceLabeledPost, f.instanceVersion(t, instanceLabeledPost), "")
	// A post in the community this instance does not host.
	unhostedPost := f.insertPostIn(unhostedDID, f.authorDID, "community viewer post in an unhosted community")

	// Comments on a thread in the hosted community.
	const topCID = "bafyreicommunityviewertopcomment"
	const removedCID = "bafyreicommunityviewerremovedcomment"
	topComment := moderationAcceptanceInsertComment(t, db, f.authorDID, livePost, f.postCID, livePost, f.postCID,
		topCID, "live top-level comment")
	reply := moderationAcceptanceInsertComment(t, db, f.authorDID, livePost, f.postCID, topComment, topCID,
		"bafyreicommunityviewerreply", "live nested reply")
	removedComment := moderationAcceptanceInsertComment(t, db, f.authorDID, livePost, f.postCID, livePost, f.postCID,
		removedCID, "top-level comment the community removes")
	_, err = db.ExecContext(ctx, `UPDATE comments SET reply_count = 1 WHERE uri = $1`, topComment)
	require.NoError(t, err)
	// removeCommentByCommunity stores a community removal of the comment, as
	// the community comment removal consumer stores it.
	removeCommentByCommunity := func(actionID, uri, cid string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `
			INSERT INTO moderation_actions
			    (id, actor_did, authority_did, scope_kind, scope_community_did,
			     subject_uri, subject_collection, subject_community_did, subject_root_uri, observed_cid,
			     action, origin, created_at)
			VALUES ($6, $1, $1, 'community', $1, $2, $3, $1, $4, $5,
			        'apply-removal', 'inherited', NOW())
		`, f.communityDID, uri, moderation.CommentCollection, livePost, cid, actionID)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `
			INSERT INTO moderation_decisions
			    (authority_did, scope_kind, scope_community_did, subject_uri, kind, value, active_action_id, active)
			VALUES ($1, 'community', $1, $2, 'removal', NULL, $3, TRUE)
		`, f.communityDID, uri, actionID)
		require.NoError(t, err)
	}
	removeCommentByCommunity("community-viewer-comment-removal", removedComment, removedCID)
	topLevelComment := func(cid, content string) string {
		t.Helper()
		return moderationAcceptanceInsertComment(t, db, f.authorDID, livePost, f.postCID, livePost, f.postCID, cid, content)
	}
	deleteByAuthor := func(uri string) {
		t.Helper()
		require.NoError(t, postgres.NewCommentRepository(db).SoftDeleteWithReason(ctx, uri, comments.DeletionReasonAuthor, f.authorDID))
	}
	// Comments the community marked nsfw, then left live, removed itself, saw
	// removed by the instance, or saw deleted by their author; and unmarked
	// twins of the last two.
	const markedCID = "bafyreicommunityviewermarkedcomment"
	const markedCommunityRemovedCID = "bafyreicommunityviewermarkedcommunityremoved"
	const markedInstanceRemovedCID = "bafyreicommunityviewermarkedinstanceremoved"
	const markedAuthorDeletedCID = "bafyreicommunityviewermarkedauthordeleted"
	const authorDeletedCID = "bafyreicommunityviewerauthordeleted"
	const instanceRemovedCID = "bafyreicommunityviewerinstanceremoved"
	markedComment := topLevelComment(markedCID, "comment its community marked")
	f.markByCommunity(t, markedComment, markedCID)
	markedCommunityRemovedComment := topLevelComment(markedCommunityRemovedCID, "marked comment its community removed")
	f.markByCommunity(t, markedCommunityRemovedComment, markedCommunityRemovedCID)
	removeCommentByCommunity("community-viewer-marked-comment-removal", markedCommunityRemovedComment, markedCommunityRemovedCID)
	markedInstanceRemovedComment := topLevelComment(markedInstanceRemovedCID, "marked comment the instance removed")
	f.markByCommunity(t, markedInstanceRemovedComment, markedInstanceRemovedCID)
	removeByInstance(markedInstanceRemovedComment, markedInstanceRemovedCID)
	markedAuthorDeletedComment := topLevelComment(markedAuthorDeletedCID, "marked comment its author deleted")
	f.markByCommunity(t, markedAuthorDeletedComment, markedAuthorDeletedCID)
	deleteByAuthor(markedAuthorDeletedComment)
	authorDeletedComment := topLevelComment(authorDeletedCID, "unmarked comment its author deleted")
	deleteByAuthor(authorDeletedComment)
	instanceRemovedComment := topLevelComment(instanceRemovedCID, "unmarked comment the instance removed")
	removeByInstance(instanceRemovedComment, instanceRemovedCID)

	feed := func(communityDID string) string {
		return "/xrpc/social.coves.communityFeed.getCommunity?" + url.Values{"community": {communityDID}, "sort": {"new"}}.Encode()
	}
	getPosts := func(uri string) string {
		return "/xrpc/social.coves.community.post.get?" + url.Values{"uris": {uri}}.Encode()
	}
	threadTarget := "/xrpc/social.coves.community.comment.getComments?" + url.Values{"post": {livePost}, "sort": {"new"}}.Encode()
	// No sort: the service defaults to hot, the hot-rank top-level query.
	threadHotTarget := "/xrpc/social.coves.community.comment.getComments?" + url.Values{"post": {livePost}}.Encode()
	// A parentRkey request resolves the anchor comment by (root, rkey) and
	// serves it as the sole top-level comment.
	topCommentRkey := topComment[strings.LastIndex(topComment, "/")+1:]
	subtreeTarget := "/xrpc/social.coves.community.comment.getComments?" + url.Values{
		"post": {livePost}, "parentRkey": {topCommentRkey}, "sort": {"new"},
	}.Encode()
	actorCommentsTarget := "/xrpc/social.coves.actor.getComments?" + url.Values{"actor": {f.authorDID}}.Encode()

	// threadPlaceholder picks a top-level comment served as a deleted
	// placeholder out of the thread.
	threadPlaceholder := func(uri string) viewerModerationRowItem {
		return func(t *testing.T, body map[string]any) map[string]any {
			t.Helper()
			placeholder := viewerModerationThreadComment(uri)(t, body)
			require.Equal(t, true, placeholder["isDeleted"])
			return placeholder
		}
	}
	// communityRemovedPost picks post.get's community removal tombstone.
	communityRemovedPost := func(uri string) viewerModerationRowItem {
		return func(t *testing.T, body map[string]any) map[string]any {
			t.Helper()
			items := moderationAcceptanceArray(t, body["posts"])
			require.Len(t, items, 1)
			item := moderationAcceptanceObject(t, items[0])
			require.Equal(t, uri, item["uri"])
			require.Equal(t, true, item["removed"])
			return item
		}
	}

	rows := []struct {
		name   string
		target string
		item   viewerModerationRowItem
		// want is the moderator's literal list; nil means the key is absent.
		want []any
	}{
		{name: "feed post by an author with no role", target: feed(f.communityDID), item: viewerModerationFeedPost(livePost), want: []any{"remove", "label", "ban-author"}},
		{name: "feed post by a moderator of the community", target: feed(f.communityDID), item: viewerModerationFeedPost(moderatorPost), want: []any{"remove", "label"}},
		{name: "post.get live post", target: getPosts(livePost), item: viewerModerationGetPost(livePost, false), want: []any{"remove", "label", "ban-author"}},
		{name: "thread top-level comment", target: threadTarget, item: viewerModerationThreadComment(topComment), want: []any{"remove", "label", "ban-author"}},
		{name: "thread top-level comment sorted hot", target: threadHotTarget, item: viewerModerationThreadComment(topComment), want: []any{"remove", "label", "ban-author"}},
		{name: "thread subtree anchor comment", target: subtreeTarget, item: viewerModerationThreadComment(topComment), want: []any{"remove", "label", "ban-author"}},
		{name: "thread nested reply", target: threadTarget, item: viewerModerationThreadReply(topComment, reply), want: []any{"remove", "label", "ban-author"}},
		{name: "thread community-removed comment", target: threadTarget, item: threadPlaceholder(removedComment), want: []any{"restore", "ban-author"}},
		{name: "actor comments", target: actorCommentsTarget, item: viewerModerationActorComment(topComment), want: []any{"remove", "label", "ban-author"}},
		{
			name: "post.get instance-removed post accepted in its community", target: getPosts(instanceRemovedPost),
			item: viewerModerationGetPost(instanceRemovedPost, true), want: []any{"remove", "ban-author"},
		},
		{
			name: "post.get post removed by instance and community", target: getPosts(doublyRemovedPost),
			item: viewerModerationGetPost(doublyRemovedPost, true), want: []any{"restore", "ban-author"},
		},
		{
			// The community removal tombstone carries no author, so no ban-author.
			name: "post.get marked post its community removed", target: getPosts(markedCommunityRemovedPost),
			item: communityRemovedPost(markedCommunityRemovedPost), want: []any{"restore", "retract-label"},
		},
		{
			name: "post.get marked post the instance removed", target: getPosts(markedInstanceRemovedPost),
			item: viewerModerationGetPost(markedInstanceRemovedPost, true), want: []any{"remove", "retract-label", "ban-author"},
		},
		{
			name: "post.get post whose mark was retracted", target: getPosts(retractedMarkPost),
			item: viewerModerationGetPost(retractedMarkPost, false), want: []any{"remove", "label", "ban-author"},
		},
		{name: "thread marked comment", target: threadTarget, item: viewerModerationThreadComment(markedComment), want: []any{"remove", "retract-label", "ban-author"}},
		{
			name: "thread marked comment its community removed", target: threadTarget,
			item: threadPlaceholder(markedCommunityRemovedComment), want: []any{"restore", "retract-label", "ban-author"},
		},
		{
			name: "thread marked comment the instance removed", target: threadTarget,
			item: threadPlaceholder(markedInstanceRemovedComment), want: []any{"remove", "retract-label", "ban-author"},
		},
		{
			name: "thread marked comment its author deleted", target: threadTarget,
			item: threadPlaceholder(markedAuthorDeletedComment), want: []any{"retract-label"},
		},
		{name: "thread unmarked comment its author deleted", target: threadTarget, item: threadPlaceholder(authorDeletedComment)},
		{
			name: "thread unmarked comment the instance removed", target: threadTarget,
			item: threadPlaceholder(instanceRemovedComment), want: []any{"remove", "ban-author"},
		},
		{name: "feed post an instance admin labeled", target: feed(f.communityDID), item: viewerModerationFeedPost(instanceLabeledPost), want: []any{"remove", "label", "ban-author"}},
		{name: "feed marked post beside an instance-labeled post", target: feed(f.communityDID), item: viewerModerationFeedPost(markedLivePost), want: []any{"remove", "retract-label", "ban-author"}},
		{
			name: "post.get post an instance admin labeled", target: getPosts(instanceLabeledPost),
			item: viewerModerationGetPost(instanceLabeledPost, false), want: []any{"remove", "label", "ban-author"},
		},
		{name: "feed post in an unhosted community", target: feed(unhostedDID), item: viewerModerationFeedPost(unhostedPost)},
		{name: "post.get post in an unhosted community", target: getPosts(unhostedPost), item: viewerModerationGetPost(unhostedPost, false)},
	}
	viewers := []struct {
		name      string
		token     string
		moderator bool
	}{
		{name: "moderator", token: f.signIn(moderatorDID), moderator: true},
		{name: "banned moderator", token: f.signIn(bannedModeratorDID)},
	}
	for _, row := range rows {
		for _, v := range viewers {
			t.Run(row.name+"/"+v.name, func(t *testing.T) {
				body := moderationAcceptanceBody(t, moderationAcceptanceRequest(t, server.Client(), http.MethodGet,
					server.URL+row.target, v.token, nil))
				item := row.item(t, body)
				var actions any
				present := false
				if rawViewer, ok := item["viewer"]; ok {
					actions, present = moderationAcceptanceObject(t, rawViewer)["communityModeration"]
				}
				if v.moderator && row.want != nil {
					require.Truef(t, present, "the moderator must get viewer.communityModeration; item viewer was %#v", item["viewer"])
					require.Equal(t, row.want, actions)
					return
				}
				require.Falsef(t, present, "viewer.communityModeration must be omitted for the %s; got %#v", v.name, actions)
			})
		}
	}

	// An instance admin in a hosted community holds owner authority there and
	// gets both lists: the instance list and the community list.
	adminRows := []struct {
		name                        string
		target                      string
		item                        viewerModerationRowItem
		wantInstance, wantCommunity []any
	}{
		{
			name: "post.get live post", target: getPosts(livePost), item: viewerModerationGetPost(livePost, false),
			wantInstance: []any{"remove", "label"}, wantCommunity: []any{"remove", "label", "ban-author"},
		},
		{
			name: "post.get instance tombstone", target: getPosts(instanceRemovedPost), item: viewerModerationGetPost(instanceRemovedPost, true),
			wantInstance: []any{"restore"}, wantCommunity: []any{"remove", "ban-author"},
		},
	}
	for _, row := range adminRows {
		t.Run(row.name+"/instance admin", func(t *testing.T) {
			body := moderationAcceptanceBody(t, moderationAcceptanceRequest(t, server.Client(), http.MethodGet,
				server.URL+row.target, f.adminToken, nil))
			viewerState := moderationAcceptanceObject(t, row.item(t, body)["viewer"])
			require.Equal(t, row.wantInstance, viewerState["moderation"], "the instance list")
			require.Equal(t, row.wantCommunity, viewerState["communityModeration"], "the community list")
		})
	}
}
