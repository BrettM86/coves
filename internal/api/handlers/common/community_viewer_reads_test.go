package common

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"Coves/internal/api/middleware"
	"Coves/internal/core/comments"
	"Coves/internal/core/communities"
	"Coves/internal/core/moderation"
	"Coves/internal/core/moderation/moderationtest"
	"Coves/internal/core/posts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	readsHostedCommunity = "did:plc:readshosted"
	readsModerator       = "did:plc:readsmoderator"
	readsNoRole          = "did:plc:readsnorole"
)

// communityReads is how many per-community authority reads the authorizer saw.
func communityReads(authorizer *moderationtest.RoleAuthorizer) int {
	return authorizer.Calls("Authorize") + authorizer.Calls("ViewerRole") + authorizer.Calls("RequireHostedCommunity")
}

func readsRequest(viewerDID string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/xrpc/feed", nil)
	return request.WithContext(middleware.SetTestUserDID(request.Context(), viewerDID))
}

func readsFeedPost(uri, communityDID, authorDID string) *posts.FeedViewPost {
	return &posts.FeedViewPost{Post: &posts.PostView{
		URI:       uri,
		Community: &posts.CommunityRef{DID: communityDID},
		Author:    &posts.AuthorView{DID: authorDID},
		Status:    string(posts.AdmissionStatusAccepted),
	}}
}

// TestPopulateCommunityViewerModeration_NoRoleViewerMakesNoPerCommunityReads
// proves a viewer who is neither an instance admin nor holds a role anywhere
// costs one role read per request, however many communities the feed spans.
func TestPopulateCommunityViewerModeration_NoRoleViewerMakesNoPerCommunityReads(t *testing.T) {
	authorizer := &moderationtest.RoleAuthorizer{Hosted: map[string]bool{}}
	index := &moderationtest.RoleIndex{}
	var feed []*posts.FeedViewPost
	for i := 0; i < 20; i++ {
		communityDID := fmt.Sprintf("did:plc:readscommunity%d", i)
		authorizer.Hosted[communityDID] = i%2 == 0
		feed = append(feed, readsFeedPost(fmt.Sprintf("at://did:plc:readsauthor/social.coves.community.post/%d", i), communityDID, "did:plc:readsauthor"))
	}

	PopulateCommunityViewerModeration(readsRequest(readsNoRole), moderation.NewCommunityViewer(authorizer, index, authorizer, &moderationtest.CommunityMarkReader{}), feed)

	assert.Zero(t, communityReads(authorizer), "no per-community authority read for a viewer with no role")
	assert.Zero(t, index.Calls("ListCommunityRoles"), "no roster read for a viewer with no role")
	assert.LessOrEqual(t, authorizer.Calls("HasUsableRole"), 1)
	for _, feedPost := range feed {
		assert.Nil(t, feedPost.Post.Viewer)
	}
}

// TestPopulateCommunityViewerModeration_ReadsEachCommunityOnce proves a
// moderator's feed with many authors in one community reads the community's
// authority once and its roster once.
func TestPopulateCommunityViewerModeration_ReadsEachCommunityOnce(t *testing.T) {
	authorizer := &moderationtest.RoleAuthorizer{
		Hosted: map[string]bool{readsHostedCommunity: true},
		Roles:  map[string]map[string]string{readsHostedCommunity: {readsModerator: communities.RoleModerator}},
	}
	index := &moderationtest.RoleIndex{Rows: map[string][]communities.CommunityRole{readsHostedCommunity: {
		{CommunityDID: readsHostedCommunity, SubjectDID: readsModerator, Role: communities.RoleModerator, RecordKey: "moderator"},
	}}}
	var feed []*posts.FeedViewPost
	for i := 0; i < 50; i++ {
		feed = append(feed, readsFeedPost(fmt.Sprintf("at://did:plc:readsauthor%d/social.coves.community.post/post", i), readsHostedCommunity, fmt.Sprintf("did:plc:readsauthor%d", i)))
	}
	feed = append(feed, readsFeedPost("at://did:plc:readsmoderator/social.coves.community.post/post", readsHostedCommunity, readsModerator))

	PopulateCommunityViewerModeration(readsRequest(readsModerator), moderation.NewCommunityViewer(authorizer, index, authorizer, &moderationtest.CommunityMarkReader{}), feed)

	assert.Equal(t, 1, communityReads(authorizer), "one authority read for the community")
	assert.Equal(t, 1, index.Calls("ListCommunityRoles"), "one roster read for the community")
	require.NotNil(t, feed[0].Post.Viewer)
	assert.Equal(t, []string{"remove", "label", "ban-author"}, feed[0].Post.Viewer.CommunityModeration)
	require.NotNil(t, feed[50].Post.Viewer)
	assert.Equal(t, []string{"remove", "label"}, feed[50].Post.Viewer.CommunityModeration, "a role holder's post offers no ban")
}

