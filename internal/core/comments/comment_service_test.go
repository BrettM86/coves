package comments

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"Coves/internal/core/blobs"
	"Coves/internal/core/communities"
	"Coves/internal/core/feedgen"
	"Coves/internal/core/posts"
	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Mock implementations for testing

// mockCommentRepo is a mock implementation of the comment Repository interface
type mockCommentRepo struct {
	comments                      map[string]*Comment
	activeRemovalsByURI           map[string][]RemovalSource
	activeRemovalsErr             error
	activeRemovalsErrFor          map[string]error // fails a lookup that includes the key URI
	activeLabelsByURI             map[string][]ContentLabelView
	activeLabelsErr               error
	listByParentWithHotRankFunc   func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, viewerDID string) ([]*Comment, *string, error)
	listByParentsBatchFunc        func(ctx context.Context, parentURIs []string, sort string, limitPerParent int) (map[string][]*Comment, error)
	listByCommenterWithCursorFunc func(ctx context.Context, req ListByCommenterRequest) ([]*Comment, *string, error)
	getByRootAndRkeyFunc          func(ctx context.Context, rootURI, rkey, viewerDID string) (*Comment, error)
	getLikedSubjectRefsFunc       func(ctx context.Context, req GetActorLikesRequest) ([]LikedSubjectRef, *string, error)
	getByURIsBatchErr             error
	blockedCommentURIs            map[string]bool // URIs BlockedCommentURIs reports as blocked
	blockedCommentURIsErr         error
	// listed holds the comments the mock-backed comment generators returned
	// from the canned listings above, so HydrateComments serves exactly the
	// objects a test's listing handed out even when they are not in comments.
	listed map[string]*Comment
}

func newMockCommentRepo() *mockCommentRepo {
	return &mockCommentRepo{
		comments: make(map[string]*Comment),
		listed:   make(map[string]*Comment),
	}
}

// HydrateComments returns the comments at uris in input order, dropping the
// ones the mock does not hold. A comment handed out by a canned listing wins
// over one stored with Create under the same URI.
func (m *mockCommentRepo) HydrateComments(ctx context.Context, uris []string, viewerDID string) ([]*Comment, error) {
	result := make([]*Comment, 0, len(uris))
	for _, uri := range uris {
		if c, ok := m.listed[uri]; ok {
			result = append(result, c)
			continue
		}
		if c, ok := m.comments[uri]; ok {
			result = append(result, c)
		}
	}
	return result, nil
}

// mockFeedInstanceDID is the account DID of the registries the mock-backed
// comment generators are registered in.
const mockFeedInstanceDID = "did:web:comments.test"

// mockRepoCommentGenerator is a comment generator backed by the mock repo's
// canned listings: a single-parent request that is not a reply-batch level
// (a top-level or parentRkey subtree page) is answered by
// listByParentWithHotRankFunc, and a reply-batch level (no cursor,
// DefaultRepliesPerParent per parent) by listByParentsBatchFunc. It lets
// the GetComments tests written against those listings keep exercising
// GetComments through a resolved generator.
type mockRepoCommentGenerator struct {
	repo *mockCommentRepo
	sort string
}

func (g *mockRepoCommentGenerator) CommentSkeleton(ctx context.Context, req feedgen.CommentSkeletonRequest) (feedgen.CommentSkeletonPage, error) {
	batchLevel := req.Cursor == "" && req.LimitPerParent == DefaultRepliesPerParent
	if len(req.Parents) == 1 && !batchLevel {
		var cursor *string
		if req.Cursor != "" {
			c := req.Cursor
			cursor = &c
		}
		listed, next, err := g.repo.ListByParentWithHotRank(ctx, req.Parents[0], g.sort, req.Timeframe, req.LimitPerParent, cursor, req.ViewerDID)
		if err != nil {
			return feedgen.CommentSkeletonPage{}, err
		}
		replies := feedgen.CommentReplies{Parent: req.Parents[0], URIs: g.remember(listed)}
		if next != nil {
			replies.Cursor = *next
		}
		return feedgen.CommentSkeletonPage{Replies: []feedgen.CommentReplies{replies}}, nil
	}
	byParent, err := g.repo.ListByParentsBatch(ctx, req.Parents, g.sort, req.LimitPerParent, req.ViewerDID)
	if err != nil {
		return feedgen.CommentSkeletonPage{}, err
	}
	page := feedgen.CommentSkeletonPage{Replies: make([]feedgen.CommentReplies, 0, len(req.Parents))}
	for _, parent := range req.Parents {
		page.Replies = append(page.Replies, feedgen.CommentReplies{Parent: parent, URIs: g.remember(byParent[parent])})
	}
	return page, nil
}

func (g *mockRepoCommentGenerator) remember(listed []*Comment) []string {
	uris := make([]string, 0, len(listed))
	for _, c := range listed {
		g.repo.listed[c.URI] = c
		uris = append(uris, c.URI)
	}
	return uris
}

// withMockCommentFeeds gives a service under test the comments-hot,
// comments-top and comments-new builtins, each backed by repo's canned
// listings for its sort.
func withMockCommentFeeds(repo *mockCommentRepo) CommentServiceOption {
	return WithFeedRegistry(feedgen.NewRegistry(mockFeedInstanceDID,
		feedgen.CommentsHotBuiltin(&mockRepoCommentGenerator{repo: repo, sort: "hot"}),
		feedgen.CommentsTopBuiltin(&mockRepoCommentGenerator{repo: repo, sort: "top"}),
		feedgen.CommentsNewBuiltin(&mockRepoCommentGenerator{repo: repo, sort: "new"}),
	))
}

func (m *mockCommentRepo) Create(ctx context.Context, comment *Comment) error {
	m.comments[comment.URI] = comment
	return nil
}

func (m *mockCommentRepo) Update(ctx context.Context, comment *Comment) error {
	if _, ok := m.comments[comment.URI]; !ok {
		return ErrCommentNotFound
	}
	m.comments[comment.URI] = comment
	return nil
}

func (m *mockCommentRepo) GetByURI(ctx context.Context, uri string) (*Comment, error) {
	if c, ok := m.comments[uri]; ok {
		return c, nil
	}
	return nil, ErrCommentNotFound
}

func (m *mockCommentRepo) Delete(ctx context.Context, uri string) error {
	delete(m.comments, uri)
	return nil
}

func (m *mockCommentRepo) SoftDeleteWithReason(ctx context.Context, uri, reason, deletedByDID string) error {
	// Validate deletion reason
	if reason != DeletionReasonAuthor && reason != DeletionReasonModerator {
		return errors.New("invalid deletion reason: " + reason)
	}
	_, err := m.SoftDeleteWithReasonTx(ctx, nil, uri, reason, deletedByDID)
	return err
}

// SoftDeleteWithReasonTx implements RepositoryTx interface for transactional deletes
func (m *mockCommentRepo) SoftDeleteWithReasonTx(ctx context.Context, tx *sql.Tx, uri, reason, deletedByDID string) (int64, error) {
	if c, ok := m.comments[uri]; ok {
		if c.DeletedAt != nil {
			// Already deleted - idempotent
			return 0, nil
		}
		now := time.Now()
		c.DeletedAt = &now
		c.DeletionReason = &reason
		c.DeletedBy = &deletedByDID
		c.Content = ""
		return 1, nil
	}
	return 0, nil
}

func (m *mockCommentRepo) ListByRoot(ctx context.Context, rootURI string, limit, offset int) ([]*Comment, error) {
	return nil, nil
}

func (m *mockCommentRepo) ListByParent(ctx context.Context, parentURI string, limit, offset int) ([]*Comment, error) {
	return nil, nil
}

func (m *mockCommentRepo) CountByParent(ctx context.Context, parentURI string) (int, error) {
	return 0, nil
}

func (m *mockCommentRepo) ListByCommenter(ctx context.Context, commenterDID string, limit, offset int) ([]*Comment, error) {
	return nil, nil
}

func (m *mockCommentRepo) ListByCommenterWithCursor(ctx context.Context, req ListByCommenterRequest) ([]*Comment, *string, error) {
	if m.listByCommenterWithCursorFunc != nil {
		return m.listByCommenterWithCursorFunc(ctx, req)
	}
	return []*Comment{}, nil, nil
}

func (m *mockCommentRepo) ListByParentWithHotRank(
	ctx context.Context,
	parentURI string,
	sort string,
	timeframe string,
	limit int,
	cursor *string,
	viewerDID string,
) ([]*Comment, *string, error) {
	if m.listByParentWithHotRankFunc != nil {
		return m.listByParentWithHotRankFunc(ctx, parentURI, sort, timeframe, limit, cursor, viewerDID)
	}
	return []*Comment{}, nil, nil
}

func (m *mockCommentRepo) GetByRootAndRkey(ctx context.Context, rootURI, rkey, viewerDID string) (*Comment, error) {
	if m.getByRootAndRkeyFunc != nil {
		return m.getByRootAndRkeyFunc(ctx, rootURI, rkey, viewerDID)
	}
	return m.lookupByRootAndRkey(rootURI, rkey)
}

// lookupByRootAndRkey is the default GetByRootAndRkey behavior, exposed so tests
// that install a getByRootAndRkeyFunc hook can delegate to it after capturing args
func (m *mockCommentRepo) lookupByRootAndRkey(rootURI, rkey string) (*Comment, error) {
	// Deterministic collision handling mirrors the real repository: earliest indexed wins
	var match *Comment
	for _, c := range m.comments {
		if c.RootURI != rootURI || c.RKey != rkey {
			continue
		}
		if match == nil || c.IndexedAt.Before(match.IndexedAt) {
			match = c
		}
	}
	if match == nil {
		return nil, ErrCommentNotFound
	}
	return match, nil
}

func (m *mockCommentRepo) GetLikedSubjectRefs(ctx context.Context, req GetActorLikesRequest) ([]LikedSubjectRef, *string, error) {
	if m.getLikedSubjectRefsFunc != nil {
		return m.getLikedSubjectRefsFunc(ctx, req)
	}
	return nil, nil, nil
}

func (m *mockCommentRepo) GetByURIsBatch(ctx context.Context, uris []string) (map[string]*Comment, error) {
	if m.getByURIsBatchErr != nil {
		return nil, m.getByURIsBatchErr
	}
	result := make(map[string]*Comment)
	for _, uri := range uris {
		if c, ok := m.comments[uri]; ok {
			result[uri] = c
		}
	}
	return result, nil
}

func (m *mockCommentRepo) BlockedCommentURIs(ctx context.Context, viewerDID string, uris []string) (map[string]bool, error) {
	if m.blockedCommentURIsErr != nil {
		return nil, m.blockedCommentURIsErr
	}
	result := map[string]bool{}
	for _, uri := range uris {
		if m.blockedCommentURIs[uri] {
			result[uri] = true
		}
	}
	return result, nil
}

func (m *mockCommentRepo) ActiveRemovalsByURIs(ctx context.Context, uris []string) (map[string][]RemovalSource, error) {
	if m.activeRemovalsErr != nil {
		return nil, m.activeRemovalsErr
	}
	for _, uri := range uris {
		if err := m.activeRemovalsErrFor[uri]; err != nil {
			return nil, err
		}
	}
	result := make(map[string][]RemovalSource)
	for _, uri := range uris {
		if sources := m.activeRemovalsByURI[uri]; len(sources) > 0 {
			result[uri] = sources
		}
	}
	return result, nil
}

func (m *mockCommentRepo) ActiveLabelsByURIs(ctx context.Context, uris []string) (map[string][]ContentLabelView, error) {
	if m.activeLabelsErr != nil {
		return nil, m.activeLabelsErr
	}
	result := make(map[string][]ContentLabelView)
	for _, uri := range uris {
		if labels := m.activeLabelsByURI[uri]; len(labels) > 0 {
			result[uri] = labels
		}
	}
	return result, nil
}

