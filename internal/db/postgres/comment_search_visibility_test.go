//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/accountstatus"
	"Coves/internal/core/comments"
	"Coves/internal/core/posts"
	"Coves/tests/fixtures"
	"Coves/tests/fixtures/accountstatusfixture"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// commentSearchVisibleTo says, per viewer, whether a comment is returned.
type commentSearchVisibleTo struct {
	anonymous, unrelated, commenter, rootAuthor bool
}

var (
	commentSearchVisibleToAll  = commentSearchVisibleTo{anonymous: true, unrelated: true, commenter: true, rootAuthor: true}
	commentSearchVisibleToNone = commentSearchVisibleTo{}
)

// commentSearchVisibilityWorld is one row's world: the comment under test by
// the world's commenter under the world's root, an unrelated signed-in viewer,
// and a control comment matching the same word in a separate community, by
// separate accounts, that every viewer sees in every row. The control is what
// makes an "absent" expectation fail against a repository that returns
// nothing.
type commentSearchVisibilityWorld struct {
	commentSearchWorld
	UnrelatedDID string
	CommentURI   string
	ControlURI   string
}

const commentSearchVisibilityWord = "kestrel"

func seedCommentSearchVisibilityWorld(t *testing.T, db *sql.DB) commentSearchVisibilityWorld {
	t.Helper()

	world := seedCommentSearchWorld(t, db, "vis")
	control := seedCommentSearchWorld(t, db, "visctl")
	return commentSearchVisibilityWorld{
		commentSearchWorld: world,
		UnrelatedDID:       commentSearchUser(t, db, "visunrelated"),
		CommentURI:         world.addComment(t, db, "csvis1", "a kestrel hovering", commentSearchBase.Add(2*time.Hour), 0),
		ControlURI:         control.addComment(t, db, "csvisctl1", "another kestrel", commentSearchBase.Add(time.Hour), 0),
	}
}