// TestPopulateThreadCommunityViewerModeration_ReadsTheCommunityOnce proves a
// comment thread's tree and header share one set of reads.
func TestPopulateThreadCommunityViewerModeration_ReadsTheCommunityOnce(t *testing.T) {
	authorizer := &moderationtest.RoleAuthorizer{
		Hosted: map[string]bool{readsHostedCommunity: true},
		Roles:  map[string]map[string]string{readsHostedCommunity: {readsModerator: communities.RoleModerator}},
	}
	index := &moderationtest.RoleIndex{}
	header := readsFeedPost("at://did:plc:readsauthor/social.coves.community.post/header", readsHostedCommunity, "did:plc:readsauthor").Post
	views := []*comments.CommentView{
		{CommunityDID: readsHostedCommunity, Author: &posts.AuthorView{DID: "did:plc:readsauthor"}},
		{CommunityDID: readsHostedCommunity, Author: &posts.AuthorView{DID: "did:plc:readsotherauthor"}},
	}

	PopulateThreadCommunityViewerModeration(readsRequest(readsModerator), moderation.NewCommunityViewer(authorizer, index, authorizer, &moderationtest.CommunityMarkReader{}), views, header)

	assert.Equal(t, 1, communityReads(authorizer), "one authority read across tree and header")
	assert.Equal(t, 1, index.Calls("ListCommunityRoles"), "one roster read across tree and header")
	require.NotNil(t, header.Viewer)
	assert.Equal(t, []string{"remove", "label", "ban-author"}, header.Viewer.CommunityModeration)
	for _, view := range views {
		require.NotNil(t, view.Viewer)
		assert.Equal(t, []string{"remove", "label", "ban-author"}, view.Viewer.CommunityModeration)
	}
}

const (
	readsMarkCommunity  = "did:plc:readsmarkcommunity"
	readsOtherCommunity = "did:plc:readsothercommunity"
	readsMarkAuthor     = "did:plc:readsmarkauthor"
)

// readsMarkViewer is a community viewer in which readsModerator moderates
// readsMarkCommunity and readsOtherCommunity, answering marks from marks.
func readsMarkViewer(marks *moderationtest.CommunityMarkReader) moderationtest.CommunityViewer {
	return moderationtest.CommunityViewer{
		Authority: map[string]map[string]moderation.CommunityViewerAuthority{
			readsMarkCommunity:  {readsModerator: moderation.CommunityAuthorityModerator},
			readsOtherCommunity: {readsModerator: moderation.CommunityAuthorityModerator},
		},
		Marks: marks,
	}
}

func readsComment(uri string) *comments.CommentView {
	return &comments.CommentView{URI: uri, CommunityDID: readsMarkCommunity, Author: &posts.AuthorView{DID: readsMarkAuthor}}
}

func readsCommunityModeration(t *testing.T, viewer *posts.ViewerState) []string {
	t.Helper()
	if viewer == nil {
		return nil
	}
	return viewer.CommunityModeration
}

func readsCommentCommunityModeration(view *comments.CommentView) []string {
	if view.Viewer == nil {
		return nil
	}
	return view.Viewer.CommunityModeration
}