func (m *mockCommentRepo) ListByParentsBatch(
	ctx context.Context,
	parentURIs []string,
	sort string,
	limitPerParent int,
	viewerDID string,
) (map[string][]*Comment, error) {
	if m.listByParentsBatchFunc != nil {
		return m.listByParentsBatchFunc(ctx, parentURIs, sort, limitPerParent)
	}
	return make(map[string][]*Comment), nil
}

// mockUserRepo is a mock implementation of the users.UserRepository interface
type mockUserRepo struct {
	users map[string]*users.User
}

func newMockUserRepo() *mockUserRepo {
	return &mockUserRepo{
		users: make(map[string]*users.User),
	}
}

func (m *mockUserRepo) Create(ctx context.Context, user *users.User) (*users.User, error) {
	m.users[user.DID] = user
	return user, nil
}

func (m *mockUserRepo) GetByDID(ctx context.Context, did string) (*users.User, error) {
	if u, ok := m.users[did]; ok {
		return u, nil
	}
	return nil, errors.New("user not found")
}

func (m *mockUserRepo) GetByHandle(ctx context.Context, handle string) (*users.User, error) {
	for _, u := range m.users {
		if u.Handle == handle {
			return u, nil
		}
	}
	return nil, errors.New("user not found")
}

func (m *mockUserRepo) GetDIDByOriginUsername(ctx context.Context, username, origin string) (string, error) {
	return "", users.ErrUserNotFound
}

func (m *mockUserRepo) UpdateHandle(ctx context.Context, did, newHandle string) (*users.User, error) {
	if u, ok := m.users[did]; ok {
		u.Handle = newHandle
		return u, nil
	}
	return nil, errors.New("user not found")
}

func (m *mockUserRepo) UpdateVerifiedIdentity(ctx context.Context, did, handle, pdsURL string) (*users.User, error) {
	if u, ok := m.users[did]; ok {
		u.Handle = handle
		u.PDSURL = pdsURL
		return u, nil
	}
	return nil, errors.New("user not found")
}

func (m *mockUserRepo) GetByDIDs(ctx context.Context, dids []string) (map[string]*users.User, error) {
	result := make(map[string]*users.User, len(dids))
	for _, did := range dids {
		if u, ok := m.users[did]; ok {
			result[did] = u
		}
	}
	return result, nil
}

func (m *mockUserRepo) GetProfileStats(ctx context.Context, did string) (*users.ProfileStats, error) {
	return &users.ProfileStats{}, nil
}

func (m *mockUserRepo) Delete(ctx context.Context, did string) error {
	if _, ok := m.users[did]; !ok {
		return users.ErrUserNotFound
	}
	delete(m.users, did)
	return nil
}

func (m *mockUserRepo) UpdateProfile(ctx context.Context, did string, input users.UpdateProfileInput) (*users.User, error) {
	user, exists := m.users[did]
	if !exists {
		return nil, users.ErrUserNotFound
	}
	if input.DisplayName != nil {
		user.DisplayName = *input.DisplayName
	}
	if input.Description != nil {
		user.Description = *input.Description
	}
	if input.AvatarCID != nil {
		user.AvatarCID = *input.AvatarCID
	}
	if input.BannerCID != nil {
		user.BannerCID = *input.BannerCID
	}
	return user, nil
}

// mockPostRepo is a mock implementation of the PostReader interface — which is
// posts.Repository PLUS the admission-aware header lookup the comment service
// requires. Implementing the whole thing is not optional: the header gate is the
// dependency's type, so a fake that dropped VisibleHeaderView could not be handed
// to the constructors at all. That is deliberate — the fake used to be the ONE
// shape that exercised the old fail-open fallback, which meant every getComments
// unit test ran through a path production could never take.
type mockPostRepo struct {
	posts map[string]*posts.Post
	// hidden marks posts the visibility predicate refuses for the calling viewer:
	// a pending / rejected / removed admission, or a postv2 whose admission row
	// never seeded. The fake keeps it a plain set because what these tests assert
	// is the SERVICE's reaction to a hidden answer, not the SQL that produces one
	// (that is pinned at T1 in internal/db/postgres/post_visibility_test.go).
	hidden map[string]bool
	// views answers GetViewsByURIs; viewsErr fails it, and viewsViewerDID
	// records the viewer it was last asked for.
	views          map[string]*posts.PostView
	viewsErr       error
	viewsViewerDID string
}

func newMockPostRepo() *mockPostRepo {
	return &mockPostRepo{
		posts:  make(map[string]*posts.Post),
		hidden: make(map[string]bool),
	}
}

func (m *mockPostRepo) ActiveRemovalsByURIs(context.Context, []string) (map[string][]posts.RemovalSource, error) {
	return map[string][]posts.RemovalSource{}, nil
}

func (m *mockPostRepo) AdmittedURIsForViewer(context.Context, []string, string) (map[string]bool, error) {
	return map[string]bool{}, nil
}

// hideFromHeader makes the visibility predicate refuse this post, as it does for
// any non-accepted admission state when the viewer is not the author.
func (m *mockPostRepo) hideFromHeader(uri string) {
	m.hidden[uri] = true
}

// VisibleHeaderView models the real repository's gate: nothing for an unindexed
// post, nothing for a soft-deleted one, nothing for a post the test marked
// hidden, and otherwise the hydrated header.
func (m *mockPostRepo) VisibleHeaderView(ctx context.Context, uri, viewerDID string) (*posts.PostView, error) {
	post, ok := m.posts[uri]
	if !ok || post.DeletedAt != nil || m.hidden[uri] {
		return nil, nil
	}

	view := &posts.PostView{
		URI:       post.URI,
		CID:       post.CID,
		RKey:      post.RKey,
		CreatedAt: post.CreatedAt,
		IndexedAt: post.IndexedAt,
		Author:    &posts.AuthorView{DID: post.AuthorDID, Handle: post.AuthorDID},
		Community: &posts.CommunityRef{DID: post.CommunityDID, Handle: post.CommunityDID, Name: post.CommunityDID},
		Stats: &posts.PostStats{
			Upvotes:      post.UpvoteCount,
			Downvotes:    post.DownvoteCount,
			Score:        post.Score,
			CommentCount: post.CommentCount,
		},
	}
	return view, nil
}

func (m *mockPostRepo) Create(ctx context.Context, post *posts.Post) error {
	m.posts[post.URI] = post
	return nil
}

func (m *mockPostRepo) GetRawIndexedRow(ctx context.Context, uri string) (*posts.Post, error) {
	if p, ok := m.posts[uri]; ok {
		return p, nil
	}
	return nil, posts.NewNotFoundError("post", uri)
}

func (m *mockPostRepo) GetRawIndexedRowsByURIs(ctx context.Context, uris []string) (map[string]*posts.Post, error) {
	out := make(map[string]*posts.Post, len(uris))
	for _, uri := range uris {
		if p, ok := m.posts[uri]; ok {
			out[uri] = p
		}
	}
	return out, nil
}

func (m *mockPostRepo) GetByAuthor(ctx context.Context, req posts.GetAuthorPostsRequest) ([]*posts.PostView, *string, error) {
	// Mock implementation - returns empty for tests
	return nil, nil, nil
}

func (m *mockPostRepo) GetViewsByURIs(ctx context.Context, uris []string, viewerDID string) (map[string]*posts.PostView, error) {
	m.viewsViewerDID = viewerDID
	if m.viewsErr != nil {
		return nil, m.viewsErr
	}
	result := map[string]*posts.PostView{}
	for _, uri := range uris {
		if view, ok := m.views[uri]; ok {
			result[uri] = view
		}
	}
	return result, nil
}

func (m *mockPostRepo) SoftDelete(ctx context.Context, uri string) error {
	// Mock implementation - just delete from map
	delete(m.posts, uri)
	return nil
}

// mockCommunityRepo is a mock implementation of the communities.Repository interface
type mockCommunityRepo struct {
	communities map[string]*communities.Community
}

func newMockCommunityRepo() *mockCommunityRepo {
	return &mockCommunityRepo{
		communities: make(map[string]*communities.Community),
	}
}

func (m *mockCommunityRepo) Create(ctx context.Context, community *communities.Community, _ ...communities.CreateOption) (*communities.Community, error) {
	m.communities[community.DID] = community
	return community, nil
}

func (m *mockCommunityRepo) GetByDID(ctx context.Context, did string) (*communities.Community, error) {
	if c, ok := m.communities[did]; ok {
		return c, nil
	}
	return nil, communities.ErrCommunityNotFound
}

func (m *mockCommunityRepo) GetByNameAndOrigin(ctx context.Context, name, origin string) (*communities.Community, error) {
	var match *communities.Community
	for _, c := range m.communities {
		if c.Name == name && c.Origin == origin {
			if match != nil {
				return nil, communities.ErrAmbiguousCommunity
			}
			match = c
		}
	}
	if match == nil {
		return nil, communities.ErrCommunityNotFound
	}
	return match, nil
}

func (m *mockCommunityRepo) GetByHandle(ctx context.Context, handle string) (*communities.Community, error) {
	for _, c := range m.communities {
		if c.Handle == handle {
			return c, nil
		}
	}
	return nil, communities.ErrCommunityNotFound
}