// TestSearchComments_AppliesVisibilityPerViewer: B16–B20. Each row seeds a
// fresh world, applies one condition, and searches as the anonymous viewer,
// an unrelated signed-in viewer, the commenter and the root post's author.
func TestSearchComments_AppliesVisibilityPerViewer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// apply puts the world into the row's condition.
		apply func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld)
		// withoutAuthority builds the repository with no account restriction
		// authority.
		withoutAuthority bool
		visible          commentSearchVisibleTo
	}{
		{
			name:    "baseline",
			apply:   func(*testing.T, *sql.DB, commentSearchVisibilityWorld) {},
			visible: commentSearchVisibleToAll,
		},
		// B16 comment-level.
		{
			name: "deleted comment",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				commentSearchExec(t, db, `UPDATE comments SET deleted_at = NOW() WHERE uri = $1`, w.CommentURI)
			},
			visible: commentSearchVisibleToNone,
		},
		{
			name: "comment under an active moderation removal",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				removeCommentSearchComment(t, db, w.CommentURI)
			},
			visible: commentSearchVisibleToNone,
		},
		{
			name: "comment whose moderation removal was reverted",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				removeCommentSearchComment(t, db, w.CommentURI)
				commentSearchExec(t, db, `UPDATE moderation_decisions SET active = FALSE WHERE subject_uri = $1 AND kind = 'removal'`, w.CommentURI)
			},
			visible: commentSearchVisibleToAll,
		},
		{
			name: "hide_reason account_ban while the ban is in force",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				seedNotificationAccountBan(t, db, w.CommenterDID)
				markCommentAccountBanHidden(t, db, w.CommentURI)
			},
			visible: commentSearchVisibleToNone,
		},
		{
			name: "hide_reason account_ban after the ban is lifted",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				unban := seedNotificationAccountBan(t, db, w.CommenterDID)
				markCommentAccountBanHidden(t, db, w.CommentURI)
				unban()
			},
			visible: commentSearchVisibleToNone,
		},
		{
			name: "hide_reason community_ban while the ban is in force",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				seedCommentSearchCommunityBan(t, db, w.CommunityDID, w.CommenterDID)
				setCommentSearchHideReason(t, db, w.CommentURI, "community_ban")
			},
			visible: commentSearchVisibleToNone,
		},
		{
			name: "hide_reason community_ban after the ban is lifted",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				unban := seedCommentSearchCommunityBan(t, db, w.CommunityDID, w.CommenterDID)
				setCommentSearchHideReason(t, db, w.CommentURI, "community_ban")
				unban()
			},
			visible: commentSearchVisibleToNone,
		},
		{
			name: "hide_reason pending_ban_check",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				setCommentSearchHideReason(t, db, w.CommentURI, "pending_ban_check")
			},
			visible: commentSearchVisibleToNone,
		},
		// B17 commenter restricted.
		{
			name: "commenter under an in-force instance account ban",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				seedNotificationAccountBan(t, db, w.CommenterDID)
			},
			visible: commentSearchVisibleTo{commenter: true},
		},
		{
			name: "commenter with an account status restriction",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				accountstatusfixture.Set(t, db, w.CommenterDID, accountstatus.Takendown)
			},
			visible: commentSearchVisibleTo{commenter: true},
		},
		{
			name: "commenter with an account status restriction, repository without authority",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				accountstatusfixture.Set(t, db, w.CommenterDID, accountstatus.Takendown)
			},
			withoutAuthority: true,
			visible:          commentSearchVisibleToAll,
		},
		// B18 served under the declared root.
		{
			name: "parent chain reaches a post in another community",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				otherCommunity := visibilityCommunity(t, db, "csvisother")
				otherPost := seedCommentSearchRoot(t, db, otherCommunity, w.RootAuthorDID, "csvisotherpost", commentSearchBase)
				commentSearchExec(t, db, `UPDATE comments SET parent_uri = $2 WHERE uri = $1`, w.CommentURI, otherPost)
			},
			visible: commentSearchVisibleTo{commenter: true},
		},
		// B19 root post.
		{
			name: "root post deleted",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				commentSearchExec(t, db, `UPDATE posts SET deleted_at = NOW() WHERE uri = $1`, w.RootURI)
			},
			visible: commentSearchVisibleToNone,
		},
		{
			name: "root post under an active removal",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				seedPostInstanceRemoval(t, db, fixtures.InstanceDID(), w.RootURI, "spam")
			},
			visible: commentSearchVisibleToNone,
		},
		{
			name: "root postv2 still pending",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				seedVisibilityAdmission(t, db, w.CommunityDID, w.RootURI, posts.AdmissionStatusPending, "", "")
			},
			visible: commentSearchVisibleTo{rootAuthor: true},
		},
		{
			name: "root post's community under an active instance removal",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				seedCommunityRemoval(t, db, fixtures.InstanceDID(), w.CommunityDID)
			},
			visible: commentSearchVisibleToNone,
		},
		{
			name: "root post author account-restricted",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				seedNotificationAccountBan(t, db, w.RootAuthorDID)
			},
			visible: commentSearchVisibleTo{rootAuthor: true},
		},
		// B20 returned like native.
		{
			name: "bridged commenter and bridged root author",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				markCommentSearchUserBridged(t, db, w.CommenterDID, "Kestrel_Commenter")
				markCommentSearchUserBridged(t, db, w.RootAuthorDID, "Kestrel_Root")
			},
			visible: commentSearchVisibleToAll,
		},
		{
			name: "NSFW-labelled root post",
			apply: func(t *testing.T, db *sql.DB, w commentSearchVisibilityWorld) {
				seedInstanceNSFWLabel(t, db, w.RootURI, posts.PostV2Collection, w.CommunityDID, "bafypostv2csrootvis")
			},
			visible: commentSearchVisibleToAll,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			w := seedCommentSearchVisibilityWorld(t, db)
			tt.apply(t, db, w)

			repo := NewCommentSearchRepository(db, commentSearchTestSecret, WithAccountRestrictionAuthority(fixtures.InstanceDID()))
			if tt.withoutAuthority {
				repo = NewCommentSearchRepository(db, commentSearchTestSecret)
			}

			viewers := []struct {
				name    string
				did     string
				visible bool
			}{
				{"anonymous", "", tt.visible.anonymous},
				{"unrelated viewer", w.UnrelatedDID, tt.visible.unrelated},
				{"commenter", w.CommenterDID, tt.visible.commenter},
				{"root author", w.RootAuthorDID, tt.visible.rootAuthor},
			}
			for _, viewer := range viewers {
				request := commentSearchRequest(commentSearchVisibilityWord, "new", 15, nil)
				request.ViewerDID = viewer.did
				refs, _, err := repo.SearchComments(context.Background(), request)
				require.NoErrorf(t, err, "searching as %s", viewer.name)

				expected := []string{w.ControlURI}
				if viewer.visible {
					expected = []string{w.CommentURI, w.ControlURI}
				}
				assert.Equalf(t, expected, commentSearchRefURIs(refs),
					"as %s the comment must be present=%t (the control comment is always present)", viewer.name, viewer.visible)
			}
		})
	}
}