// TestPopulateCommunityViewerModeration_ReadsMarksOncePerFeedPage proves a
// feed page makes one mark read covering every post on it, and that only a
// mark in the post's own community offers retract-label.
func TestPopulateCommunityViewerModeration_ReadsMarksOncePerFeedPage(t *testing.T) {
	const (
		markedURI     = "at://did:plc:readsmarkauthor/social.coves.community.post/marked"
		unmarkedURI   = "at://did:plc:readsmarkauthor/social.coves.community.post/unmarked"
		elsewhereURI  = "at://did:plc:readsmarkauthor/social.coves.community.post/elsewhere"
		otherFeedPost = "at://did:plc:readsmarkauthor/social.coves.community.post/other"
	)
	marks := &moderationtest.CommunityMarkReader{Marks: []moderation.CommunityMark{
		{SubjectURI: markedURI, CommunityDID: readsMarkCommunity},
		// Marked in another community than the post's: not this view's mark.
		{SubjectURI: elsewhereURI, CommunityDID: readsOtherCommunity},
	}}
	feed := []*posts.FeedViewPost{
		readsFeedPost(markedURI, readsMarkCommunity, readsMarkAuthor),
		readsFeedPost(unmarkedURI, readsMarkCommunity, readsMarkAuthor),
		readsFeedPost(elsewhereURI, readsMarkCommunity, readsMarkAuthor),
		readsFeedPost(otherFeedPost, readsOtherCommunity, readsMarkAuthor),
	}

	PopulateCommunityViewerModeration(readsRequest(readsModerator), readsMarkViewer(marks), feed)

	if assert.Len(t, marks.Calls, 1, "one mark read per page") {
		assert.ElementsMatch(t, []string{markedURI, unmarkedURI, elsewhereURI, otherFeedPost}, marks.Calls[0])
	}
	assert.Equal(t, []string{"remove", "retract-label", "ban-author"}, readsCommunityModeration(t, feed[0].Post.Viewer))
	assert.Equal(t, []string{"remove", "label", "ban-author"}, readsCommunityModeration(t, feed[1].Post.Viewer))
	assert.Equal(t, []string{"remove", "label", "ban-author"}, readsCommunityModeration(t, feed[2].Post.Viewer),
		"a mark in another community does not offer retract-label here")
	assert.Equal(t, []string{"remove", "label", "ban-author"}, readsCommunityModeration(t, feed[3].Post.Viewer))
}

// TestPopulateThreadCommunityViewerModeration_ReadsMarksOncePerThread proves
// a thread's header and comments share one mark read.
func TestPopulateThreadCommunityViewerModeration_ReadsMarksOncePerThread(t *testing.T) {
	const (
		headerURI          = "at://did:plc:readsmarkauthor/social.coves.community.post/header"
		markedCommentURI   = "at://did:plc:readsmarkauthor/social.coves.community.comment/marked"
		unmarkedCommentURI = "at://did:plc:readsmarkauthor/social.coves.community.comment/unmarked"
	)
	marks := &moderationtest.CommunityMarkReader{Marks: []moderation.CommunityMark{
		{SubjectURI: headerURI, CommunityDID: readsMarkCommunity},
		{SubjectURI: markedCommentURI, CommunityDID: readsMarkCommunity},
	}}
	header := readsFeedPost(headerURI, readsMarkCommunity, readsMarkAuthor).Post
	views := []*comments.CommentView{readsComment(markedCommentURI), readsComment(unmarkedCommentURI)}

	PopulateThreadCommunityViewerModeration(readsRequest(readsModerator), readsMarkViewer(marks), views, header)

	if assert.Len(t, marks.Calls, 1, "one mark read across tree and header") {
		assert.ElementsMatch(t, []string{headerURI, markedCommentURI, unmarkedCommentURI}, marks.Calls[0])
	}
	assert.Equal(t, []string{"remove", "retract-label", "ban-author"}, readsCommunityModeration(t, header.Viewer))
	assert.Equal(t, []string{"remove", "retract-label", "ban-author"}, readsCommentCommunityModeration(views[0]))
	assert.Equal(t, []string{"remove", "label", "ban-author"}, readsCommentCommunityModeration(views[1]))
}