func (r *mockCommunityRepo) ExistsByDID(ctx context.Context, did string) (bool, error) {
	_, err := r.GetByDID(ctx, did)
	if communities.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (r *mockCommunityRepo) GetDIDByHandle(ctx context.Context, handle string) (string, error) {
	community, err := r.GetByHandle(ctx, handle)
	if err != nil {
		return "", err
	}
	return community.DID, nil
}

func (r *mockCommunityRepo) GetDIDByNameAndOrigin(ctx context.Context, name, origin string) (string, error) {
	community, err := r.GetByNameAndOrigin(ctx, name, origin)
	if err != nil {
		return "", err
	}
	return community.DID, nil
}

func (m *mockCommunityRepo) Update(ctx context.Context, community *communities.Community) (*communities.Community, error) {
	m.communities[community.DID] = community
	return community, nil
}

func (m *mockCommunityRepo) Delete(ctx context.Context, did string) error {
	delete(m.communities, did)
	return nil
}

func (m *mockCommunityRepo) UpdateHandle(ctx context.Context, did, handle string) error {
	return nil
}

func (m *mockCommunityRepo) RebuildProfileBlobReferences(ctx context.Context, did string) error {
	return nil
}

func (m *mockCommunityRepo) UpdateCredentials(ctx context.Context, did, accessToken, refreshToken string) error {
	return nil
}

func (m *mockCommunityRepo) List(ctx context.Context, req communities.ListCommunitiesRequest) ([]*communities.Community, error) {
	return nil, nil
}

func (m *mockCommunityRepo) Search(ctx context.Context, req communities.SearchCommunitiesRequest) ([]*communities.Community, int, error) {
	return nil, 0, nil
}

func (m *mockCommunityRepo) Subscribe(ctx context.Context, subscription *communities.Subscription) (*communities.Subscription, error) {
	return nil, nil
}

func (m *mockCommunityRepo) SubscribeWithCount(ctx context.Context, subscription *communities.Subscription) (*communities.Subscription, error) {
	return nil, nil
}

func (m *mockCommunityRepo) Unsubscribe(ctx context.Context, userDID, communityDID string) error {
	return nil
}

func (m *mockCommunityRepo) UnsubscribeWithCount(ctx context.Context, userDID, communityDID string) error {
	return nil
}

func (m *mockCommunityRepo) GetSubscription(ctx context.Context, userDID, communityDID string) (*communities.Subscription, error) {
	return nil, nil
}

func (m *mockCommunityRepo) GetSubscriptionByURI(ctx context.Context, recordURI string) (*communities.Subscription, error) {
	return nil, nil
}

func (m *mockCommunityRepo) ListSubscriptions(ctx context.Context, userDID string, limit, offset int) ([]*communities.Subscription, error) {
	return nil, nil
}

func (m *mockCommunityRepo) ListSubscribers(ctx context.Context, communityDID string, limit, offset int) ([]*communities.Subscription, error) {
	return nil, nil
}

func (m *mockCommunityRepo) GetSubscribedCommunityDIDs(ctx context.Context, userDID string, communityDIDs []string) (map[string]communities.SubscriptionViewerState, error) {
	return map[string]communities.SubscriptionViewerState{}, nil
}

func (m *mockCommunityRepo) BlockCommunity(ctx context.Context, block *communities.CommunityBlock) (*communities.CommunityBlock, error) {
	return nil, nil
}

func (m *mockCommunityRepo) UnblockCommunity(ctx context.Context, userDID, communityDID string) error {
	return nil
}

func (m *mockCommunityRepo) GetBlock(ctx context.Context, userDID, communityDID string) (*communities.CommunityBlock, error) {
	return nil, nil
}

func (m *mockCommunityRepo) GetBlockByURI(ctx context.Context, recordURI string) (*communities.CommunityBlock, error) {
	return nil, nil
}

func (m *mockCommunityRepo) ListBlockedCommunities(ctx context.Context, userDID string, limit, offset int) ([]*communities.CommunityBlock, error) {
	return nil, nil
}

func (m *mockCommunityRepo) IsBlocked(ctx context.Context, userDID, communityDID string) (bool, error) {
	return false, nil
}

func (m *mockCommunityRepo) CreateMembership(ctx context.Context, membership *communities.Membership) (*communities.Membership, error) {
	return nil, nil
}

func (m *mockCommunityRepo) GetMembership(ctx context.Context, userDID, communityDID string) (*communities.Membership, error) {
	return nil, nil
}

func (m *mockCommunityRepo) UpdateMembership(ctx context.Context, membership *communities.Membership) (*communities.Membership, error) {
	return nil, nil
}

func (m *mockCommunityRepo) ListMembers(ctx context.Context, communityDID string, limit, offset int) ([]*communities.Membership, error) {
	return nil, nil
}

func (m *mockCommunityRepo) CreateModerationAction(ctx context.Context, action *communities.ModerationAction) (*communities.ModerationAction, error) {
	return nil, nil
}

func (m *mockCommunityRepo) ListModerationActions(ctx context.Context, communityDID string, limit, offset int) ([]*communities.ModerationAction, error) {
	return nil, nil
}

func (m *mockCommunityRepo) IncrementMemberCount(ctx context.Context, communityDID string) error {
	return nil
}

func (m *mockCommunityRepo) DecrementMemberCount(ctx context.Context, communityDID string) error {
	return nil
}

func (m *mockCommunityRepo) IncrementPostCount(ctx context.Context, communityDID string) error {
	return nil
}

// Helper functions to create test data

func createTestPost(uri, authorDID, communityDID string) *posts.Post {
	title := "Test Post"
	content := "Test content"
	return &posts.Post{
		URI:           uri,
		CID:           "bafytest123",
		RKey:          "testrkey",
		AuthorDID:     authorDID,
		CommunityDID:  communityDID,
		Title:         &title,
		Content:       &content,
		CreatedAt:     time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		IndexedAt:     time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		UpvoteCount:   10,
		DownvoteCount: 2,
		Score:         8,
		CommentCount:  5,
	}
}

func createTestComment(uri, commenterDID, commenterHandle, rootURI, parentURI string, replyCount int) *Comment {
	return &Comment{
		URI:             uri,
		CID:             "bafycomment123",
		RKey:            "commentrkey",
		CommenterDID:    commenterDID,
		CommenterHandle: commenterHandle,
		Content:         "Test comment content",
		RootURI:         rootURI,
		RootCID:         "bafyroot123",
		ParentURI:       parentURI,
		ParentCID:       "bafyparent123",
		CreatedAt:       time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
		IndexedAt:       time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
		UpvoteCount:     5,
		DownvoteCount:   1,
		Score:           4,
		ReplyCount:      replyCount,
		Langs:           []string{"en"},
	}
}

func createTestUser(did, handle string) *users.User {
	return &users.User{
		DID:       did,
		Handle:    handle,
		PDSURL:    "https://test.pds.local",
		CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func createTestCommunity(did, handle string) *communities.Community {
	return &communities.Community{
		DID:          did,
		Handle:       handle,
		Name:         "test",
		DisplayName:  "Test Community",
		Description:  "Test description",
		Visibility:   "public",
		OwnerDID:     did,
		CreatedByDID: "did:plc:creator",
		HostedByDID:  "did:web:coves.social",
		CreatedAt:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		UpdatedAt:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

// Test suite for GetComments

func TestCommentService_GetComments_ValidRequest(t *testing.T) {
	// Setup
	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	authorDID := "did:plc:author123"
	communityDID := "did:plc:community123"
	commenterDID := "did:plc:commenter123"
	viewerDID := "did:plc:viewer123"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	// Setup test data
	post := createTestPost(postURI, authorDID, communityDID)
	_ = postRepo.Create(context.Background(), post)

	author := createTestUser(authorDID, "author.test")
	_, _ = userRepo.Create(context.Background(), author)

	community := createTestCommunity(communityDID, "c-test.coves.social")
	_, _ = communityRepo.Create(context.Background(), community)

	comment1 := createTestComment("at://did:plc:commenter123/comment/1", commenterDID, "commenter.test", postURI, postURI, 0)
	comment2 := createTestComment("at://did:plc:commenter123/comment/2", commenterDID, "commenter.test", postURI, postURI, 0)

	commentRepo.listByParentWithHotRankFunc = func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, viewerDID string) ([]*Comment, *string, error) {
		if parentURI == postURI {
			return []*Comment{comment1, comment2}, nil, nil
		}
		return []*Comment{}, nil, nil
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

	// Execute
	req := &GetCommentsRequest{
		PostURI:   postURI,
		ViewerDID: &viewerDID,
		Sort:      "hot",
		Depth:     10,
		Limit:     50,
	}

	resp, err := service.GetComments(context.Background(), req)

	// Verify
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Len(t, resp.Comments, 2)
	assert.NotNil(t, resp.Post)
	assert.Nil(t, resp.Cursor)
}

func TestCommentService_GetComments_InvalidPostURI(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

	tests := []struct {
		name    string
		postURI string
		wantErr string
	}{
		{
			name:    "empty post URI",
			postURI: "",
			wantErr: "post URI is required",
		},
		{
			name:    "invalid URI format",
			postURI: "http://invalid.com/post",
			wantErr: "invalid AT-URI format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &GetCommentsRequest{
				PostURI: tt.postURI,
				Sort:    "hot",
				Depth:   10,
				Limit:   50,
			}

			resp, err := service.GetComments(context.Background(), req)

			assert.Error(t, err)
			assert.Nil(t, resp)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestCommentService_GetComments_PostNotFound(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

	// Execute
	req := &GetCommentsRequest{
		PostURI: "at://did:plc:post123/app.bsky.feed.post/nonexistent",
		Sort:    "hot",
		Depth:   10,
		Limit:   50,
	}

	resp, err := service.GetComments(context.Background(), req)

	// Verify
	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Equal(t, ErrRootNotFound, err)
}

func TestCommentService_GetComments_EmptyComments(t *testing.T) {
	// Setup
	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	authorDID := "did:plc:author123"
	communityDID := "did:plc:community123"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	// Setup test data
	post := createTestPost(postURI, authorDID, communityDID)
	_ = postRepo.Create(context.Background(), post)

	author := createTestUser(authorDID, "author.test")
	_, _ = userRepo.Create(context.Background(), author)

	community := createTestCommunity(communityDID, "c-test.coves.social")
	_, _ = communityRepo.Create(context.Background(), community)

	commentRepo.listByParentWithHotRankFunc = func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, viewerDID string) ([]*Comment, *string, error) {
		return []*Comment{}, nil, nil
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

	// Execute
	req := &GetCommentsRequest{
		PostURI: postURI,
		Sort:    "hot",
		Depth:   10,
		Limit:   50,
	}

	resp, err := service.GetComments(context.Background(), req)

	// Verify
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Len(t, resp.Comments, 0)
	assert.NotNil(t, resp.Post)
}

func TestCommentService_GetComments_WithoutViewer(t *testing.T) {
	// Setup
	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	authorDID := "did:plc:author123"
	communityDID := "did:plc:community123"
	commenterDID := "did:plc:commenter123"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	// Setup test data
	post := createTestPost(postURI, authorDID, communityDID)
	_ = postRepo.Create(context.Background(), post)

	author := createTestUser(authorDID, "author.test")
	_, _ = userRepo.Create(context.Background(), author)

	community := createTestCommunity(communityDID, "c-test.coves.social")
	_, _ = communityRepo.Create(context.Background(), community)

	comment1 := createTestComment("at://did:plc:commenter123/comment/1", commenterDID, "commenter.test", postURI, postURI, 0)

	commentRepo.listByParentWithHotRankFunc = func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, viewerDID string) ([]*Comment, *string, error) {
		if parentURI == postURI {
			return []*Comment{comment1}, nil, nil
		}
		return []*Comment{}, nil, nil
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

	// Execute without viewer
	req := &GetCommentsRequest{
		PostURI:   postURI,
		ViewerDID: nil,
		Sort:      "hot",
		Depth:     10,
		Limit:     50,
	}

	resp, err := service.GetComments(context.Background(), req)

	// Verify
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Len(t, resp.Comments, 1)

	// Viewer state should be nil
	commentView := resp.Comments[0].Comment
	assert.Nil(t, commentView.Viewer)
}

func TestCommentService_GetComments_SortingOptions(t *testing.T) {
	// Setup
	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	authorDID := "did:plc:author123"
	communityDID := "did:plc:community123"
	commenterDID := "did:plc:commenter123"

	tests := []struct {
		name      string
		sort      string
		timeframe string
		wantErr   bool
	}{
		{"hot sorting", "hot", "", false},
		{"top sorting", "top", "day", false},
		{"new sorting", "new", "", false},
		{"invalid sorting", "invalid", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commentRepo := newMockCommentRepo()
			userRepo := newMockUserRepo()
			postRepo := newMockPostRepo()
			communityRepo := newMockCommunityRepo()

			if !tt.wantErr {
				post := createTestPost(postURI, authorDID, communityDID)
				_ = postRepo.Create(context.Background(), post)

				author := createTestUser(authorDID, "author.test")
				_, _ = userRepo.Create(context.Background(), author)

				community := createTestCommunity(communityDID, "c-test.coves.social")
				_, _ = communityRepo.Create(context.Background(), community)

				comment1 := createTestComment("at://did:plc:commenter123/comment/1", commenterDID, "commenter.test", postURI, postURI, 0)

				commentRepo.listByParentWithHotRankFunc = func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, viewerDID string) ([]*Comment, *string, error) {
					return []*Comment{comment1}, nil, nil
				}
			}

			service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

			req := &GetCommentsRequest{
				PostURI:   postURI,
				Sort:      tt.sort,
				Timeframe: tt.timeframe,
				Depth:     10,
				Limit:     50,
			}

			resp, err := service.GetComments(context.Background(), req)

			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, resp)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, resp)
			}
		})
	}
}

func TestCommentService_GetComments_RepositoryError(t *testing.T) {
	// Setup
	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	authorDID := "did:plc:author123"
	communityDID := "did:plc:community123"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	// Setup test data
	post := createTestPost(postURI, authorDID, communityDID)
	_ = postRepo.Create(context.Background(), post)

	author := createTestUser(authorDID, "author.test")
	_, _ = userRepo.Create(context.Background(), author)

	community := createTestCommunity(communityDID, "c-test.coves.social")
	_, _ = communityRepo.Create(context.Background(), community)

	// Mock repository error
	commentRepo.listByParentWithHotRankFunc = func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, viewerDID string) ([]*Comment, *string, error) {
		return nil, nil, errors.New("database error")
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

	// Execute
	req := &GetCommentsRequest{
		PostURI: postURI,
		Sort:    "hot",
		Depth:   10,
		Limit:   50,
	}

	resp, err := service.GetComments(context.Background(), req)

	// Verify
	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "failed to fetch top-level comments")
}

// Test suite for GetComments with ParentRkey (comment subtree / permalink)

// setupSubtreeFixture builds a post with the following comment structure:
//
//	Post
//	 |- parent (rkey "subtreeparent", 2 replies)
//	     |- child1 (1 reply)
//	         |- grandchild
//	     |- child2
//	 |- sibling (top-level, must NOT appear in subtree responses)
func setupSubtreeFixture(t *testing.T) (Service, *GetCommentsRequest, *mockCommentRepo) {
	t.Helper()

	postURI := "at://did:plc:post123/social.coves.community.post/test"
	authorDID := "did:plc:author123"
	communityDID := "did:plc:community123"
	commenterDID := "did:plc:commenter123"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	post := createTestPost(postURI, authorDID, communityDID)
	_ = postRepo.Create(context.Background(), post)

	author := createTestUser(authorDID, "author.test")
	_, _ = userRepo.Create(context.Background(), author)

	commenter := createTestUser(commenterDID, "commenter.test")
	_, _ = userRepo.Create(context.Background(), commenter)

	community := createTestCommunity(communityDID, "c-test.coves.social")
	_, _ = communityRepo.Create(context.Background(), community)

	parent := createTestComment("at://did:plc:commenter123/comment/parent", commenterDID, "commenter.test", postURI, postURI, 2)
	parent.RKey = "subtreeparent"
	child1 := createTestComment("at://did:plc:commenter123/comment/child1", commenterDID, "commenter.test", postURI, parent.URI, 1)
	child1.RKey = "subtreechild1"
	child2 := createTestComment("at://did:plc:commenter123/comment/child2", commenterDID, "commenter.test", postURI, parent.URI, 0)
	child2.RKey = "subtreechild2"
	grandchild := createTestComment("at://did:plc:commenter123/comment/grandchild", commenterDID, "commenter.test", postURI, child1.URI, 0)
	grandchild.RKey = "subtreegrandchild"
	sibling := createTestComment("at://did:plc:commenter123/comment/sibling", commenterDID, "commenter.test", postURI, postURI, 0)
	sibling.RKey = "subtreesibling"

	for _, c := range []*Comment{parent, child1, child2, grandchild, sibling} {
		_ = commentRepo.Create(context.Background(), c)
	}

	commentRepo.listByParentWithHotRankFunc = func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, viewerDID string) ([]*Comment, *string, error) {
		switch parentURI {
		case postURI:
			return []*Comment{parent, sibling}, nil, nil
		case parent.URI:
			return []*Comment{child1, child2}, nil, nil
		default:
			return []*Comment{}, nil, nil
		}
	}

	commentRepo.listByParentsBatchFunc = func(ctx context.Context, parentURIs []string, sort string, limitPerParent int) (map[string][]*Comment, error) {
		result := make(map[string][]*Comment)
		for _, uri := range parentURIs {
			if uri == child1.URI {
				result[uri] = []*Comment{grandchild}
			}
		}
		return result, nil
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

	req := &GetCommentsRequest{
		PostURI:    postURI,
		ParentRkey: "subtreeparent",
		Sort:       "hot",
		Depth:      10,
		Limit:      50,
	}

	return service, req, commentRepo
}

func TestCommentService_GetComments_ParentRkey_SubtreeReturned(t *testing.T) {
	service, req, _ := setupSubtreeFixture(t)

	resp, err := service.GetComments(context.Background(), req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.NotNil(t, resp.Post, "Post view should still be included")

	// Parent must be the sole top-level entry
	assert.Len(t, resp.Comments, 1, "Subtree response should contain exactly one top-level comment")
	parentView := resp.Comments[0]
	assert.Equal(t, "at://did:plc:commenter123/comment/parent", parentView.Comment.URI)

	// Direct children nested beneath the parent
	assert.Len(t, parentView.Replies, 2, "Parent should have its 2 direct replies nested")
	child1View := parentView.Replies[0]
	assert.Equal(t, "at://did:plc:commenter123/comment/child1", child1View.Comment.URI)

	// Grandchild nested beneath child1
	assert.Len(t, child1View.Replies, 1, "Child1 should have its reply nested")
	assert.Equal(t, "at://did:plc:commenter123/comment/grandchild", child1View.Replies[0].Comment.URI)

	// No pagination cursor for a fully-loaded subtree
	assert.Nil(t, resp.Cursor)
	assert.False(t, parentView.HasMore, "HasMore should be false when all direct replies are loaded")
}

func TestCommentService_GetComments_ParentRkey_DepthRelativeToParent(t *testing.T) {
	t.Run("depth 0 returns only the parent comment", func(t *testing.T) {
		service, req, _ := setupSubtreeFixture(t)
		req.Depth = 0

		resp, err := service.GetComments(context.Background(), req)

		assert.NoError(t, err)
		assert.Len(t, resp.Comments, 1)
		parentView := resp.Comments[0]
		assert.Equal(t, "at://did:plc:commenter123/comment/parent", parentView.Comment.URI)
		assert.Nil(t, parentView.Replies, "Depth 0 should not load any replies")
		assert.True(t, parentView.HasMore, "HasMore should signal unloaded replies at depth 0")
		assert.Nil(t, resp.Cursor)
	})

	t.Run("depth 1 returns parent and direct children only", func(t *testing.T) {
		service, req, _ := setupSubtreeFixture(t)
		req.Depth = 1

		resp, err := service.GetComments(context.Background(), req)

		assert.NoError(t, err)
		assert.Len(t, resp.Comments, 1)
		parentView := resp.Comments[0]
		assert.Len(t, parentView.Replies, 2, "Depth 1 should include direct children")

		child1View := parentView.Replies[0]
		assert.Nil(t, child1View.Replies, "Depth 1 should not include grandchildren")
		assert.True(t, child1View.HasMore, "Child with replies should have HasMore at depth boundary")
	})
}

func TestCommentService_GetComments_ParentRkey_NotFound(t *testing.T) {
	service, req, _ := setupSubtreeFixture(t)
	req.ParentRkey = "nonexistentrkey"

	resp, err := service.GetComments(context.Background(), req)

	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.ErrorIs(t, err, ErrParentNotFound)
}

func TestCommentService_GetComments_ParentRkey_ChildrenPagination(t *testing.T) {
	// Fixture with a cursor-returning children query to verify pagination plumbing
	postURI := "at://did:plc:post123/social.coves.community.post/test"
	authorDID := "did:plc:author123"
	communityDID := "did:plc:community123"
	commenterDID := "did:plc:commenter123"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	post := createTestPost(postURI, authorDID, communityDID)
	_ = postRepo.Create(context.Background(), post)
	author := createTestUser(authorDID, "author.test")
	_, _ = userRepo.Create(context.Background(), author)
	community := createTestCommunity(communityDID, "c-test.coves.social")
	_, _ = communityRepo.Create(context.Background(), community)

	parent := createTestComment("at://did:plc:commenter123/comment/parent", commenterDID, "commenter.test", postURI, postURI, 3)
	parent.RKey = "paginatedparent"
	child1 := createTestComment("at://did:plc:commenter123/comment/child1", commenterDID, "commenter.test", postURI, parent.URI, 0)
	_ = commentRepo.Create(context.Background(), parent)
	_ = commentRepo.Create(context.Background(), child1)

	pageCursor := "next-page-cursor"
	var receivedCursor *string
	commentRepo.listByParentWithHotRankFunc = func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, viewerDID string) ([]*Comment, *string, error) {
		receivedCursor = cursor
		if parentURI == parent.URI {
			return []*Comment{child1}, &pageCursor, nil
		}
		return []*Comment{}, nil, nil
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

	requestCursor := "request-cursor"
	req := &GetCommentsRequest{
		PostURI:    postURI,
		ParentRkey: "paginatedparent",
		Sort:       "new",
		Depth:      5,
		Limit:      1,
		Cursor:     &requestCursor,
	}

	resp, err := service.GetComments(context.Background(), req)

	assert.NoError(t, err)
	assert.Len(t, resp.Comments, 1)
	parentView := resp.Comments[0]
	assert.Len(t, parentView.Replies, 1)

	// The request cursor paginates the parent's direct children
	assert.NotNil(t, receivedCursor)
	assert.Equal(t, requestCursor, *receivedCursor)

	// The response cursor continues pagination of the parent's direct children
	assert.NotNil(t, resp.Cursor)
	assert.Equal(t, pageCursor, *resp.Cursor)
	assert.True(t, parentView.HasMore, "HasMore should be true when more direct replies exist")
}

func TestCommentService_GetComments_ParentRkey_BlockedParentAuthor(t *testing.T) {
	// A viewer who has blocked the parent's author must get ParentNotFound —
	// the permalink must behave exactly as if the comment doesn't exist
	service, req, commentRepo := setupSubtreeFixture(t)

	viewerDID := "did:plc:viewer123"
	req.ViewerDID = &viewerDID

	// Simulate the repository's author-block filtering: when the blocking viewer
	// is present, the parent row is excluded and the repo reports not-found
	commentRepo.getByRootAndRkeyFunc = func(ctx context.Context, rootURI, rkey, vd string) (*Comment, error) {
		if vd == viewerDID {
			return nil, ErrCommentNotFound
		}
		return commentRepo.lookupByRootAndRkey(rootURI, rkey)
	}

	resp, err := service.GetComments(context.Background(), req)

	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.ErrorIs(t, err, ErrParentNotFound)
}

func TestCommentService_GetComments_ParentRkey_RepoErrorNotConvertedToNotFound(t *testing.T) {
	// A generic repository failure must surface as an internal error,
	// never be masked as a 404 ParentNotFound
	service, req, commentRepo := setupSubtreeFixture(t)

	commentRepo.getByRootAndRkeyFunc = func(ctx context.Context, rootURI, rkey, vd string) (*Comment, error) {
		return nil, errors.New("connection reset by peer")
	}

	resp, err := service.GetComments(context.Background(), req)

	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.NotErrorIs(t, err, ErrParentNotFound)
	assert.Contains(t, err.Error(), "failed to fetch parent comment")
}

func TestCommentService_GetComments_ParentRkey_ViewerDIDPlumbing(t *testing.T) {
	// The viewer DID must reach both the parent resolution (for block filtering)
	// and the children query (for block filtering and vote state)
	service, req, commentRepo := setupSubtreeFixture(t)

	viewerDID := "did:plc:viewer123"
	req.ViewerDID = &viewerDID

	var parentLookupViewerDID string
	commentRepo.getByRootAndRkeyFunc = func(ctx context.Context, rootURI, rkey, vd string) (*Comment, error) {
		parentLookupViewerDID = vd
		return commentRepo.lookupByRootAndRkey(rootURI, rkey)
	}

	var childrenViewerDID string
	previousListFunc := commentRepo.listByParentWithHotRankFunc
	commentRepo.listByParentWithHotRankFunc = func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, vd string) ([]*Comment, *string, error) {
		childrenViewerDID = vd
		return previousListFunc(ctx, parentURI, sort, timeframe, limit, cursor, vd)
	}

	resp, err := service.GetComments(context.Background(), req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, viewerDID, parentLookupViewerDID, "viewer DID should reach GetByRootAndRkey")
	assert.Equal(t, viewerDID, childrenViewerDID, "viewer DID should reach ListByParentWithHotRank")
}

func TestCommentService_GetComments_ParentRkey_Depth0WithCursorRejected(t *testing.T) {
	// Depth 0 loads no replies, so a supplied cursor can never be honored —
	// the combination must be rejected instead of silently returning a nil cursor
	service, req, _ := setupSubtreeFixture(t)
	req.Depth = 0
	cursor := "some-cursor"
	req.Cursor = &cursor

	resp, err := service.GetComments(context.Background(), req)

	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.ErrorIs(t, err, ErrInvalidCursor)
}

func TestCommentService_GetComments_InvalidCursorErrorPropagates(t *testing.T) {
	// A repo-level cursor parse failure wrapped with ErrInvalidCursor must stay
	// errors.Is-matchable through the service layer so handlers can map it to 400
	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	authorDID := "did:plc:author123"
	communityDID := "did:plc:community123"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	post := createTestPost(postURI, authorDID, communityDID)
	_ = postRepo.Create(context.Background(), post)
	author := createTestUser(authorDID, "author.test")
	_, _ = userRepo.Create(context.Background(), author)
	community := createTestCommunity(communityDID, "c-test.coves.social")
	_, _ = communityRepo.Create(context.Background(), community)

	// Mirror the repository's cursor error wrapping
	commentRepo.listByParentWithHotRankFunc = func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, viewerDID string) ([]*Comment, *string, error) {
		return nil, nil, fmt.Errorf("invalid cursor: %w", ErrInvalidCursor)
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

	badCursor := "not-a-valid-cursor"
	req := &GetCommentsRequest{
		PostURI: postURI,
		Sort:    "hot",
		Depth:   10,
		Limit:   50,
		Cursor:  &badCursor,
	}

	resp, err := service.GetComments(context.Background(), req)

	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.ErrorIs(t, err, ErrInvalidCursor)
}

func TestCommentService_GetComments_RepliesBatchErrorPropagates(t *testing.T) {
	// A failed reply batch load must fail the request instead of returning a
	// 200 with a silently truncated subtree and misleading HasMore=false
	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	authorDID := "did:plc:author123"
	communityDID := "did:plc:community123"
	commenterDID := "did:plc:commenter123"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	post := createTestPost(postURI, authorDID, communityDID)
	_ = postRepo.Create(context.Background(), post)
	author := createTestUser(authorDID, "author.test")
	_, _ = userRepo.Create(context.Background(), author)
	community := createTestCommunity(communityDID, "c-test.coves.social")
	_, _ = communityRepo.Create(context.Background(), community)

	// Top-level comment with replies, so buildThreadViews issues a batch query
	topComment := createTestComment("at://did:plc:commenter123/comment/1", commenterDID, "commenter.test", postURI, postURI, 3)

	commentRepo.listByParentWithHotRankFunc = func(ctx context.Context, parentURI, sort, timeframe string, limit int, cursor *string, viewerDID string) ([]*Comment, *string, error) {
		return []*Comment{topComment}, nil, nil
	}

	commentRepo.listByParentsBatchFunc = func(ctx context.Context, parentURIs []string, sort string, limitPerParent int) (map[string][]*Comment, error) {
		return nil, errors.New("database timeout")
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo))

	req := &GetCommentsRequest{
		PostURI: postURI,
		Sort:    "hot",
		Depth:   10,
		Limit:   50,
	}

	resp, err := service.GetComments(context.Background(), req)

	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "failed to batch load replies")
}