// TestSearchComments_CommunityFilterUsesTheDeclaredRoot: B15. A community
// filter keeps only comments whose declared root post is in that community,
// and every ref carries the root post's community. A comment whose parent
// chain reaches a post in community B under a declared root in community A
// is, for its commenter, a community A comment.
func TestSearchComments_CommunityFilterUsesTheDeclaredRoot(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	worldA := seedCommentSearchWorld(t, db, "cfa")
	worldB := seedCommentSearchWorld(t, db, "cfb")
	commentA := worldA.addComment(t, db, "cscfa1", "a plover in A", commentSearchBase.Add(3*time.Hour), 0)
	commentB := worldB.addComment(t, db, "cscfb1", "a plover in B", commentSearchBase.Add(2*time.Hour), 0)
	mismatch := seedCommentSearchComment(t, db, commentSearchComment{
		CommenterDID: worldA.CommenterDID,
		RootURI:      worldA.RootURI,
		ParentURI:    worldB.RootURI,
		Rkey:         "cscfmix1",
		Content:      "a plover across communities",
		CreatedAt:    commentSearchBase.Add(time.Hour),
	})

	repo := NewCommentSearchRepository(db, commentSearchTestSecret, WithAccountRestrictionAuthority(fixtures.InstanceDID()))
	refA := comments.CommentSearchRef{URI: commentA, RootURI: worldA.RootURI, CommunityDID: worldA.CommunityDID}
	refB := comments.CommentSearchRef{URI: commentB, RootURI: worldB.RootURI, CommunityDID: worldB.CommunityDID}
	refMismatch := comments.CommentSearchRef{URI: mismatch, RootURI: worldA.RootURI, CommunityDID: worldA.CommunityDID}

	tests := []struct {
		name      string
		viewerDID string
		community string
		expected  []comments.CommentSearchRef
	}{
		{"commenter, no filter", worldA.CommenterDID, "", []comments.CommentSearchRef{refA, refB, refMismatch}},
		{"commenter, filter A", worldA.CommenterDID, worldA.CommunityDID, []comments.CommentSearchRef{refA, refMismatch}},
		{"commenter, filter B", worldA.CommenterDID, worldB.CommunityDID, []comments.CommentSearchRef{refB}},
		{"anonymous, filter A", "", worldA.CommunityDID, []comments.CommentSearchRef{refA}},
		{"anonymous, filter B", "", worldB.CommunityDID, []comments.CommentSearchRef{refB}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := commentSearchRequest("plover", "new", 15, nil)
			request.ViewerDID = tt.viewerDID
			request.Community = tt.community
			refs, cursor, err := repo.SearchComments(ctx, request)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, refs)
			assert.Nil(t, cursor, "one page holding every match has no cursor")
		})
	}
}