// TestPopulateCommentCommunityViewerModeration_MarksAndPlaceholders proves an
// actor-comments page reads marks once: a marked comment offers
// retract-label, and a community-ban hide placeholder (deleted by a
// moderator reason with no removal source) offers no label.
func TestPopulateCommentCommunityViewerModeration_MarksAndPlaceholders(t *testing.T) {
	const (
		markedURI = "at://did:plc:readsmarkauthor/social.coves.community.comment/marked"
		liveURI   = "at://did:plc:readsmarkauthor/social.coves.community.comment/live"
		hiddenURI = "at://did:plc:readsmarkauthor/social.coves.community.comment/hidden"
	)
	marks := &moderationtest.CommunityMarkReader{Marks: []moderation.CommunityMark{
		{SubjectURI: markedURI, CommunityDID: readsMarkCommunity},
	}}
	moderatorReason := comments.DeletionReasonModerator
	hidden := readsComment(hiddenURI)
	hidden.IsDeleted = true
	hidden.DeletionReason = &moderatorReason
	views := []*comments.CommentView{readsComment(markedURI), readsComment(liveURI), hidden}

	PopulateCommentCommunityViewerModeration(readsRequest(readsModerator), readsMarkViewer(marks), views)

	if assert.Len(t, marks.Calls, 1, "one mark read per page") {
		assert.ElementsMatch(t, []string{markedURI, liveURI, hiddenURI}, marks.Calls[0])
	}
	assert.Equal(t, []string{"remove", "retract-label", "ban-author"}, readsCommentCommunityModeration(views[0]))
	assert.Equal(t, []string{"remove", "label", "ban-author"}, readsCommentCommunityModeration(views[1]))
	assert.Equal(t, []string{"remove", "ban-author"}, readsCommentCommunityModeration(hidden),
		"a community-ban hide placeholder offers no label")
}

// TestPopulatePostResultsCommunityViewerModeration_ReadsMarksOncePerPage
// proves a post.get page mixing a live post, a community removal tombstone
// and instance removal tombstones makes one mark read, and that an instance
// tombstone offers retract-label when marked but never label.
func TestPopulatePostResultsCommunityViewerModeration_ReadsMarksOncePerPage(t *testing.T) {
	const (
		liveURI              = "at://did:plc:readsmarkauthor/social.coves.community.post/live"
		removedURI           = "at://did:plc:readsmarkauthor/social.coves.community.post/removed"
		markedTombstoneURI   = "at://did:plc:readsmarkauthor/social.coves.community.post/markedtombstone"
		unmarkedTombstoneURI = "at://did:plc:readsmarkauthor/social.coves.community.post/unmarkedtombstone"
		instanceDID          = "did:web:reads.instance.example"
	)
	marks := &moderationtest.CommunityMarkReader{Marks: []moderation.CommunityMark{
		{SubjectURI: removedURI, CommunityDID: readsMarkCommunity},
		{SubjectURI: markedTombstoneURI, CommunityDID: readsMarkCommunity},
	}}
	instanceRemoval := func() *posts.ModerationView {
		return &posts.ModerationView{State: moderation.ModerationStateRemoved, Sources: []posts.ModerationSourceView{
			{AuthorityDID: instanceDID, Scope: posts.ModerationScopeView{Kind: moderation.ScopeInstance}},
		}}
	}
	tombstone := func(uri string) *posts.ModeratedPost {
		return &posts.ModeratedPost{
			URI: uri, AuthorDID: readsMarkAuthor, Community: &posts.CommunityRef{DID: readsMarkCommunity},
			CommunityStatus: string(posts.AdmissionStatusAccepted), Moderation: instanceRemoval(),
		}
	}
	live := readsFeedPost(liveURI, readsMarkCommunity, readsMarkAuthor).Post
	removed := &posts.RemovedPost{URI: removedURI, Removed: true, CommunityDID: readsMarkCommunity}
	markedTombstone := tombstone(markedTombstoneURI)
	unmarkedTombstone := tombstone(unmarkedTombstoneURI)
	results := []*posts.PostResult{{Post: live}, {Removed: removed}, {Moderated: markedTombstone}, {Moderated: unmarkedTombstone}}

	PopulatePostResultsCommunityViewerModeration(readsRequest(readsModerator), readsMarkViewer(marks), results)

	if assert.Len(t, marks.Calls, 1, "one mark read per page") {
		assert.ElementsMatch(t, []string{liveURI, removedURI, markedTombstoneURI, unmarkedTombstoneURI}, marks.Calls[0])
	}
	assert.Equal(t, []string{"remove", "label", "ban-author"}, readsCommunityModeration(t, live.Viewer))
	require.NotNil(t, removed.Viewer)
	assert.Equal(t, []string{"restore", "retract-label"}, removed.Viewer.CommunityModeration)
	require.NotNil(t, markedTombstone.Viewer)
	assert.Equal(t, []string{"remove", "retract-label", "ban-author"}, markedTombstone.Viewer.CommunityModeration)
	require.NotNil(t, unmarkedTombstone.Viewer)
	assert.Equal(t, []string{"remove", "ban-author"}, unmarkedTombstone.Viewer.CommunityModeration,
		"an instance tombstone offers no label")
}