// Test suite for buildThreadViews

func TestCommentService_buildThreadViews_EmptyInput(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo)).(*commentService)

	// Execute
	result, err := service.buildThreadViews(context.Background(), []*Comment{}, 10, &mockRepoCommentGenerator{repo: commentRepo, sort: "hot"}, nil)

	// Verify - should return empty slice, not nil
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Len(t, result, 0)
}

func TestCommentService_buildThreadViews_IncludesDeletedCommentsAsPlaceholders(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	deletedAt := time.Now()
	deletionReason := DeletionReasonAuthor

	// Create a deleted comment
	deletedComment := createTestComment("at://did:plc:commenter123/comment/1", "did:plc:commenter123", "commenter.test", postURI, postURI, 0)
	deletedComment.DeletedAt = &deletedAt
	deletedComment.DeletionReason = &deletionReason
	deletedComment.Content = "" // Content is blanked on deletion

	// Create a normal comment
	normalComment := createTestComment("at://did:plc:commenter123/comment/2", "did:plc:commenter123", "commenter.test", postURI, postURI, 0)

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo)).(*commentService)

	// Execute
	result, err := service.buildThreadViews(context.Background(), []*Comment{deletedComment, normalComment}, 10, &mockRepoCommentGenerator{repo: commentRepo, sort: "hot"}, nil)

	// Verify - both comments should be included to preserve thread structure
	assert.NoError(t, err)
	assert.Len(t, result, 2)

	// First comment should be the deleted one with placeholder info
	assert.Equal(t, deletedComment.URI, result[0].Comment.URI)
	assert.True(t, result[0].Comment.IsDeleted)
	assert.Equal(t, DeletionReasonAuthor, *result[0].Comment.DeletionReason)
	assert.Nil(t, result[0].Comment.Record) // Deleted comments have nil record

	// Second comment should be the normal one
	assert.Equal(t, normalComment.URI, result[1].Comment.URI)
	assert.False(t, result[1].Comment.IsDeleted)
	assert.Nil(t, result[1].Comment.DeletionReason)
}