// TestSearchComments_AppliesViewerBlocks: B14. A signed-in viewer does not see
// comments by an account it blocked, under a root post by an account it
// blocked, or under a root post in a community it blocked unless it searches
// that community; an anonymous reader sees them all; blocked rows do not
// shorten a page.
func TestSearchComments_AppliesViewerBlocks(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	world := seedCommentSearchWorld(t, db, "blk")
	viewer := commentSearchUser(t, db, "blkviewer")
	blockedCommenter := commentSearchUser(t, db, "blkbadcommenter")
	blockedRootAuthor := commentSearchUser(t, db, "blkrootauthor")
	blockedCommunity := visibilityCommunity(t, db, "csblkcommunity")
	rootByBlockedAuthor := seedCommentSearchRoot(t, db, world.CommunityDID, blockedRootAuthor, "csblkroot2", commentSearchBase)
	rootInBlockedCommunity := seedCommentSearchRoot(t, db, blockedCommunity, world.RootAuthorDID, "csblkroot3", commentSearchBase)

	// The blocked rows are the newest, so a page that dropped them after LIMIT
	// would come back short.
	byBlockedCommenter := seedCommentSearchComment(t, db, commentSearchComment{
		CommenterDID: blockedCommenter, RootURI: world.RootURI, Rkey: "csblk1",
		Content: "a wren by a blocked commenter", CreatedAt: commentSearchBase.Add(6 * time.Hour),
	})
	underBlockedRootAuthor := seedCommentSearchComment(t, db, commentSearchComment{
		CommenterDID: world.CommenterDID, RootURI: rootByBlockedAuthor, Rkey: "csblk2",
		Content: "a wren under a blocked author", CreatedAt: commentSearchBase.Add(5 * time.Hour),
	})
	inBlockedCommunity := seedCommentSearchComment(t, db, commentSearchComment{
		CommenterDID: world.CommenterDID, RootURI: rootInBlockedCommunity, Rkey: "csblk3",
		Content: "a wren in a blocked community", CreatedAt: commentSearchBase.Add(4 * time.Hour),
	})
	visibleNewer := world.addComment(t, db, "csblk4", "a wren nobody blocked", commentSearchBase.Add(3*time.Hour), 0)
	visibleOlder := world.addComment(t, db, "csblk5", "another wren nobody blocked", commentSearchBase.Add(2*time.Hour), 0)

	insertUserBlock(t, db, viewer, blockedCommenter)
	insertUserBlock(t, db, viewer, blockedRootAuthor)
	insertCommunityBlock(t, db, viewer, blockedCommunity)

	repo := NewCommentSearchRepository(db, commentSearchTestSecret, WithAccountRestrictionAuthority(fixtures.InstanceDID()))
	search := func(t *testing.T, viewerDID, community string, limit int) ([]string, *string) {
		t.Helper()
		request := commentSearchRequest("wren", "new", limit, nil)
		request.ViewerDID = viewerDID
		request.Community = community
		refs, cursor, err := repo.SearchComments(ctx, request)
		require.NoError(t, err)
		return commentSearchRefURIs(refs), cursor
	}

	t.Run("anonymous sees every comment", func(t *testing.T) {
		got, _ := search(t, "", "", 15)
		assert.Equal(t, []string{byBlockedCommenter, underBlockedRootAuthor, inBlockedCommunity, visibleNewer, visibleOlder}, got)
	})
	t.Run("the viewer sees no blocked comment without a community filter", func(t *testing.T) {
		got, _ := search(t, viewer, "", 15)
		assert.Equal(t, []string{visibleNewer, visibleOlder}, got)
	})
	t.Run("the viewer sees a blocked community's comments when searching that community", func(t *testing.T) {
		got, _ := search(t, viewer, blockedCommunity, 15)
		assert.Equal(t, []string{inBlockedCommunity}, got)
	})
	t.Run("the viewer's commenter and root-author blocks apply when searching a community", func(t *testing.T) {
		got, _ := search(t, viewer, world.CommunityDID, 15)
		assert.Equal(t, []string{visibleNewer, visibleOlder}, got,
			"community=%s holds the blocked commenter's and the blocked root author's comments, which stay hidden", world.CommunityDID)
		anonymous, _ := search(t, "", world.CommunityDID, 15)
		assert.Equal(t, []string{byBlockedCommenter, underBlockedRootAuthor, visibleNewer, visibleOlder}, anonymous,
			"control: the anonymous reader sees both blocked comments in that community")
	})
	t.Run("blocked rows do not shorten a page", func(t *testing.T) {
		got, cursor := search(t, viewer, "", 2)
		assert.Equal(t, []string{visibleNewer, visibleOlder}, got, "a page of 2 holds both visible comments past the 3 newer blocked ones")
		assert.Nil(t, cursor, "no visible comment remains past the page")
	})
}