// TestCommunityViewerModeration_MarkReadFailureOmitsLabelTokens proves a
// failed mark read serves neither label nor retract-label on the page, while
// remove, restore and ban-author are unchanged.
func TestCommunityViewerModeration_MarkReadFailureOmitsLabelTokens(t *testing.T) {
	const (
		liveURI    = "at://did:plc:readsmarkauthor/social.coves.community.post/live"
		removedURI = "at://did:plc:readsmarkauthor/social.coves.community.post/removed"
		commentURI = "at://did:plc:readsmarkauthor/social.coves.community.comment/live"
	)
	readFailure := errors.New("mark read unavailable")

	t.Run("feed", func(t *testing.T) {
		marks := &moderationtest.CommunityMarkReader{
			Err:   readFailure,
			Marks: []moderation.CommunityMark{{SubjectURI: liveURI, CommunityDID: readsMarkCommunity}},
		}
		feed := []*posts.FeedViewPost{readsFeedPost(liveURI, readsMarkCommunity, readsMarkAuthor)}
		removed := readsFeedPost(removedURI, readsMarkCommunity, readsMarkAuthor)
		removed.Post.Status = string(posts.AdmissionStatusRemoved)
		feed = append(feed, removed)

		PopulateCommunityViewerModeration(readsRequest(readsModerator), readsMarkViewer(marks), feed)

		assert.Len(t, marks.Calls, 1, "the page's one mark read was attempted")
		assert.Equal(t, []string{"remove", "ban-author"}, readsCommunityModeration(t, feed[0].Post.Viewer))
		assert.Equal(t, []string{"restore", "ban-author"}, readsCommunityModeration(t, feed[1].Post.Viewer))
	})
	t.Run("thread", func(t *testing.T) {
		marks := &moderationtest.CommunityMarkReader{Err: readFailure}
		header := readsFeedPost(liveURI, readsMarkCommunity, readsMarkAuthor).Post
		views := []*comments.CommentView{readsComment(commentURI)}

		PopulateThreadCommunityViewerModeration(readsRequest(readsModerator), readsMarkViewer(marks), views, header)

		assert.Len(t, marks.Calls, 1, "the page's one mark read was attempted")
		assert.Equal(t, []string{"remove", "ban-author"}, readsCommunityModeration(t, header.Viewer))
		assert.Equal(t, []string{"remove", "ban-author"}, readsCommentCommunityModeration(views[0]))
	})
}

// TestCommunityViewerModeration_SignedOutViewerReadsNoMarks proves a
// signed-out page makes no mark read.
func TestCommunityViewerModeration_SignedOutViewerReadsNoMarks(t *testing.T) {
	marks := &moderationtest.CommunityMarkReader{}
	feed := []*posts.FeedViewPost{readsFeedPost("at://did:plc:readsmarkauthor/social.coves.community.post/live", readsMarkCommunity, readsMarkAuthor)}

	PopulateCommunityViewerModeration(readsRequest(""), readsMarkViewer(marks), feed)

	assert.Empty(t, marks.Calls, "no mark read for a signed-out viewer")
	assert.Nil(t, feed[0].Post.Viewer)
}