func TestCommentService_buildThreadViews_WithNestedReplies(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	parentURI := "at://did:plc:commenter123/comment/1"
	childURI := "at://did:plc:commenter123/comment/2"

	// Parent comment with replies
	parentComment := createTestComment(parentURI, "did:plc:commenter123", "commenter.test", postURI, postURI, 1)

	// Child comment
	childComment := createTestComment(childURI, "did:plc:commenter123", "commenter.test", postURI, parentURI, 0)

	// Mock batch loading of replies
	commentRepo.listByParentsBatchFunc = func(ctx context.Context, parentURIs []string, sort string, limitPerParent int) (map[string][]*Comment, error) {
		return map[string][]*Comment{
			parentURI: {childComment},
		}, nil
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo)).(*commentService)

	// Execute with depth > 0 to load replies
	result, err := service.buildThreadViews(context.Background(), []*Comment{parentComment}, 1, &mockRepoCommentGenerator{repo: commentRepo, sort: "hot"}, nil)

	// Verify
	assert.NoError(t, err)
	assert.Len(t, result, 1)
	assert.Equal(t, parentURI, result[0].Comment.URI)

	// Check nested replies
	assert.NotNil(t, result[0].Replies)
	assert.Len(t, result[0].Replies, 1)
	assert.Equal(t, childURI, result[0].Replies[0].Comment.URI)
}

func TestCommentService_buildThreadViews_DepthLimit(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"

	// Comment with replies but depth = 0
	parentComment := createTestComment("at://did:plc:commenter123/comment/1", "did:plc:commenter123", "commenter.test", postURI, postURI, 5)

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo)).(*commentService)

	// Execute with depth = 0 (should not load replies)
	result, err := service.buildThreadViews(context.Background(), []*Comment{parentComment}, 0, &mockRepoCommentGenerator{repo: commentRepo, sort: "hot"}, nil)

	// Verify
	assert.NoError(t, err)
	assert.Len(t, result, 1)
	assert.Nil(t, result[0].Replies)
	assert.True(t, result[0].HasMore) // Should indicate more replies exist
}

// Test suite for buildCommentView

func TestCommentService_buildCommentView_BasicFields(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	commentURI := "at://did:plc:commenter123/comment/1"

	comment := createTestComment(commentURI, "did:plc:commenter123", "commenter.test", postURI, postURI, 0)

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	// Execute
	result := service.buildCommentView(comment, make(map[string]*users.User))

	// Verify basic fields
	assert.Equal(t, commentURI, result.URI)
	assert.Equal(t, comment.CID, result.CID)
	record := result.Record.(*CommentRecord)
	assert.Equal(t, comment.Content, record.Content)
	assert.NotNil(t, result.Author)
	assert.Equal(t, "did:plc:commenter123", result.Author.DID)
	assert.Equal(t, "commenter.test", result.Author.Handle)
	assert.NotNil(t, result.Stats)
	assert.Equal(t, 5, result.Stats.Upvotes)
	assert.Equal(t, 1, result.Stats.Downvotes)
	assert.Equal(t, 4, result.Stats.Score)
	assert.Equal(t, 0, result.Stats.ReplyCount)
}

func TestCommentService_buildCommentView_HydratesAuthorProfile(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	commenterDID := "did:plc:commenter123"
	comment := createTestComment("at://did:plc:commenter123/comment/1", commenterDID, "commenter.test", postURI, postURI, 0)

	usersByDID := map[string]*users.User{
		commenterDID: {
			DID:         commenterDID,
			Handle:      "commenter.test",
			PDSURL:      "https://pds.example.com",
			DisplayName: "Commenter Display",
			AvatarCID:   "bafkreicommenteravatar",
		},
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	// Execute
	result := service.buildCommentView(comment, usersByDID)

	// Verify author profile hydration
	require.NotNil(t, result.Author)
	require.NotNil(t, result.Author.DisplayName, "display name must be hydrated from indexed user")
	assert.Equal(t, "Commenter Display", *result.Author.DisplayName)
	require.NotNil(t, result.Author.Avatar, "avatar must be hydrated from indexed user")
	assert.Contains(t, *result.Author.Avatar, "bafkreicommenteravatar", "avatar URL must reference the avatar CID")
	assert.Contains(t, *result.Author.Avatar, "did%3Aplc%3Acommenter123", "avatar URL must reference the author's own DID")
}

func TestCommentService_buildPostView_HydratesAuthorProfile(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	authorDID := "did:plc:postauthor123"
	communityDID := "did:plc:community123"
	post := createTestPost("at://did:plc:postauthor123/social.coves.community.post/test", authorDID, communityDID)

	author := createTestUser(authorDID, "postauthor.test")
	author.DisplayName = "Post Author Display"
	author.AvatarCID = "bafkreipostauthoravatar"
	author.PDSURL = "https://pds.example.com"
	_, _ = userRepo.Create(context.Background(), author)

	community := createTestCommunity(communityDID, "c-test.coves.social")
	_, _ = communityRepo.Create(context.Background(), community)

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	// Execute
	result := service.buildPostView(context.Background(), post, nil)

	// Verify author profile hydration
	require.NotNil(t, result.Author)
	require.NotNil(t, result.Author.DisplayName, "display name must be hydrated from indexed user")
	assert.Equal(t, "Post Author Display", *result.Author.DisplayName)
	require.NotNil(t, result.Author.Avatar, "avatar must be hydrated from indexed user")
	assert.Contains(t, *result.Author.Avatar, "bafkreipostauthoravatar", "avatar URL must reference the avatar CID")
	assert.Contains(t, *result.Author.Avatar, "did%3Aplc%3Apostauthor123", "avatar URL must reference the author's own DID")
}

func TestCommentService_buildCommentView_NoProfileLeavesAuthorBare(t *testing.T) {
	// Setup: user indexed without profile data (e.g. profile event missed)
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	commenterDID := "did:plc:commenter123"
	comment := createTestComment("at://did:plc:commenter123/comment/1", commenterDID, "commenter.test", postURI, postURI, 0)

	usersByDID := map[string]*users.User{
		commenterDID: {
			DID:    commenterDID,
			Handle: "commenter.test",
			PDSURL: "https://pds.example.com",
		},
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	// Execute
	result := service.buildCommentView(comment, usersByDID)

	// Verify: no fabricated profile data
	require.NotNil(t, result.Author)
	assert.Nil(t, result.Author.DisplayName)
	assert.Nil(t, result.Author.Avatar)
}

func TestCommentService_buildCommentView_TopLevelComment(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	commentURI := "at://did:plc:commenter123/comment/1"

	// Top-level comment (parent = root)
	comment := createTestComment(commentURI, "did:plc:commenter123", "commenter.test", postURI, postURI, 0)

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	// Execute
	result := service.buildCommentView(comment, make(map[string]*users.User))

	// Verify - parent should be nil for top-level comments
	assert.NotNil(t, result.Post)
	assert.Equal(t, postURI, result.Post.URI)
	assert.Nil(t, result.Parent)
}

func TestCommentService_buildCommentView_NestedComment(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	parentCommentURI := "at://did:plc:commenter123/comment/1"
	childCommentURI := "at://did:plc:commenter123/comment/2"

	// Nested comment (parent != root)
	comment := createTestComment(childCommentURI, "did:plc:commenter123", "commenter.test", postURI, parentCommentURI, 0)

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	// Execute
	result := service.buildCommentView(comment, make(map[string]*users.User))

	// Verify - both post and parent should be present
	assert.NotNil(t, result.Post)
	assert.Equal(t, postURI, result.Post.URI)
	assert.NotNil(t, result.Parent)
	assert.Equal(t, parentCommentURI, result.Parent.URI)
}

// Test suite for validateGetCommentsRequest

func TestValidateGetCommentsRequest_NilRequest(t *testing.T) {
	err := validateGetCommentsRequest(nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "request cannot be nil")
}

func TestValidateGetCommentsRequest_Defaults(t *testing.T) {
	req := &GetCommentsRequest{
		PostURI: "at://did:plc:post123/app.bsky.feed.post/test",
		// Depth and Limit are 0 (zero values)
	}

	err := validateGetCommentsRequest(req)
	assert.NoError(t, err)

	// Check defaults applied
	assert.Equal(t, "hot", req.Sort)
	// Depth 0 is valid (means no replies), only negative values get set to 10
	assert.Equal(t, 0, req.Depth)
	// Limit <= 0 gets set to 50
	assert.Equal(t, 50, req.Limit)
}

func TestValidateGetCommentsRequest_BoundsEnforcement(t *testing.T) {
	tests := []struct {
		name          string
		depth         int
		limit         int
		expectedDepth int
		expectedLimit int
	}{
		{"negative depth", -1, 10, 10, 10},
		{"depth too high", 150, 10, 100, 10},
		{"limit too low", 10, 0, 10, 50},
		{"limit too high", 10, 200, 10, 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &GetCommentsRequest{
				PostURI: "at://did:plc:post123/app.bsky.feed.post/test",
				Depth:   tt.depth,
				Limit:   tt.limit,
			}

			err := validateGetCommentsRequest(req)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedDepth, req.Depth)
			assert.Equal(t, tt.expectedLimit, req.Limit)
		})
	}
}