// TestSearchComments_FiltersBeforeLimit: B13. Twenty comments match, the
// ten newest-of-each-pair are hidden by a mix of rules, and pages of five hold
// exactly the ten visible comments in order with no gap or duplicate.
func TestSearchComments_FiltersBeforeLimit(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	world := seedCommentSearchWorld(t, db, "fbl")
	viewer := commentSearchUser(t, db, "fblviewer")
	blockedCommenter := commentSearchUser(t, db, "fblblocked")
	bannedCommenter := commentSearchUser(t, db, "fblbanned")
	removedRoot := seedCommentSearchRoot(t, db, world.CommunityDID, world.RootAuthorDID, "csfblremoved", commentSearchBase)
	insertUserBlock(t, db, viewer, blockedCommenter)
	seedNotificationAccountBan(t, db, bannedCommenter)
	seedPostInstanceRemoval(t, db, fixtures.InstanceDID(), removedRoot, "spam")

	// hidden seeds one hidden comment at hour; each rule hides two comments.
	hiddenBy := []func(rkey string, hour int){
		func(rkey string, hour int) {
			uri := world.addComment(t, db, rkey, "a deleted swift", commentSearchBase.Add(time.Duration(hour)*time.Hour), 0)
			commentSearchExec(t, db, `UPDATE comments SET deleted_at = NOW() WHERE uri = $1`, uri)
		},
		func(rkey string, hour int) {
			uri := world.addComment(t, db, rkey, "a ban-hidden swift", commentSearchBase.Add(time.Duration(hour)*time.Hour), 0)
			setCommentSearchHideReason(t, db, uri, "community_ban")
		},
		func(rkey string, hour int) {
			seedCommentSearchComment(t, db, commentSearchComment{
				CommenterDID: world.CommenterDID, RootURI: removedRoot, Rkey: rkey,
				Content: "a swift under a removed root", CreatedAt: commentSearchBase.Add(time.Duration(hour) * time.Hour),
			})
		},
		func(rkey string, hour int) {
			seedCommentSearchComment(t, db, commentSearchComment{
				CommenterDID: blockedCommenter, RootURI: world.RootURI, Rkey: rkey,
				Content: "a swift by a blocked commenter", CreatedAt: commentSearchBase.Add(time.Duration(hour) * time.Hour),
			})
		},
		func(rkey string, hour int) {
			seedCommentSearchComment(t, db, commentSearchComment{
				CommenterDID: bannedCommenter, RootURI: world.RootURI, Rkey: rkey,
				Content: "a swift by a banned commenter", CreatedAt: commentSearchBase.Add(time.Duration(hour) * time.Hour),
			})
		},
	}
	// Hours 20, 18, …, 2 are hidden; 19, 17, …, 1 are visible.
	visible := map[int]string{}
	rule := 0
	for hour := 20; hour >= 1; hour-- {
		rkey := "csfbl" + string(rune('a'+20-hour))
		if hour%2 == 0 {
			hiddenBy[rule%len(hiddenBy)](rkey, hour)
			rule++
			continue
		}
		visible[hour] = world.addComment(t, db, rkey, "a visible swift", commentSearchBase.Add(time.Duration(hour)*time.Hour), 0)
	}

	repo := NewCommentSearchRepository(db, commentSearchTestSecret, WithAccountRestrictionAuthority(fixtures.InstanceDID()))
	request := commentSearchRequest("swift", "new", 5, nil)
	request.ViewerDID = viewer

	page1, cursor1, err := repo.SearchComments(ctx, request)
	require.NoError(t, err, "page 1")
	assert.Equal(t, []string{visible[19], visible[17], visible[15], visible[13], visible[11]}, commentSearchRefURIs(page1), "page 1")
	require.NotNil(t, cursor1, "page 1 must carry a cursor while visible matches remain")

	request.Cursor = cursor1
	page2, cursor2, err := repo.SearchComments(ctx, request)
	require.NoError(t, err, "page 2")
	assert.Equal(t, []string{visible[9], visible[7], visible[5], visible[3], visible[1]}, commentSearchRefURIs(page2), "page 2")
	assert.Nil(t, cursor2, "no visible match remains past page 2")
}