func TestValidateGetCommentsRequest_InvalidSort(t *testing.T) {
	req := &GetCommentsRequest{
		PostURI: "at://did:plc:post123/app.bsky.feed.post/test",
		Sort:    "invalid",
		Depth:   10,
		Limit:   50,
	}

	err := validateGetCommentsRequest(req)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid sort")
}

func TestValidateGetCommentsRequest_InvalidTimeframe(t *testing.T) {
	req := &GetCommentsRequest{
		PostURI:   "at://did:plc:post123/app.bsky.feed.post/test",
		Sort:      "top",
		Timeframe: "invalid",
		Depth:     10,
		Limit:     50,
	}

	err := validateGetCommentsRequest(req)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid timeframe")
}

func TestValidateGetCommentsRequest_ParentRkeySyntax(t *testing.T) {
	tests := []struct {
		name       string
		parentRkey string
		wantErr    bool
	}{
		{"valid TID-style rkey", "3jzfcijpj2z2a", false},
		{"empty rkey is allowed (no subtree scoping)", "", false},
		{"rkey with spaces rejected", "not a valid rkey", true},
		{"rkey with invalid characters rejected", "bad/rkey!", true},
		{"single dot rejected", ".", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &GetCommentsRequest{
				PostURI:    "at://did:plc:post123/app.bsky.feed.post/test",
				ParentRkey: tt.parentRkey,
				Sort:       "hot",
				Depth:      10,
				Limit:      50,
			}

			err := validateGetCommentsRequest(req)

			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "invalid parentRkey")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// Test suite for mockUserRepo.GetByDIDs

func TestMockUserRepo_GetByDIDs_EmptyArray(t *testing.T) {
	userRepo := newMockUserRepo()
	ctx := context.Background()

	result, err := userRepo.GetByDIDs(ctx, []string{})

	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Len(t, result, 0)
}

func TestMockUserRepo_GetByDIDs_SingleDID(t *testing.T) {
	userRepo := newMockUserRepo()
	ctx := context.Background()

	// Add test user
	testUser := createTestUser("did:plc:user1", "user1.test")
	_, _ = userRepo.Create(ctx, testUser)

	result, err := userRepo.GetByDIDs(ctx, []string{"did:plc:user1"})

	assert.NoError(t, err)
	assert.Len(t, result, 1)
	assert.Equal(t, "user1.test", result["did:plc:user1"].Handle)
}

func TestMockUserRepo_GetByDIDs_MultipleDIDs(t *testing.T) {
	userRepo := newMockUserRepo()
	ctx := context.Background()

	// Add multiple test users
	user1 := createTestUser("did:plc:user1", "user1.test")
	user2 := createTestUser("did:plc:user2", "user2.test")
	user3 := createTestUser("did:plc:user3", "user3.test")
	_, _ = userRepo.Create(ctx, user1)
	_, _ = userRepo.Create(ctx, user2)
	_, _ = userRepo.Create(ctx, user3)

	result, err := userRepo.GetByDIDs(ctx, []string{"did:plc:user1", "did:plc:user2", "did:plc:user3"})

	assert.NoError(t, err)
	assert.Len(t, result, 3)
	assert.Equal(t, "user1.test", result["did:plc:user1"].Handle)
	assert.Equal(t, "user2.test", result["did:plc:user2"].Handle)
	assert.Equal(t, "user3.test", result["did:plc:user3"].Handle)
}

func TestMockUserRepo_GetByDIDs_MissingDIDs(t *testing.T) {
	userRepo := newMockUserRepo()
	ctx := context.Background()

	// Add only one user
	user1 := createTestUser("did:plc:user1", "user1.test")
	_, _ = userRepo.Create(ctx, user1)

	// Query for two users, one missing
	result, err := userRepo.GetByDIDs(ctx, []string{"did:plc:user1", "did:plc:missing"})

	assert.NoError(t, err)
	assert.Len(t, result, 1)
	assert.Equal(t, "user1.test", result["did:plc:user1"].Handle)
	assert.Nil(t, result["did:plc:missing"]) // Missing users not in map
}

func TestMockUserRepo_GetByDIDs_PreservesAllFields(t *testing.T) {
	userRepo := newMockUserRepo()
	ctx := context.Background()

	// Create user with all fields populated
	testUser := &users.User{
		DID:       "did:plc:user1",
		Handle:    "user1.test",
		PDSURL:    "https://pds.example.com",
		CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
	}
	_, _ = userRepo.Create(ctx, testUser)

	result, err := userRepo.GetByDIDs(ctx, []string{"did:plc:user1"})

	assert.NoError(t, err)
	user := result["did:plc:user1"]
	assert.Equal(t, "did:plc:user1", user.DID)
	assert.Equal(t, "user1.test", user.Handle)
	assert.Equal(t, "https://pds.example.com", user.PDSURL)
	assert.Equal(t, testUser.CreatedAt, user.CreatedAt)
	assert.Equal(t, testUser.UpdatedAt, user.UpdatedAt)
}

// Test suite for JSON deserialization in buildCommentView and buildCommentRecord

func TestBuildCommentView_ValidFacetsDeserialization(t *testing.T) {
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	facetsJSON := `[{"index":{"byteStart":0,"byteEnd":10},"features":[{"$type":"app.bsky.richtext.facet#mention","did":"did:plc:user123"}]}]`

	comment := createTestComment("at://did:plc:commenter123/comment/1", "did:plc:commenter123", "commenter.test", postURI, postURI, 0)
	comment.ContentFacets = &facetsJSON

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	result := service.buildCommentView(comment, make(map[string]*users.User))

	// Facets are accessed via record.Facets (following Bluesky pattern)
	assert.NotNil(t, result.Record)
	record := result.Record.(*CommentRecord)
	assert.NotNil(t, record.Facets)
	assert.Len(t, record.Facets, 1)
}

func TestBuildCommentView_ValidEmbedDeserialization(t *testing.T) {
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	embedJSON := `{"$type":"social.coves.embed.images","images":[{"alt":"test","image":{"$type":"blob","ref":"bafytest"}}]}`

	comment := createTestComment("at://did:plc:commenter123/comment/1", "did:plc:commenter123", "commenter.test", postURI, postURI, 0)
	comment.Embed = &embedJSON

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	result := service.buildCommentView(comment, make(map[string]*users.User))

	assert.NotNil(t, result.Embed)
	embedMap, ok := result.Embed.(map[string]interface{})
	assert.True(t, ok)
	assert.Equal(t, "social.coves.embed.images", embedMap["$type"])
}

func TestBuildCommentRecord_ValidLabelsDeserialization(t *testing.T) {
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	labelsJSON := `{"$type":"com.atproto.label.defs#selfLabels","values":[{"val":"nsfw"}]}`

	comment := createTestComment("at://did:plc:commenter123/comment/1", "did:plc:commenter123", "commenter.test", postURI, postURI, 0)
	comment.ContentLabels = &labelsJSON

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	record := service.buildCommentRecord(comment)

	assert.NotNil(t, record.Labels)
}

func TestBuildCommentView_MalformedJSONLogsWarning(t *testing.T) {
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	malformedJSON := `{"invalid": json`

	comment := createTestComment("at://did:plc:commenter123/comment/1", "did:plc:commenter123", "commenter.test", postURI, postURI, 0)
	comment.ContentFacets = &malformedJSON

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	// Should not panic, should log warning and return view with nil facets in record
	result := service.buildCommentView(comment, make(map[string]*users.User))

	assert.NotNil(t, result)
	// Facets are accessed via record.Facets - malformed JSON results in nil
	record := result.Record.(*CommentRecord)
	assert.Nil(t, record.Facets)
}

func TestBuildCommentView_EmptyStringVsNilHandling(t *testing.T) {
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"

	tests := []struct {
		facetsValue        *string
		embedValue         *string
		labelsValue        *string
		name               string
		expectFacetsNil    bool
		expectEmbedNil     bool
		expectRecordLabels bool
	}{
		{
			name:               "All nil",
			facetsValue:        nil,
			embedValue:         nil,
			labelsValue:        nil,
			expectFacetsNil:    true,
			expectEmbedNil:     true,
			expectRecordLabels: false,
		},
		{
			name:               "All empty strings",
			facetsValue:        strPtr(""),
			embedValue:         strPtr(""),
			labelsValue:        strPtr(""),
			expectFacetsNil:    true,
			expectEmbedNil:     true,
			expectRecordLabels: false,
		},
		{
			name:               "Valid JSON strings",
			facetsValue:        strPtr(`[]`),
			embedValue:         strPtr(`{"$type":"social.coves.embed.post","post":{"uri":"at://did:plc:post123/social.coves.community.postv2/test","cid":"bafypost"}}`),
			labelsValue:        strPtr(`{"$type":"com.atproto.label.defs#selfLabels","values":[]}`),
			expectFacetsNil:    false,
			expectEmbedNil:     false,
			expectRecordLabels: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			comment := createTestComment("at://did:plc:commenter123/comment/1", "did:plc:commenter123", "commenter.test", postURI, postURI, 0)
			comment.ContentFacets = tt.facetsValue
			comment.Embed = tt.embedValue
			comment.ContentLabels = tt.labelsValue

			service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

			result := service.buildCommentView(comment, make(map[string]*users.User))

			// Facets are accessed via record.Facets (following Bluesky pattern)
			record := result.Record.(*CommentRecord)
			if tt.expectFacetsNil {
				assert.Nil(t, record.Facets)
			} else {
				assert.NotNil(t, record.Facets)
			}

			if tt.expectEmbedNil {
				assert.Nil(t, result.Embed)
			} else {
				assert.NotNil(t, result.Embed)
			}

			if tt.expectRecordLabels {
				assert.NotNil(t, record.Labels)
			} else {
				assert.Nil(t, record.Labels)
			}
		})
	}
}

// Helper function to create string pointers
func strPtr(s string) *string {
	return &s
}

// Test suite for GetActorComments

func TestCommentService_GetActorComments_ValidRequest(t *testing.T) {
	// Setup
	actorDID := "did:plc:actor123"
	viewerDID := "did:plc:viewer123"
	postURI := "at://did:plc:post123/app.bsky.feed.post/test"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	// Add actor to user repo
	actor := createTestUser(actorDID, "actor.test")
	_, _ = userRepo.Create(context.Background(), actor)

	// Create test comments
	comment1 := createTestComment("at://did:plc:actor123/comment/1", actorDID, "actor.test", postURI, postURI, 0)
	comment2 := createTestComment("at://did:plc:actor123/comment/2", actorDID, "actor.test", postURI, postURI, 0)

	// Setup mock to return comments
	commentRepo.listByCommenterWithCursorFunc = func(ctx context.Context, req ListByCommenterRequest) ([]*Comment, *string, error) {
		if req.CommenterDID == actorDID {
			return []*Comment{comment1, comment2}, nil, nil
		}
		return []*Comment{}, nil, nil
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil)

	// Execute
	req := &GetActorCommentsRequest{
		ActorDID:  actorDID,
		ViewerDID: &viewerDID,
		Limit:     50,
	}

	resp, err := service.GetActorComments(context.Background(), req)

	// Verify
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Len(t, resp.Comments, 2)
	assert.Equal(t, comment1.URI, resp.Comments[0].URI)
	assert.Equal(t, comment2.URI, resp.Comments[1].URI)
}

func TestCommentService_GetActorComments_EmptyActorDID(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil)

	// Execute with empty ActorDID
	req := &GetActorCommentsRequest{
		ActorDID: "",
		Limit:    50,
	}

	resp, err := service.GetActorComments(context.Background(), req)

	// Verify
	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "actor DID is required")
}

func TestCommentService_GetActorComments_InvalidActorDIDFormat(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil)

	// Execute with invalid DID format (missing did: prefix)
	req := &GetActorCommentsRequest{
		ActorDID: "plc:actor123",
		Limit:    50,
	}

	resp, err := service.GetActorComments(context.Background(), req)

	// Verify
	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "invalid actor DID format")
}

func TestCommentService_GetActorComments_CommunityHandleResolution(t *testing.T) {
	// Setup
	actorDID := "did:plc:actor123"
	communityDID := "did:plc:community123"
	communityHandle := "c-test.coves.social"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	// Add community to repo
	community := createTestCommunity(communityDID, communityHandle)
	_, _ = communityRepo.Create(context.Background(), community)

	// Track what community filter was passed to repo
	var receivedCommunityDID *string
	commentRepo.listByCommenterWithCursorFunc = func(ctx context.Context, req ListByCommenterRequest) ([]*Comment, *string, error) {
		receivedCommunityDID = req.CommunityDID
		return []*Comment{}, nil, nil
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil)

	// Execute with community handle (not DID)
	req := &GetActorCommentsRequest{
		ActorDID:  actorDID,
		Community: communityHandle,
		Limit:     50,
	}

	resp, err := service.GetActorComments(context.Background(), req)

	// Verify
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.NotNil(t, receivedCommunityDID)
	assert.Equal(t, communityDID, *receivedCommunityDID)
}

func TestCommentService_GetActorComments_CommunityDIDPassThrough(t *testing.T) {
	// Setup
	actorDID := "did:plc:actor123"
	communityDID := "did:plc:community123"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	// Track what community filter was passed to repo
	var receivedCommunityDID *string
	commentRepo.listByCommenterWithCursorFunc = func(ctx context.Context, req ListByCommenterRequest) ([]*Comment, *string, error) {
		receivedCommunityDID = req.CommunityDID
		return []*Comment{}, nil, nil
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil)

	// Execute with community DID (not handle) - should pass through without resolution
	req := &GetActorCommentsRequest{
		ActorDID:  actorDID,
		Community: communityDID,
		Limit:     50,
	}

	resp, err := service.GetActorComments(context.Background(), req)

	// Verify
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.NotNil(t, receivedCommunityDID)
	assert.Equal(t, communityDID, *receivedCommunityDID)
}

func TestCommentService_GetActorComments_CommunityNotFound(t *testing.T) {
	// Setup
	actorDID := "did:plc:actor123"
	nonexistentCommunity := "nonexistent.coves.social"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil)

	// Execute with nonexistent community handle
	req := &GetActorCommentsRequest{
		ActorDID:  actorDID,
		Community: nonexistentCommunity,
		Limit:     50,
	}

	resp, err := service.GetActorComments(context.Background(), req)

	// Verify - should return empty results, not error
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Len(t, resp.Comments, 0)
}

func TestCommentService_GetActorComments_RepositoryError(t *testing.T) {
	// Setup
	actorDID := "did:plc:actor123"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	// Mock repository error
	commentRepo.listByCommenterWithCursorFunc = func(ctx context.Context, req ListByCommenterRequest) ([]*Comment, *string, error) {
		return nil, nil, errors.New("database connection failed")
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil)

	// Execute
	req := &GetActorCommentsRequest{
		ActorDID: actorDID,
		Limit:    50,
	}

	resp, err := service.GetActorComments(context.Background(), req)

	// Verify
	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "failed to fetch comments")
}

// A failed label lookup must fail the request: serving the comments
// unlabelled would show labelled content unblurred.
func TestCommentService_GetActorComments_FailsClosedOnLabelLookupError(t *testing.T) {
	actorDID := "did:plc:actor123"
	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	commentRepo := newMockCommentRepo()
	comment := createTestComment("at://did:plc:actor123/comment/1", actorDID, "actor.test", postURI, postURI, 0)
	commentRepo.listByCommenterWithCursorFunc = func(ctx context.Context, req ListByCommenterRequest) ([]*Comment, *string, error) {
		return []*Comment{comment}, nil, nil
	}
	lookupError := errors.New("label lookup unavailable")
	commentRepo.activeLabelsErr = lookupError
	service := NewCommentService(commentRepo, newMockUserRepo(), newMockPostRepo(), newMockCommunityRepo(), nil, nil, nil)

	resp, err := service.GetActorComments(context.Background(), &GetActorCommentsRequest{ActorDID: actorDID, Limit: 50})

	require.ErrorIs(t, err, lookupError)
	assert.Nil(t, resp, "unlabelled content must never be returned")
}

func TestCommentService_GetActorComments_LimitBoundsNormalization(t *testing.T) {
	// Setup
	actorDID := "did:plc:actor123"

	tests := []struct {
		name          string
		inputLimit    int
		expectedLimit int
	}{
		{"zero limit defaults to 50", 0, 50},
		{"negative limit defaults to 50", -10, 50},
		{"limit > 100 capped to 100", 200, 100},
		{"valid limit unchanged", 25, 25},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commentRepo := newMockCommentRepo()
			userRepo := newMockUserRepo()
			postRepo := newMockPostRepo()
			communityRepo := newMockCommunityRepo()

			var receivedLimit int
			commentRepo.listByCommenterWithCursorFunc = func(ctx context.Context, req ListByCommenterRequest) ([]*Comment, *string, error) {
				receivedLimit = req.Limit
				return []*Comment{}, nil, nil
			}

			service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil)

			req := &GetActorCommentsRequest{
				ActorDID: actorDID,
				Limit:    tt.inputLimit,
			}

			_, err := service.GetActorComments(context.Background(), req)

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedLimit, receivedLimit)
		})
	}
}

func TestCommentService_GetActorComments_WithPagination(t *testing.T) {
	// Setup
	actorDID := "did:plc:actor123"
	postURI := "at://did:plc:post123/app.bsky.feed.post/test"

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	comment1 := createTestComment("at://did:plc:actor123/comment/1", actorDID, "actor.test", postURI, postURI, 0)
	nextCursor := "cursor123"

	commentRepo.listByCommenterWithCursorFunc = func(ctx context.Context, req ListByCommenterRequest) ([]*Comment, *string, error) {
		return []*Comment{comment1}, &nextCursor, nil
	}

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil)

	// Execute
	req := &GetActorCommentsRequest{
		ActorDID: actorDID,
		Limit:    50,
	}

	resp, err := service.GetActorComments(context.Background(), req)

	// Verify
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Len(t, resp.Comments, 1)
	assert.NotNil(t, resp.Cursor)
	assert.Equal(t, nextCursor, *resp.Cursor)
}

func TestCommentService_GetActorComments_NilRequest(t *testing.T) {
	// Setup
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil)

	// Execute with nil request
	resp, err := service.GetActorComments(context.Background(), nil)

	// Verify
	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "request cannot be nil")
}

func TestValidateGetActorCommentsRequest_Defaults(t *testing.T) {
	req := &GetActorCommentsRequest{
		ActorDID: "did:plc:actor123",
		// Limit is 0 (zero value)
	}

	err := validateGetActorCommentsRequest(req)
	assert.NoError(t, err)

	// Check defaults applied
	assert.Equal(t, 50, req.Limit)
}

func TestValidateGetActorCommentsRequest_BoundsEnforcement(t *testing.T) {
	tests := []struct {
		name          string
		limit         int
		expectedLimit int
	}{
		{"zero limit defaults to 50", 0, 50},
		{"negative limit defaults to 50", -10, 50},
		{"limit too high capped to 100", 200, 100},
		{"valid limit unchanged", 25, 25},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &GetActorCommentsRequest{
				ActorDID: "did:plc:actor123",
				Limit:    tt.limit,
			}

			err := validateGetActorCommentsRequest(req)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedLimit, req.Limit)
		})
	}
}

// Comment records live in the author's own repository — unlike posts, which the
// AppView signs into the community's repo — so the author's DID owns every blob
// in a comment embed.
func TestBuildCommentView_HydratesImageEmbedFromTheAuthorRepo(t *testing.T) {
	blobs.ResetImageURLConfigForTesting()
	blobs.SetImageURLConfig(blobs.ImageURLConfig{
		ProxyEnabled: true,
		ProxyBaseURL: "https://img.coves.social",
	})
	t.Cleanup(blobs.ResetImageURLConfigForTesting)

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	const (
		commenterDID = "did:plc:commenter123"
		imageCID     = "bafyreib6tbnql2ux3whnfysbzabthaj2vvck53nimhbi5g5a7jgvgr5eqm"
	)

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	embedJSON := `{"$type":"social.coves.embed.images","images":[{"alt":"a cat","image":{"$type":"blob","ref":{"$link":"` + imageCID + `"},"mimeType":"image/jpeg","size":1234}}]}`

	comment := createTestComment("at://"+commenterDID+"/comment/1", commenterDID, "commenter.test", postURI, postURI, 0)
	comment.Embed = &embedJSON

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	usersByDID := map[string]*users.User{
		commenterDID: {DID: commenterDID, Handle: "commenter.test", PDSURL: "https://pds.example.com"},
	}
	result := service.buildCommentView(comment, usersByDID)

	embedMap, ok := result.Embed.(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "social.coves.embed.images#view", embedMap["$type"])

	images := embedMap["images"].([]interface{})
	require.Len(t, images, 1)
	image := images[0].(map[string]interface{})

	assert.Equal(t,
		"https://img.coves.social/img/content_preview/plain/"+commenterDID+"/"+imageCID,
		image["thumb"])
	assert.Equal(t,
		"https://img.coves.social/img/content_full/plain/"+commenterDID+"/"+imageCID,
		image["fullsize"])
	assert.Equal(t, "a cat", image["alt"])
	assert.NotContains(t, image, "image", "the blob is replaced by the URLs")
}

// The image proxy resolves the DID to a PDS itself, so an author who is not yet
// indexed still gets proxy URLs rather than an unhydrated blob.
func TestBuildCommentView_HydratesEmbedForAnUnindexedAuthor(t *testing.T) {
	blobs.ResetImageURLConfigForTesting()
	blobs.SetImageURLConfig(blobs.ImageURLConfig{
		ProxyEnabled: true,
		ProxyBaseURL: "https://img.coves.social",
	})
	t.Cleanup(blobs.ResetImageURLConfigForTesting)

	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	const (
		commenterDID = "did:plc:commenter123"
		imageCID     = "bafyreib6tbnql2ux3whnfysbzabthaj2vvck53nimhbi5g5a7jgvgr5eqm"
	)

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	embedJSON := `{"$type":"social.coves.embed.images","images":[{"image":{"$type":"blob","ref":{"$link":"` + imageCID + `"}}}]}`

	comment := createTestComment("at://"+commenterDID+"/comment/1", commenterDID, "commenter.test", postURI, postURI, 0)
	comment.Embed = &embedJSON

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil).(*commentService)

	// No entry in usersByDID: the author has not been indexed, so no PDS URL.
	result := service.buildCommentView(comment, make(map[string]*users.User))

	embedMap := result.Embed.(map[string]interface{})
	image := embedMap["images"].([]interface{})[0].(map[string]interface{})
	assert.Equal(t,
		"https://img.coves.social/img/content_preview/plain/"+commenterDID+"/"+imageCID,
		image["thumb"])
}

// countingUserRepo counts batched author lookups.
type countingUserRepo struct {
	*mockUserRepo
	getByDIDsCalls int
}

func (c *countingUserRepo) GetByDIDs(ctx context.Context, dids []string) (map[string]*users.User, error) {
	c.getByDIDsCalls++
	return c.mockUserRepo.GetByDIDs(ctx, dids)
}

// A thread costs a fixed number of queries per depth, not per comment with
// replies: the whole next level is fetched and hydrated at once.
func TestCommentService_buildThreadViews_BatchesPerLevelNotPerParent(t *testing.T) {
	commentRepo := newMockCommentRepo()
	userRepo := &countingUserRepo{mockUserRepo: newMockUserRepo()}
	const postURI = "at://did:plc:post123/app.bsky.feed.post/test"
	const commenter = "did:plc:commenter123"

	// 3 top-level comments, each with 2 replies, each of those with 2 replies
	// of its own: 21 comments across 3 levels, 9 of them parents.
	children := map[string][]*Comment{}
	var top []*Comment
	for i := range 3 {
		root := createTestComment(fmt.Sprintf("at://%s/comment/t%d", commenter, i), commenter, "commenter.test", postURI, postURI, 2)
		top = append(top, root)
		for j := range 2 {
			reply := createTestComment(fmt.Sprintf("%s-r%d", root.URI, j), commenter, "commenter.test", postURI, root.URI, 3)
			children[root.URI] = append(children[root.URI], reply)
			for k := range 2 {
				leaf := createTestComment(fmt.Sprintf("%s-l%d", reply.URI, k), commenter, "commenter.test", postURI, reply.URI, 0)
				children[reply.URI] = append(children[reply.URI], leaf)
			}
		}
	}

	batchCalls := 0
	commentRepo.listByParentsBatchFunc = func(ctx context.Context, parentURIs []string, sort string, limitPerParent int) (map[string][]*Comment, error) {
		batchCalls++
		result := map[string][]*Comment{}
		for _, uri := range parentURIs {
			result[uri] = children[uri]
		}
		return result, nil
	}

	service := NewCommentService(commentRepo, userRepo, newMockPostRepo(), newMockCommunityRepo(), nil, nil, nil, withMockCommentFeeds(commentRepo)).(*commentService)
	result, err := service.buildThreadViews(context.Background(), top, 10, &mockRepoCommentGenerator{repo: commentRepo, sort: "hot"}, nil)
	require.NoError(t, err)

	assert.Equal(t, 2, batchCalls, "one reply batch per level below the top, not one per parent")
	assert.Equal(t, 3, userRepo.getByDIDsCalls, "one author lookup per level")

	require.Len(t, result, 3)
	for i, rootView := range result {
		assert.Equal(t, top[i].URI, rootView.Comment.URI)
		assert.False(t, rootView.HasMore, "all of the root's replies were loaded")
		require.Len(t, rootView.Replies, 2)
		for j, replyView := range rootView.Replies {
			assert.Equal(t, children[top[i].URI][j].URI, replyView.Comment.URI)
			assert.True(t, replyView.HasMore, "reply_count 3 with 2 loaded leaves more to fetch")
			require.Len(t, replyView.Replies, 2)
			for k, leafView := range replyView.Replies {
				assert.Equal(t, children[replyView.Comment.URI][k].URI, leafView.Comment.URI)
				assert.Nil(t, leafView.Replies)
				assert.False(t, leafView.HasMore)
			}
		}
	}
}

// One level whose parents have uneven reply counts: each parent must get back
// exactly its own replies, in the repository's order, and a parent the batch
// returned nothing for must not steal a neighbour's slice of the hydrated
// level.
func TestCommentService_buildThreadViews_UnevenRepliesPerParent(t *testing.T) {
	commentRepo := newMockCommentRepo()
	const postURI = "at://did:plc:post123/app.bsky.feed.post/test"
	const commenter = "did:plc:commenter123"
	newComment := func(uri, parentURI string, replyCount int) *Comment {
		return createTestComment(uri, commenter, "commenter.test", postURI, parentURI, replyCount)
	}

	// P0 has no replies; P1 claims 3 but the batch returns none (all hidden
	// or blocked); P2 has its only reply loaded; P3 has 4, of which the batch
	// returns the first 3.
	parentWithoutReplies := newComment("at://did:plc:commenter123/comment/p0", postURI, 0)
	parentWithHiddenReplies := newComment("at://did:plc:commenter123/comment/p1", postURI, 3)
	parentWithOneReply := newComment("at://did:plc:commenter123/comment/p2", postURI, 1)
	parentWithTruncatedReplies := newComment("at://did:plc:commenter123/comment/p3", postURI, 4)
	top := []*Comment{parentWithoutReplies, parentWithHiddenReplies, parentWithOneReply, parentWithTruncatedReplies}

	children := map[string][]*Comment{
		parentWithOneReply.URI: {
			newComment(parentWithOneReply.URI+"-r0", parentWithOneReply.URI, 0),
		},
		parentWithTruncatedReplies.URI: {
			newComment(parentWithTruncatedReplies.URI+"-r0", parentWithTruncatedReplies.URI, 0),
			newComment(parentWithTruncatedReplies.URI+"-r1", parentWithTruncatedReplies.URI, 0),
			newComment(parentWithTruncatedReplies.URI+"-r2", parentWithTruncatedReplies.URI, 0),
		},
	}

	var requestedParents [][]string
	commentRepo.listByParentsBatchFunc = func(ctx context.Context, parentURIs []string, sort string, limitPerParent int) (map[string][]*Comment, error) {
		requestedParents = append(requestedParents, parentURIs)
		result := map[string][]*Comment{}
		for _, uri := range parentURIs {
			if replies, ok := children[uri]; ok {
				result[uri] = replies
			}
		}
		return result, nil
	}

	service := NewCommentService(commentRepo, newMockUserRepo(), newMockPostRepo(), newMockCommunityRepo(), nil, nil, nil, withMockCommentFeeds(commentRepo)).(*commentService)
	result, err := service.buildThreadViews(context.Background(), top, 10, &mockRepoCommentGenerator{repo: commentRepo, sort: "hot"}, nil)
	require.NoError(t, err)

	require.Equal(t, [][]string{{parentWithHiddenReplies.URI, parentWithOneReply.URI, parentWithTruncatedReplies.URI}}, requestedParents,
		"only parents with a reply count are batched, and the replies (all reply_count 0) end the walk")

	replyURIs := func(view *ThreadViewComment) []string {
		if view.Replies == nil {
			return nil
		}
		uris := make([]string, 0, len(view.Replies))
		for _, reply := range view.Replies {
			uris = append(uris, reply.Comment.URI)
		}
		return uris
	}

	require.Len(t, result, 4)
	for i, view := range result {
		assert.Equal(t, top[i].URI, view.Comment.URI, "top-level order is preserved")
	}

	assert.Nil(t, result[0].Replies)
	assert.False(t, result[0].HasMore, "no replies at all")

	assert.Nil(t, result[1].Replies, "the batch returned nothing for this parent")
	assert.False(t, result[1].HasMore,
		"with depth to spare and nothing returned, HasMore stays false (the same as main's per-parent walk)")

	assert.Equal(t, []string{parentWithOneReply.URI + "-r0"}, replyURIs(result[2]))
	assert.False(t, result[2].HasMore, "its only reply was loaded")

	assert.Equal(t, []string{
		parentWithTruncatedReplies.URI + "-r0",
		parentWithTruncatedReplies.URI + "-r1",
		parentWithTruncatedReplies.URI + "-r2",
	}, replyURIs(result[3]))
	assert.True(t, result[3].HasMore, "reply_count 4 with 3 loaded leaves more to fetch")

	for _, view := range append(result[2].Replies, result[3].Replies...) {
		assert.Nil(t, view.Replies)
		assert.False(t, view.HasMore)
	}
}

func (m *mockUserRepo) CreateAccountWithTerms(ctx context.Context, user *users.User, termsVersion string, acceptedAt time.Time, emailVerified bool) (*users.User, error) {
	return nil, nil
}

func (m *mockUserRepo) SetBlueskyProfileImportDismissed(ctx context.Context, did string) error {
	return nil
}

func (m *mockUserRepo) GetBlueskyProfileImportDismissedAt(ctx context.Context, did string) (*time.Time, error) {
	return nil, nil
}

func (m *mockUserRepo) GetFirstSignInState(ctx context.Context, did string) (users.FirstSignInState, error) {
	return users.FirstSignInState{}, nil
}

func (m *mockUserRepo) SetFirstSignInCompleted(ctx context.Context, did string) error {
	return nil
}

func (*mockCommunityRepo) SaveProvisioningAccount(context.Context, *communities.ProvisioningAccount) error {
	return nil
}

func (*mockCommunityRepo) ReserveProvisioningAccount(context.Context, *communities.ProvisioningAccount, communities.CreationLimits) error {
	return nil
}

func (*mockCommunityRepo) ListRecentCommunityCreateTimes(context.Context, string, string) ([]time.Time, error) {
	return nil, nil
}

func (*mockCommunityRepo) GetProvisioningAccountByHandle(context.Context, string) (*communities.ProvisioningAccount, error) {
	return nil, communities.ErrProvisioningAccountNotFound
}

func (*mockCommunityRepo) DeleteProvisioningAccount(context.Context, string) error { return nil }

func (*mockCommunityRepo) AttachHostedCredentials(context.Context, *communities.Community) error {
	return communities.ErrCommunityNotFound
}

// TestCommentService_buildThreadViews_AggregatorAuthor: an aggregator's
// visible comment carries the aggregator flag; its removed comment's
// placeholder never does, even though the author was fetched.
func TestCommentService_buildThreadViews_AggregatorAuthor(t *testing.T) {
	commentRepo := newMockCommentRepo()
	userRepo := newMockUserRepo()
	postRepo := newMockPostRepo()
	communityRepo := newMockCommunityRepo()

	postURI := "at://did:plc:post123/app.bsky.feed.post/test"
	aggregatorDID := "did:plc:aggregator123"
	aggregator := createTestUser(aggregatorDID, "aggregator.test")
	aggregator.Aggregator = true
	_, _ = userRepo.Create(context.Background(), aggregator)

	visibleComment := createTestComment("at://did:plc:aggregator123/comment/1", aggregatorDID, "aggregator.test", postURI, postURI, 0)
	removedComment := createTestComment("at://did:plc:aggregator123/comment/2", aggregatorDID, "aggregator.test", postURI, postURI, 0)
	hide := HideReasonCommunityBan
	removedComment.HideReason = &hide

	service := NewCommentService(commentRepo, userRepo, postRepo, communityRepo, nil, nil, nil, withMockCommentFeeds(commentRepo)).(*commentService)

	result, err := service.buildThreadViews(context.Background(), []*Comment{visibleComment, removedComment}, 10, &mockRepoCommentGenerator{repo: commentRepo, sort: "hot"}, nil)
	require.NoError(t, err)
	require.Len(t, result, 2)

	require.Equal(t, visibleComment.URI, result[0].Comment.URI)
	require.NotNil(t, result[0].Comment.Author)
	assert.True(t, result[0].Comment.Author.Aggregator, "an aggregator's visible comment must carry the aggregator flag")

	require.Equal(t, removedComment.URI, result[1].Comment.URI)
	require.True(t, result[1].Comment.IsDeleted, "the removed comment must be served as a placeholder")
	require.NotNil(t, result[1].Comment.Author)
	assert.False(t, result[1].Comment.Author.Aggregator, "a placeholder must not carry the aggregator flag")
}
