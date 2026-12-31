package comments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/accountbans"
	"Coves/internal/core/blobs"
	"Coves/internal/core/communities"
	"Coves/internal/core/embeds"
	"Coves/internal/core/feedgen"
	"Coves/internal/core/posts"
	"Coves/internal/core/richtext"
	"Coves/internal/core/users"
	"Coves/internal/validation"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/rivo/uniseg"

	oauthclient "Coves/internal/atproto/oauth"
)

const (
	// DefaultRepliesPerParent defines how many nested replies to load per parent comment
	// This balances UX (showing enough context) with performance (limiting query size)
	// Can be made configurable via constructor if needed in the future
	DefaultRepliesPerParent = 5

	// commentCollection is the AT Protocol collection for comment records
	commentCollection = "social.coves.community.comment"

	// maxCommentGraphemes is the maximum length for comment content in graphemes
	maxCommentGraphemes = 10000
)

// PDSClientFactory creates PDS clients from session data.
// Used to allow injection of different auth mechanisms (OAuth for production, password for tests).
type PDSClientFactory func(ctx context.Context, session *oauth.ClientSessionData) (pds.Client, error)

// Service defines the business logic interface for comment operations
// Orchestrates repository calls and builds view models for API responses
type Service interface {
	// GetComments retrieves and builds a threaded comment tree for a post
	// Supports hot, top, and new sorting with configurable depth and pagination
	GetComments(ctx context.Context, req *GetCommentsRequest) (*GetCommentsResponse, error)

	// GetActorComments retrieves comments by a user for their profile page
	// Supports optional community filtering and cursor-based pagination
	GetActorComments(ctx context.Context, req *GetActorCommentsRequest) (*GetActorCommentsResponse, error)

	// CreateComment creates a new comment or reply
	CreateComment(ctx context.Context, session *oauth.ClientSessionData, req CreateCommentRequest) (*CreateCommentResponse, error)

	// UpdateComment updates an existing comment's content
	UpdateComment(ctx context.Context, session *oauth.ClientSessionData, req UpdateCommentRequest) (*UpdateCommentResponse, error)

	// DeleteComment soft-deletes a comment
	DeleteComment(ctx context.Context, session *oauth.ClientSessionData, req DeleteCommentRequest) error

	// GetCommentViewsByURIs returns the views of the indexed comments among
	// uris for viewerDID, keyed by URI; a URI with no indexed comment has no
	// entry. A comment whose author viewerDID has blocked has no view and is
	// in blocked instead.
	GetCommentViewsByURIs(ctx context.Context, uris []string, viewerDID string) (views map[string]*CommentView, blocked map[string]bool, err error)

	// GetActorLikes returns one page of what req.ActorDID upvoted, in vote
	// order: liked posts and, by req.Filter, liked comments each with its
	// thread's root post.
	GetActorLikes(ctx context.Context, req *GetActorLikesRequest) (*ActorLikesResponse, error)

	// SearchComments returns one page of comments matching req.Query, each
	// with its thread's root post (social.coves.feed.searchComments).
	SearchComments(ctx context.Context, req SearchCommentsRequest) (*SearchCommentsResponse, error)
}

// GetCommentsRequest defines the parameters for fetching comments
type GetCommentsRequest struct {
	Cursor     *string
	ViewerDID  *string
	PostURI    string
	ParentRkey string // Optional: record key of a comment within the post; scopes the response to its subtree
	Feed       string // Optional: at-uri of the comment generator; wins over Sort
	Sort       string
	Timeframe  string
	Depth      int
	Limit      int
}

// WithBlockChecker installs the viewer block check GetActorLikes applies to
// the authors of liked posts and of liked comments' root posts. Without one,
// GetActorLikes fails for a signed-in viewer.
func WithBlockChecker(checker posts.BlockChecker) CommentServiceOption {
	return func(s *commentService) { s.blockChecker = checker }
}

// WithFeedRegistry installs the feed generator registry GetComments resolves
// its comment generator from. GetComments fails without one.
func WithFeedRegistry(registry *feedgen.Registry) CommentServiceOption {
	return func(s *commentService) { s.feedRegistry = registry }
}

// commentsTopRKey is the one comment feed that ranks within a timeframe.
const commentsTopRKey = "comments-top"

// resolveCommentFeed returns the comment generator a getComments request is
// served by: req.Feed when set, else the comments-<sort> builtin (sort has
// been defaulted to hot). A timeframe is accepted only by comments-top.
func (s *commentService) resolveCommentFeed(req *GetCommentsRequest) (feedgen.CommentGenerator, error) {
	if s.feedRegistry == nil {
		return nil, errors.New("comment service has no feed registry configured")
	}
	feedURI := req.Feed
	if feedURI == "" {
		feedURI = s.feedRegistry.URI("comments-" + req.Sort)
	}
	builtin, ok := s.feedRegistry.Lookup(feedURI)
	if !ok {
		return nil, fmt.Errorf("%w: %s", feedgen.ErrUnknownFeed, feedURI)
	}
	if builtin.Kind != feedgen.KindComments || builtin.CommentGenerator == nil {
		return nil, fmt.Errorf("%w: feed %s does not serve comments", feedgen.ErrUnsupportedFeedScope, feedURI)
	}
	if !slices.Contains(builtin.Scopes, feedgen.ScopeThread) {
		return nil, fmt.Errorf("%w: feed %s does not support scope %q", feedgen.ErrUnsupportedFeedScope, feedURI, feedgen.ScopeThread)
	}
	if req.Timeframe != "" && feedURI != s.feedRegistry.URI(commentsTopRKey) {
		return nil, fmt.Errorf("%w: feed %s", ErrTimeframeNotSupported, feedURI)
	}
	return builtin.CommentGenerator, nil
}

// listReplies returns one page of parentURI's direct replies in generator
// order, hydrated, and the cursor for the next page (nil when there are no
// more).
func (s *commentService) listReplies(
	ctx context.Context,
	generator feedgen.CommentGenerator,
	parentURI string,
	req *GetCommentsRequest,
	viewerDID string,
) ([]*Comment, *string, error) {
	skeletonReq := feedgen.CommentSkeletonRequest{
		ViewerDID:      viewerDID,
		Parents:        []string{parentURI},
		LimitPerParent: req.Limit,
		Timeframe:      req.Timeframe,
	}
	if req.Cursor != nil {
		skeletonReq.Cursor = *req.Cursor
	}
	page, err := generator.CommentSkeleton(ctx, skeletonReq)
	if err != nil {
		return nil, nil, err
	}
	var uris []string
	var nextCursor *string
	for _, replies := range page.Replies {
		if replies.Parent != parentURI {
			continue
		}
		uris = append(uris, replies.URIs...)
		if replies.Cursor != "" {
			cursor := replies.Cursor
			nextCursor = &cursor
		}
	}
	if len(uris) == 0 {
		return []*Comment{}, nextCursor, nil
	}
	listed, err := s.commentRepo.HydrateComments(ctx, uris, viewerDID)
	if err != nil {
		return nil, nil, fmt.Errorf("hydrating comments: %w", err)
	}
	return listed, nextCursor, nil
}

// PostReader is the post-repository surface the comment service depends on, and
// it is deliberately NARROWER TO IMPLEMENT than posts.Repository: a type must
// carry the visibility-aware header lookup as well.
//
// This is a security requirement expressed in the type system. The thread header
// getComments serves is a posts read path — full title, content and admission
// context of the viewed post — so it must run the same admission predicate as
// post.get and the feeds. Requiring VisibleHeaderView directly on PostReader
// ensures any repository or decorator without it fails to compile rather than
// silently serving an ungated header.
type PostReader interface {
	posts.Repository

	// VisibleHeaderView returns the hydrated post view IFF the post is visible to
	// viewerDID under the read-path visibility predicate, and (nil, nil) when it is
	// hidden — a pending, rejected or removed admission for a viewer who is not the
	// author, a postv2 whose admission row never seeded, or a soft-deleted row.
	// The returned view is the admission-hydrated one, so status/acceptanceUri
	// survive onto the served header.
	VisibleHeaderView(ctx context.Context, uri, viewerDID string) (*posts.PostView, error)
}

// commentService implements the Service interface
// Coordinates between repository layer and view model construction
type commentService struct {
	commentRepo       Repository                    // Comment data access
	userRepo          users.UserRepository          // User lookup for author hydration
	postRepo          PostReader                    // Post lookup + the admission-aware header gate
	communityRepo     communities.Repository        // Community lookup for community hydration
	oauthClient       *oauthclient.OAuthClient      // OAuth client for PDS authentication
	oauthStore        oauth.ClientAuthStore         // OAuth session store
	logger            *slog.Logger                  // Structured logger
	pdsClientFactory  PDSClientFactory              // Optional, for testing. If nil, uses OAuth.
	lexiconValidator  *validation.LexiconValidator  // Optional; nil skips lexicon validation of written records
	communityBans     communities.CommunityBanIndex // Optional; when set, banned commenters are refused.
	communityRemovals communities.RemovalReader     // Optional; when set, comments in removed communities are refused.
	accountBans       accountbans.Reader            // Optional; when set, banned accounts are refused.
	instanceDID       string                        // This instance's moderation authority, named on restricted-account placeholders.
	feedRegistry      *feedgen.Registry             // Comment generators getComments resolves feed/sort against.
	blockChecker      posts.BlockChecker            // GetActorLikes drops posts by authors the viewer blocked; required for a signed-in viewer.
	searchRepo        SearchRepository              // SearchComments ranks matching comments; required for SearchComments.
	communityResolver CommunityResolver             // SearchComments resolves its community filter; required when one is given.
}

// NewCommentService creates a new comment service instance
// All repositories are required for proper view construction per lexicon requirements
func NewCommentService(
	commentRepo Repository,
	userRepo users.UserRepository,
	postRepo PostReader,
	communityRepo communities.Repository,
	oauthClient *oauthclient.OAuthClient,
	oauthStore oauth.ClientAuthStore,
	logger *slog.Logger,
	opts ...CommentServiceOption,
) Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &commentService{
		commentRepo:   commentRepo,
		userRepo:      userRepo,
		postRepo:      postRepo,
		communityRepo: communityRepo,
		oauthClient:   oauthClient,
		oauthStore:    oauthStore,
		logger:        logger,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// NewCommentServiceWithPDSFactory creates a comment service with a custom PDS client factory.
// This is primarily for testing with password-based authentication.
func NewCommentServiceWithPDSFactory(
	commentRepo Repository,
	userRepo users.UserRepository,
	postRepo PostReader,
	communityRepo communities.Repository,
	logger *slog.Logger,
	factory PDSClientFactory,
	opts ...CommentServiceOption,
) Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &commentService{
		commentRepo:      commentRepo,
		userRepo:         userRepo,
		postRepo:         postRepo,
		communityRepo:    communityRepo,
		logger:           logger,
		pdsClientFactory: factory,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// GetComments retrieves comments for a post with threading and pagination
// Algorithm:
// 1. Validate input parameters and apply defaults
// 2. Fetch top-level comments with specified sorting
// 3. Recursively load nested replies up to depth limit
// 4. Build view models with author info and stats
// 5. Return response with pagination cursor
func (s *commentService) GetComments(ctx context.Context, req *GetCommentsRequest) (*GetCommentsResponse, error) {
	// 1. Validate inputs and apply defaults/bounds FIRST (before expensive operations)
	if err := validateGetCommentsRequest(req); err != nil {
		return nil, fmt.Errorf("invalid request: %w", err)
	}

	// 1a. Resolve the comment generator (feed wins over sort) before any query.
	generator, err := s.resolveCommentFeed(req)
	if err != nil {
		return nil, fmt.Errorf("resolving comment feed: %w", err)
	}

	// Add timeout to prevent runaway queries with deep nesting
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// 2. Fetch post for context
	post, err := s.postRepo.GetRawIndexedRow(ctx, req.PostURI)
	if err != nil {
		// Translate post not-found errors to comment-layer errors for proper HTTP status
		if posts.IsNotFound(err) {
			return nil, ErrRootNotFound
		}
		return nil, fmt.Errorf("failed to fetch post: %w", err)
	}

	// 2a. Resolve the thread header through the read-path visibility predicate
	// (docs/POSTS.md §6.2). GetByURI is admission-blind and serves soft-deleted
	// rows, so without this the thread endpoint would hand a non-author the full
	// header — title, content, author — of a post the feeds hide. The header
	// answers as post.get does: a soft-deleted post is gone, and a post its
	// community has not admitted (a pending/removed/rejected row on any
	// collection, or a failed-seed postv2) is root-not-found to everyone but its
	// own author. The resolved view is admission-hydrated, preserving
	// status/acceptanceUri on the served header.
	postView, err := s.resolveVisibleHeader(ctx, post, req.ViewerDID)
	if err != nil {
		return nil, err
	}

	// 2b. If a parent comment rkey is provided, return only that comment's subtree
	if req.ParentRkey != "" {
		return s.getCommentSubtree(ctx, req, postView, generator)
	}

	// 3. Fetch top-level comments with pagination, in the generator's order
	var viewerDIDStr string
	if req.ViewerDID != nil {
		viewerDIDStr = *req.ViewerDID
	}
	topComments, nextCursor, err := s.listReplies(ctx, generator, req.PostURI, req, viewerDIDStr)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch top-level comments: %w", err)
	}

	// 4. Build threaded view with nested replies up to depth limit
	// This iteratively loads child comments and builds the tree structure
	threadViews, err := s.buildThreadViews(ctx, topComments, req.Depth, generator, req.ViewerDID)
	if err != nil {
		return nil, fmt.Errorf("failed to build comment threads: %w", err)
	}

	// 5. Return response with comments, post reference, and cursor
	return &GetCommentsResponse{
		Comments: threadViews,
		Post:     postView,
		Cursor:   nextCursor,
	}, nil
}

// resolveVisibleHeader returns the post view to render as the getComments thread
// header, or ErrRootNotFound when the post must not be shown to this viewer.
//
// It consults a REAL admission lookup, never the collection: an earlier gate
// inferred visibility from the URI's collection, which leaked a moderator-REMOVED
// legacy community.post (a legacy row CAN carry a removed admission — applyRemoval
// has no collection guard). VisibleHeaderView runs the same predicate as post.get
// and the feeds — admission status, pinned CID, soft-delete, and the author
// self-view branch — and returns the admission-hydrated view, so the served
// header carries status/acceptanceUri instead of a second view rebuilt from the
// raw Post (which dropped them).
//
// There is deliberately no fallback: VisibleHeaderView is required by the
// PostReader interface so every path through here is gated at compile time.
func (s *commentService) resolveVisibleHeader(ctx context.Context, post *posts.Post, viewerDID *string) (*posts.PostView, error) {
	viewer := ""
	if viewerDID != nil {
		viewer = *viewerDID
	}

	view, err := s.postRepo.VisibleHeaderView(ctx, post.URI, viewer)
	if err != nil {
		return nil, fmt.Errorf("checking post header visibility: %w", err)
	}
	if view == nil {
		return nil, ErrRootNotFound
	}
	return view, nil
}

// getCommentSubtree returns the subtree rooted at the comment identified by req.ParentRkey
// The parent comment is the sole top-level entry in the response, with descendants nested
// beneath it. Depth is relative to the parent (depth 0 = just the parent comment), sort
// applies to the subtree's children, and limit/cursor paginate the parent's direct replies.
// Backs comment permalinks and "continue this thread" for deep threads.
// A viewer who has blocked the parent's author gets ErrParentNotFound, matching the
// block filtering applied to comments in the regular thread view.
// Note: the parent is re-resolved and re-hydrated on every pagination page; this repeats
// a small amount of work per cursor request but is acceptable at current scale.
func (s *commentService) getCommentSubtree(
	ctx context.Context,
	req *GetCommentsRequest,
	postView *posts.PostView,
	generator feedgen.CommentGenerator,
) (*GetCommentsResponse, error) {
	var viewerDIDStr string
	if req.ViewerDID != nil {
		viewerDIDStr = *req.ViewerDID
	}

	// Resolve the parent comment by (post URI, rkey) via the AppView's comment index
	// Passing the viewer DID applies author-block filtering at the repository level
	parent, err := s.commentRepo.GetByRootAndRkey(ctx, req.PostURI, req.ParentRkey, viewerDIDStr)
	if err != nil {
		if errors.Is(err, ErrCommentNotFound) {
			// Distinct error name so clients can distinguish "post exists but comment doesn't"
			return nil, ErrParentNotFound
		}
		return nil, fmt.Errorf("failed to fetch parent comment: %w", err)
	}

	// Build the parent's own view (author, stats, vote state) without loading replies.
	// A deleted parent is rendered as a "[deleted]" placeholder, preserving its children.
	parentViews, err := s.buildThreadViews(ctx, []*Comment{parent}, 0, generator, req.ViewerDID)
	if err != nil {
		return nil, fmt.Errorf("failed to build parent comment view: %w", err)
	}
	parentView := parentViews[0]

	// Load the parent's direct replies with the same sorting/pagination used for
	// top-level comments, then nest deeper descendants up to the requested depth.
	var nextCursor *string
	if req.Depth > 0 {
		children, cursor, err := s.listReplies(ctx, generator, parent.URI, req, viewerDIDStr)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch subtree comments: %w", err)
		}

		nextCursor = cursor
		parentView.Replies, err = s.buildThreadViews(ctx, children, req.Depth-1, generator, req.ViewerDID)
		if err != nil {
			return nil, fmt.Errorf("failed to build subtree comment threads: %w", err)
		}
		// The response cursor paginates the parent's direct replies, so HasMore mirrors it
		parentView.HasMore = nextCursor != nil
	}

	return &GetCommentsResponse{
		Comments: []*ThreadViewComment{parentView},
		Post:     postView,
		Cursor:   nextCursor,
	}, nil
}

// buildThreadViews constructs threaded comment views with nested replies using batch loading.
//
// The tree is walked breadth-first: every comment at one depth is hydrated
// together and every reply at the next depth is fetched together, so a thread
// costs a fixed number of queries per level (replies, removals, authors) no
// matter how many comments it holds. Walking it per parent instead issues
// those queries for every comment that has replies — hundreds of serial
// round trips on a busy thread at the default depth of 10.
//
// Returns an error if loading a reply batch or a level's active removals
// fails, so callers surface a real failure instead of silently returning a
// truncated tree or unmoderated content.
func (s *commentService) buildThreadViews(
	ctx context.Context,
	comments []*Comment,
	remainingDepth int,
	generator feedgen.CommentGenerator,
	viewerDID *string,
) ([]*ThreadViewComment, error) {
	// Always return an empty slice, never nil (important for JSON serialization)
	result, err := s.buildLevelViews(ctx, comments, remainingDepth, viewerDID)
	if err != nil {
		return nil, err
	}

	var batchViewerDID string
	if viewerDID != nil {
		batchViewerDID = *viewerDID
	}

	level, levelViews := comments, result
	for depth := remainingDepth; depth > 0; depth-- {
		// Collect parent URIs that have replies. Deleted comments are included
		// so their children are still loaded under the placeholder.
		parents := make([]string, 0, len(level))
		for _, comment := range level {
			if comment.ReplyCount+comment.ExcludedReplies > 0 {
				parents = append(parents, comment.URI)
			}
		}
		if len(parents) == 0 {
			break
		}

		// Reply levels are unpaged and take no timeframe: every parent at this
		// depth is ranked in one generator call.
		repliesByParent, err := s.loadReplyLevel(ctx, generator, parents, batchViewerDID)
		if err != nil {
			// Propagate instead of returning a silently truncated tree: a transient DB
			// error must surface as a failure, not as "no replies" with HasMore=false
			return nil, fmt.Errorf("failed to batch load replies: %w", err)
		}

		// Hydrate the whole next level at once, then hand each parent its slice
		// of it in the order the repository returned.
		var nextLevel []*Comment
		for i, comment := range level {
			replies := repliesByParent[comment.URI]
			if len(replies) == 0 {
				continue
			}
			nextLevel = append(nextLevel, replies...)
			// Update HasMore based on actual reply count vs loaded count
			levelViews[i].HasMore = comment.ReplyCount+comment.ExcludedReplies > len(replies)
		}
		nextViews, err := s.buildLevelViews(ctx, nextLevel, depth-1, viewerDID)
		if err != nil {
			return nil, err
		}

		offset := 0
		for i, comment := range level {
			replies := repliesByParent[comment.URI]
			if len(replies) == 0 {
				continue
			}
			levelViews[i].Replies = nextViews[offset : offset+len(replies) : offset+len(replies)]
			offset += len(replies)
		}

		level, levelViews = nextLevel, nextViews
	}

	return result, nil
}

// loadReplyLevel ranks the direct replies of every parent at one depth with
// one generator call (DefaultRepliesPerParent each), hydrates them all with
// one HydrateComments call, and returns each parent's replies in generator
// order. A parent with no visible replies is absent from the map.
func (s *commentService) loadReplyLevel(
	ctx context.Context,
	generator feedgen.CommentGenerator,
	parents []string,
	viewerDID string,
) (map[string][]*Comment, error) {
	page, err := generator.CommentSkeleton(ctx, feedgen.CommentSkeletonRequest{
		ViewerDID:      viewerDID,
		Parents:        parents,
		LimitPerParent: DefaultRepliesPerParent,
	})
	if err != nil {
		return nil, err
	}
	var uris []string
	for _, replies := range page.Replies {
		uris = append(uris, replies.URIs...)
	}
	result := make(map[string][]*Comment, len(page.Replies))
	if len(uris) == 0 {
		return result, nil
	}
	hydrated, err := s.commentRepo.HydrateComments(ctx, uris, viewerDID)
	if err != nil {
		return nil, fmt.Errorf("hydrating replies: %w", err)
	}
	byURI := make(map[string]*Comment, len(hydrated))
	for _, comment := range hydrated {
		byURI[comment.URI] = comment
	}
	for _, replies := range page.Replies {
		for _, uri := range replies.URIs {
			if comment, found := byURI[uri]; found {
				result[replies.Parent] = append(result[replies.Parent], comment)
			}
		}
	}
	return result, nil
}

// buildLevelViews hydrates one depth of a comment thread: active moderation
// removals, active content labels and author profiles for every comment, each
// in a single batched query. A live comment carries its content labels; a
// placeholder never does. Replies
// are left for buildThreadViews to attach. remainingDepth is the depth still
// available BELOW these comments, which decides whether a comment with replies
// reports HasMore.
//
// The result is 1:1 with comments and in the same order: result[i] is the view
// of comments[i], including deleted comments (as placeholders). buildThreadViews
// depends on this to slice one hydrated level back out to each parent by
// offset, so this must never drop, merge or reorder comments.
func (s *commentService) buildLevelViews(
	ctx context.Context,
	comments []*Comment,
	remainingDepth int,
	viewerDID *string,
) ([]*ThreadViewComment, error) {
	threadViews := make([]*ThreadViewComment, 0, len(comments))
	if len(comments) == 0 {
		return threadViews, nil
	}
	commentURIs := make([]string, 0, len(comments))
	for _, comment := range comments {
		commentURIs = append(commentURIs, comment.URI)
	}
	removals, err := s.commentRepo.ActiveRemovalsByURIs(ctx, commentURIs)
	if err != nil {
		return nil, fmt.Errorf("checking active comment removals: %w", err)
	}
	contentLabels, err := s.activeContentLabels(ctx, commentURIs)
	if err != nil {
		return nil, err
	}

	// Batch fetch user data for all comment authors
	// Collect unique author DIDs to prevent duplicate queries
	authorDIDs := make([]string, 0, len(comments))
	seenDIDs := make(map[string]bool)
	for _, comment := range comments {
		if comment.DeletedAt == nil && !seenDIDs[comment.CommenterDID] {
			authorDIDs = append(authorDIDs, comment.CommenterDID)
			seenDIDs[comment.CommenterDID] = true
		}
	}

	// Fetch all users in one query to avoid N+1 problem
	private := ctx.Value(privateHydrationKey{}) != nil
	var usersByDID map[string]*users.User
	if len(authorDIDs) > 0 {
		var err error
		usersByDID, err = s.userRepo.GetByDIDs(ctx, authorDIDs)
		if err != nil {
			if private {
				return nil, fmt.Errorf("fetching comment authors: %w", err)
			}
			// Author data is optional on ordinary comment reads.
			slog.Warn("failed to batch fetch users for comment authors")
			usersByDID = make(map[string]*users.User)
		}
	} else {
		usersByDID = make(map[string]*users.User)
	}

	for _, comment := range comments {
		var commentView *CommentView
		sources := removals[comment.URI]

		// Build appropriate view based on deletion status
		hiddenFromViewer := comment.IsHiddenFromViewer(viewerDID)
		writtenDuringAccountBan := comment.HideReason != nil && *comment.HideReason == HideReasonAccountBan
		if comment.DeletedAt == nil && (comment.IsHiddenByAccountRestriction(viewerDID) || writtenDuringAccountBan) {
			// A restricted account's comment, or one it wrote during an
			// account ban (also once the ban ends), reads as removed by this
			// instance.
			sources = s.withAccountRestrictionSource(sources)
		}
		if comment.DeletedAt != nil || len(sources) > 0 || hiddenFromViewer {
			// Deleted comment - build placeholder view to preserve thread structure
			commentView = s.buildDeletedCommentView(comment)
			if hiddenFromViewer && comment.DeletedAt == nil {
				// A recorded hide reads like a moderator removal, never an author delete.
				reason := DeletionReasonModerator
				commentView.DeletionReason = &reason
			}
			if len(sources) > 0 {
				if comment.DeletedAt == nil || comment.DeletionReason == nil || *comment.DeletionReason != DeletionReasonAuthor {
					reason := DeletionReasonModerator
					commentView.DeletionReason = &reason
					commentView.DeletedAt = nil
				}
				commentView.Moderation = removedModerationView(sources)
			}
		} else {
			// Active comment - build full view with author info and stats
			commentView = s.buildCommentView(comment, usersByDID)
			// A comment can arrive before its author is indexed.
			if private && commentView.Author.Handle == "" {
				commentView.Author.Handle = syntax.HandleInvalid.String()
			}
			commentView.Moderation = labelledModerationView(contentLabels[comment.URI])
		}

		threadViews = append(threadViews, &ThreadViewComment{
			Comment: commentView,
			Replies: nil,
			HasMore: comment.ReplyCount+comment.ExcludedReplies > 0 && remainingDepth == 0,
		})
	}

	return threadViews, nil
}

// withAccountRestrictionSource returns sources plus the instance-scope source
// that attributes a restricted account's hidden comment to this instance,
// unless sources already name it. The result is a new slice; the removals map
// the caller read sources from is left unchanged.
func (s *commentService) withAccountRestrictionSource(sources []RemovalSource) []RemovalSource {
	for _, source := range sources {
		if source.ScopeKind == "instance" && source.AuthorityDID == s.instanceDID {
			return sources
		}
	}
	return append(slices.Clip(sources), RemovalSource{AuthorityDID: s.instanceDID, ScopeKind: "instance"})
}

// activeContentLabels reads the active moderator content labels of uris.
func (s *commentService) activeContentLabels(ctx context.Context, uris []string) (map[string][]ContentLabelView, error) {
	if len(uris) == 0 {
		return nil, nil
	}
	labels, err := s.commentRepo.ActiveLabelsByURIs(ctx, uris)
	if err != nil {
		return nil, fmt.Errorf("checking active comment labels: %w", err)
	}
	return labels, nil
}

// labelledModerationView is a live comment's moderation view: state clear
// with its active content labels, or nil when it has none.
func labelledModerationView(labels []ContentLabelView) *ModerationView {
	if len(labels) == 0 {
		return nil
	}
	return &ModerationView{State: "clear", ContentLabels: labels}
}

// removedModerationView attributes a comment's active removals.
func removedModerationView(sources []RemovalSource) *ModerationView {
	viewSources := make([]ModerationSourceView, 0, len(sources))
	for _, source := range sources {
		viewSources = append(viewSources, ModerationSourceView{
			AuthorityDID: source.AuthorityDID,
			Scope:        ModerationScopeView{Kind: source.ScopeKind, CommunityDID: source.CommunityDID},
		})
	}
	return &ModerationView{State: "removed", Sources: viewSources}
}

// hydrateAuthorProfile fills display name, avatar and the bridge-written origin
// display fields on an author view from an indexed user row. The avatar CID is
// transformed to an image-proxy URL against the author's own PDS (avatar_small preset,
// matching post/feed author avatars). Empty origin fields stay empty so omitempty
// drops them. nil user (author not indexed / not found) leaves the view with
// DID+handle only.
func hydrateAuthorProfile(view *posts.AuthorView, user *users.User) {
	if user == nil {
		return
	}
	if user.DisplayName != "" {
		displayName := user.DisplayName
		view.DisplayName = &displayName
	}
	if avatarURL := blobs.HydrateImageURL(blobs.GetImageURLConfig(), user.PDSURL, user.DID, user.AvatarCID, "avatar_small"); avatarURL != "" {
		view.Avatar = &avatarURL
	}
	view.Aggregator = user.Aggregator
	view.Origin = user.Origin
	view.OriginUsername = user.OriginUsername
	view.OriginSoftware = user.OriginSoftware
}

// buildCommentView converts a Comment entity to a CommentView with full metadata
// Constructs author view, stats, and references to parent post/comment
// usersByDID map contains pre-loaded user data for batch author hydration.
// The view carries no viewer state: the comment handlers populate the viewer's
// vote from the votes index.
func (s *commentService) buildCommentView(
	comment *Comment,
	usersByDID map[string]*users.User,
) *CommentView {
	// Build author view from comment data with full user hydration
	// CommenterHandle is hydrated by HydrateComments via JOIN (fallback)
	// Prefer handle from usersByDID map for consistency
	authorHandle := comment.CommenterHandle
	if user, found := usersByDID[comment.CommenterDID]; found {
		authorHandle = user.Handle
	}

	authorView := &posts.AuthorView{
		DID:    comment.CommenterDID,
		Handle: authorHandle,
	}
	hydrateAuthorProfile(authorView, usersByDID[comment.CommenterDID])

	// Build aggregated statistics
	stats := &CommentStats{
		Upvotes:    comment.UpvoteCount,
		Downvotes:  comment.DownvoteCount,
		Score:      comment.Score,
		ReplyCount: comment.ReplyCount,
	}

	// Build reference to parent post (always present)
	postRef := &CommentRef{
		URI: comment.RootURI,
		CID: comment.RootCID,
	}

	// Build reference to parent comment (only if nested)
	// Top-level comments have ParentURI == RootURI (both point to the post)
	var parentRef *CommentRef
	if comment.ParentURI != comment.RootURI {
		parentRef = &CommentRef{
			URI: comment.ParentURI,
			CID: comment.ParentCID,
		}
	}

	// Build minimal comment record to satisfy lexicon contract
	// The record field is required by social.coves.community.comment.defs#commentView
	commentRecord := s.buildCommentRecord(comment)

	// Deserialize embed from JSONB and project it into its #view shape.
	//
	// Unlike posts — which the AppView signs into the community's repo — comment
	// records live in the author's own repository, so the author's DID and PDS
	// own every blob the embed references.
	//
	// The PDS URL is best-effort: an author who is not indexed yet leaves it
	// empty. While the proxy is on that is harmless for the images embeds
	// comments can carry, because the proxy resolves the DID itself; under
	// ALLOW_UNPROXIED_MEDIA it is what leaves the embed unprojected. Any embed
	// that cannot be fully projected keeps its blob references and logs; see
	// internal/core/embeds.
	//
	// HydrateCommentView, not HydrateView: comments declare a narrower embed
	// union than posts, and the firehose applies no embed validation, so a
	// federated comment carrying a post-only embed type must not be stamped
	// with a #view type the comment union does not declare.
	//
	// ServableEmbed runs first so the view serves only proxy URLs derived from
	// blobs, the CIDs CommentImageCIDs blocks; the record keeps the stored
	// embed verbatim.
	var embed interface{}
	if comment.Embed != nil && *comment.Embed != "" {
		var storedEmbed map[string]interface{}
		if err := json.Unmarshal([]byte(*comment.Embed), &storedEmbed); err != nil {
			// Log error but don't fail request - embed is optional
			slog.Warn("failed to unmarshal embed for comment")
		} else if embedMap, servable := embeds.ServableEmbed(storedEmbed).(map[string]interface{}); servable {
			var authorPDSURL string
			if user, found := usersByDID[comment.CommenterDID]; found && user != nil {
				authorPDSURL = user.PDSURL
			}
			embeds.HydrateCommentView(embedMap, comment.CommenterDID, authorPDSURL)
			embed = embedMap
		}
	}

	commentRecord.Facets = richtext.FilterImageFacets(commentRecord.Facets, embeds.ViewImageCount(embed), len(commentRecord.Content))

	return &CommentView{
		URI:       comment.URI,
		CID:       comment.CID,
		Author:    authorView,
		Record:    commentRecord,
		Post:      postRef,
		Parent:    parentRef,
		Embed:     embed,
		CreatedAt: comment.CreatedAt.Format(time.RFC3339),
		IndexedAt: comment.IndexedAt.Format(time.RFC3339),
		Stats:     stats,

		CommunityDID: comment.CommunityDID,
	}
}

// buildDeletedCommentView creates a placeholder view for a deleted comment.
// It preserves threading structure while hiding content and profile details.
func (s *commentService) buildDeletedCommentView(comment *Comment) *CommentView {
	// Keep only the DID and the valid sentinel for an unresolvable handle.
	authorView := &posts.AuthorView{
		DID:         comment.CommenterDID,
		Handle:      "handle.invalid",
		DisplayName: nil,
		Avatar:      nil,
		Reputation:  nil,
	}

	// Build minimal stats - preserve reply count for threading indication
	stats := &CommentStats{
		Upvotes:    0,
		Downvotes:  0,
		Score:      0,
		ReplyCount: comment.ReplyCount, // Keep this to show threading
	}

	// Build reference to parent post (always present)
	postRef := &CommentRef{
		URI: comment.RootURI,
		CID: comment.RootCID,
	}

	// Build reference to parent comment (only if nested)
	var parentRef *CommentRef
	if comment.ParentURI != comment.RootURI {
		parentRef = &CommentRef{
			URI: comment.ParentURI,
			CID: comment.ParentCID,
		}
	}

	// Format deletion timestamp for frontend
	var deletedAtStr *string
	if comment.DeletedAt != nil {
		ts := comment.DeletedAt.Format(time.RFC3339)
		deletedAtStr = &ts
	}

	return &CommentView{
		URI:            comment.URI,
		CID:            comment.CID,
		Author:         authorView,
		Record:         nil, // No record for deleted comments
		Post:           postRef,
		Parent:         parentRef,
		Embed:          nil,
		CreatedAt:      comment.CreatedAt.Format(time.RFC3339),
		IndexedAt:      comment.IndexedAt.Format(time.RFC3339),
		Stats:          stats,
		Viewer:         nil, // No viewer state for deleted comments
		IsDeleted:      true,
		DeletionReason: comment.DeletionReason,
		DeletedAt:      deletedAtStr,
		CommunityDID:   comment.CommunityDID,
	}
}

// buildCommentRecord constructs a complete CommentRecord from a Comment entity
// Satisfies the lexicon requirement that commentView.record is a required field
// Deserializes JSONB fields (embed, facets, labels) for complete record
func (s *commentService) buildCommentRecord(comment *Comment) *CommentRecord {
	record := &CommentRecord{
		Type: "social.coves.community.comment",
		Reply: ReplyRef{
			Root: StrongRef{
				URI: comment.RootURI,
				CID: comment.RootCID,
			},
			Parent: StrongRef{
				URI: comment.ParentURI,
				CID: comment.ParentCID,
			},
		},
		Content:   comment.Content,
		CreatedAt: comment.CreatedAt.Format(time.RFC3339),
		Langs:     comment.Langs,
	}

	// Deserialize facets from JSONB
	if comment.ContentFacets != nil && *comment.ContentFacets != "" {
		var facets []interface{}
		if err := json.Unmarshal([]byte(*comment.ContentFacets), &facets); err != nil {
			// Log error but don't fail request - facets are optional
			slog.Warn("failed to unmarshal facets for comment record")
		} else {
			record.Facets = facets
		}
	}

	// Deserialize embed from JSONB
	if comment.Embed != nil && *comment.Embed != "" {
		var embed map[string]interface{}
		if err := json.Unmarshal([]byte(*comment.Embed), &embed); err != nil {
			// Log error but don't fail request - embed is optional
			slog.Warn("failed to unmarshal embed for comment record")
		} else {
			record.Embed = embed
		}
	}

	// Deserialize labels from JSONB
	if comment.ContentLabels != nil && *comment.ContentLabels != "" {
		var labels SelfLabels
		if err := json.Unmarshal([]byte(*comment.ContentLabels), &labels); err != nil {
			// Log error but don't fail request - labels are optional
			slog.Warn("failed to unmarshal labels for comment record")
		} else {
			record.Labels = &labels
		}
	}

	return record
}

// getPDSClient creates a PDS client from an OAuth session.
// If a custom factory was provided (for testing), uses that.
// Otherwise, uses DPoP authentication via indigo's APIClient for proper OAuth token handling.
func (s *commentService) getPDSClient(ctx context.Context, session *oauth.ClientSessionData) (pds.Client, error) {
	// Use custom factory if provided (e.g., for testing with password auth)
	if s.pdsClientFactory != nil {
		return s.pdsClientFactory(ctx, session)
	}

	// Production path: use OAuth with DPoP
	if s.oauthClient == nil || s.oauthClient.ClientApp == nil {
		return nil, fmt.Errorf("OAuth client not configured")
	}

	client, err := pds.NewFromOAuthSession(ctx, s.oauthClient.ClientApp, session)
	if err != nil {
		return nil, fmt.Errorf("failed to create PDS client: %w", err)
	}

	return client, nil
}

// checkEmbedAndImageFacets checks the embed, then the #image facets against
// it. It runs before richtext.ValidateFacets so a broken images embed (or a
// ninth image) reports InvalidEmbed or TooManyImages rather than an #image
// facet failure, and any facet carrying #image — including one whose range the
// generic check would refuse — reports InvalidImageFacet.
func (s *commentService) checkEmbedAndImageFacets(facets []interface{}, embed interface{}, contentByteLen int) error {
	if err := s.validateCommentEmbed(embed); err != nil {
		return err
	}
	embedObject, _ := embed.(map[string]interface{})
	// The error matches ErrInvalidImageFacet, which is richtext's sentinel.
	return richtext.CheckImageFacets(facets, embedObject, contentByteLen)
}

// commentContent returns the content to write into the comment record. Text is
// trimmed of surrounding whitespace. Content that is empty after trimming is
// refused with ErrContentEmpty unless the embed carries images; an image-only
// comment writes rawContent unchanged, since the lexicon requires the field.
func commentContent(rawContent string, embed interface{}) (string, error) {
	content := strings.TrimSpace(rawContent)
	if content != "" {
		return content, nil
	}
	embedObject, _ := embed.(map[string]interface{})
	if !richtext.EmbedHasImages(embedObject) {
		return "", ErrContentEmpty
	}
	return rawContent, nil
}

// CreateComment creates a new comment on a post or reply to another comment
func (s *commentService) CreateComment(ctx context.Context, session *oauth.ClientSessionData, req CreateCommentRequest) (*CreateCommentResponse, error) {
	embed, err := canonicalizeCommentEmbed(req.Embed)
	if err != nil {
		return nil, err
	}
	req.Embed = embed

	content, err := commentContent(req.Content, req.Embed)
	if err != nil {
		return nil, err
	}

	// Validate content length (max 10000 graphemes)
	if uniseg.GraphemeClusterCount(content) > maxCommentGraphemes {
		return nil, ErrContentTooLong
	}

	// Validate facets against the canonical (trimmed) content. Byte offsets are
	// only meaningful against the exact string that gets stored, so when the
	// client sent surrounding whitespace its offsets are shifted relative to the
	// trimmed content — rejecting loudly here prevents silently persisting
	// misaligned annotations into the signed PDS record.
	if len(req.Facets) > 0 && content != req.Content {
		return nil, fmt.Errorf("%w: facet byte offsets must be computed against content without leading/trailing whitespace", ErrInvalidFacets)
	}
	if err := s.checkEmbedAndImageFacets(req.Facets, req.Embed, len(content)); err != nil {
		return nil, err
	}
	if err := richtext.ValidateFacets(req.Facets, len(content)); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidFacets, err)
	}
	// Encode link targets into the `format: uri` the lexicon declares, so a
	// pasted URL containing an accented character cannot produce a record that
	// fails schema validation for anyone consuming our firehose.
	if err := richtext.NormalizeLinkURIs(req.Facets); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidFacets, err)
	}

	// Validate reply references
	if err := validateReplyRef(req.Reply); err != nil {
		return nil, err
	}

	if err := s.refuseBannedCommenter(ctx, session.AccountDID.String(), req.Reply.Parent.URI, req.Reply.Root.URI); err != nil {
		return nil, err
	}

	// Build comment record following the lexicon schema
	record := CommentRecord{
		Type:      commentCollection,
		Reply:     req.Reply,
		Content:   content,
		Facets:    req.Facets,
		Embed:     req.Embed,
		Langs:     req.Langs,
		Labels:    req.Labels,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}

	// The final record is checked against the lexicon before anything touches
	// the author's PDS, so a refused comment writes nothing.
	if err := s.validateCommentRecord(record); err != nil {
		return nil, err
	}

	// Create PDS client for this session
	pdsClient, err := s.getPDSClient(ctx, session)
	if err != nil {
		s.logger.Error("failed to create PDS client",
			"error", err,
			"commenter", session.AccountDID)
		return nil, fmt.Errorf("failed to create PDS client: %w", err)
	}

	// Generate TID for the record key
	tid := syntax.NewTIDNow(0)

	// Create the comment record on the user's PDS
	uri, cid, err := pdsClient.CreateRecord(ctx, commentCollection, tid.String(), record)
	if err != nil {
		s.logger.Error("failed to create comment on PDS",
			"error", err,
			"commenter", session.AccountDID,
			"root", req.Reply.Root.URI,
			"parent", req.Reply.Parent.URI)
		if pds.IsAuthError(err) {
			return nil, fmt.Errorf("%w: %w", ErrNotAuthorized, err)
		}
		return nil, fmt.Errorf("failed to create comment: %w", err)
	}

	s.logger.Info("comment created",
		"commenter", session.AccountDID,
		"uri", uri,
		"cid", cid,
		"root", req.Reply.Root.URI,
		"parent", req.Reply.Parent.URI)

	return &CreateCommentResponse{
		URI: uri,
		CID: cid,
	}, nil
}

// UpdateComment updates an existing comment's content
func (s *commentService) UpdateComment(ctx context.Context, session *oauth.ClientSessionData, req UpdateCommentRequest) (*UpdateCommentResponse, error) {
	// Validate URI format
	if req.URI == "" {
		return nil, ErrCommentNotFound
	}
	if !strings.HasPrefix(req.URI, "at://") {
		return nil, ErrCommentNotFound
	}

	// Extract DID and rkey from URI (at://did/collection/rkey)
	parts := strings.Split(req.URI, "/")
	if len(parts) < 5 || parts[3] != commentCollection {
		return nil, ErrCommentNotFound
	}
	did := parts[2]
	rkey := parts[4]

	// Verify ownership: URI must belong to the authenticated user
	if did != session.AccountDID.String() {
		return nil, ErrNotAuthorized
	}

	// Validate new content; the updated record takes its embed from the request.
	embed, err := canonicalizeCommentEmbed(req.Embed)
	if err != nil {
		return nil, err
	}
	req.Embed = embed

	content, err := commentContent(req.Content, req.Embed)
	if err != nil {
		return nil, err
	}

	// Validate content length (max 10000 graphemes)
	if uniseg.GraphemeClusterCount(content) > maxCommentGraphemes {
		return nil, ErrContentTooLong
	}

	// Validate facets against the canonical (trimmed) content. See CreateComment
	// for why offsets computed against untrimmed content must be rejected loudly.
	if len(req.Facets) > 0 && content != req.Content {
		return nil, fmt.Errorf("%w: facet byte offsets must be computed against content without leading/trailing whitespace", ErrInvalidFacets)
	}
	// The embed and #image facets are checked before the stored record is
	// fetched: the request's facets and embed are the edited record's, and only
	// its reply refs and createdAt come from the stored record. The merged
	// record is checked in full before it is written.
	if err := s.checkEmbedAndImageFacets(req.Facets, req.Embed, len(content)); err != nil {
		return nil, err
	}
	if err := richtext.ValidateFacets(req.Facets, len(content)); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidFacets, err)
	}
	// See CreateComment: link targets are encoded to the lexicon's uri format
	// before the edited record is signed.
	if err := richtext.NormalizeLinkURIs(req.Facets); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidFacets, err)
	}

	// Create PDS client for this session
	pdsClient, err := s.getPDSClient(ctx, session)
	if err != nil {
		s.logger.Error("failed to create PDS client",
			"error", err,
			"commenter", session.AccountDID)
		return nil, fmt.Errorf("failed to create PDS client: %w", err)
	}

	// Fetch existing record from PDS to get the reply refs (immutable)
	existingRecord, err := pdsClient.GetRecord(ctx, commentCollection, rkey)
	if err != nil {
		s.logger.Error("failed to fetch existing comment from PDS",
			"error", err,
			"uri", req.URI,
			"rkey", rkey)
		if pds.IsAuthError(err) {
			return nil, fmt.Errorf("%w: %w", ErrNotAuthorized, err)
		}
		if errors.Is(err, pds.ErrNotFound) {
			return nil, fmt.Errorf("%w: %w", ErrCommentNotFound, err)
		}
		return nil, fmt.Errorf("failed to fetch existing comment: %w", err)
	}

	// Extract reply refs from existing record (must be preserved)
	replyData, ok := existingRecord.Value["reply"].(map[string]interface{})
	if !ok {
		s.logger.Error("invalid reply structure in existing comment",
			"uri", req.URI)
		return nil, fmt.Errorf("invalid existing comment structure")
	}

	// Parse reply refs
	var reply ReplyRef
	replyJSON, err := json.Marshal(replyData)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal reply data: %w", err)
	}
	if err := json.Unmarshal(replyJSON, &reply); err != nil {
		return nil, fmt.Errorf("failed to unmarshal reply data: %w", err)
	}

	// Extract original createdAt timestamp (immutable)
	createdAt, _ := existingRecord.Value["createdAt"].(string)
	if createdAt == "" {
		createdAt = time.Now().UTC().Format(time.RFC3339)
	}

	// Build updated comment record
	updatedRecord := CommentRecord{
		Type:      commentCollection,
		Reply:     reply, // Preserve original reply refs
		Content:   content,
		Facets:    req.Facets,
		Embed:     req.Embed,
		Langs:     req.Langs,
		Labels:    req.Labels,
		CreatedAt: createdAt, // Preserve original timestamp
	}

	if err := s.validateCommentRecord(updatedRecord); err != nil {
		return nil, err
	}

	// Update the record on PDS with optimistic locking via swapRecord CID
	uri, cid, err := pdsClient.PutRecord(ctx, commentCollection, rkey, updatedRecord, existingRecord.CID)
	if err != nil {
		s.logger.Error("failed to update comment on PDS",
			"error", err,
			"uri", req.URI,
			"rkey", rkey)
		if pds.IsAuthError(err) {
			return nil, fmt.Errorf("%w: %w", ErrNotAuthorized, err)
		}
		// ErrSwapConflict is the branch that actually fires. A PDS answers a
		// stale swapRecord with HTTP 400 and "error": "InvalidSwap", not the 409
		// the lexicon documents — verified against a live PDS — so the
		// ErrConflict test alone never matched and every concurrent edit
		// surfaced as a generic failure instead of ErrConcurrentModification.
		// Both are kept: 409 remains legal, and an implementation that sends it
		// must not regress to the generic branch.
		if errors.Is(err, pds.ErrSwapConflict) || errors.Is(err, pds.ErrConflict) {
			return nil, fmt.Errorf("%w: %w", ErrConcurrentModification, err)
		}
		return nil, fmt.Errorf("failed to update comment: %w", err)
	}

	s.logger.Info("comment updated",
		"commenter", session.AccountDID,
		"uri", uri,
		"new_cid", cid,
		"old_cid", existingRecord.CID)

	return &UpdateCommentResponse{
		URI: uri,
		CID: cid,
	}, nil
}

// DeleteComment soft-deletes a comment by removing it from the user's PDS
func (s *commentService) DeleteComment(ctx context.Context, session *oauth.ClientSessionData, req DeleteCommentRequest) error {
	// Validate URI format
	if req.URI == "" {
		return ErrCommentNotFound
	}
	if !strings.HasPrefix(req.URI, "at://") {
		return ErrCommentNotFound
	}

	// Extract DID and rkey from URI (at://did/collection/rkey)
	parts := strings.Split(req.URI, "/")
	if len(parts) < 5 || parts[3] != commentCollection {
		return ErrCommentNotFound
	}
	did := parts[2]
	rkey := parts[4]

	// Verify ownership: URI must belong to the authenticated user
	if did != session.AccountDID.String() {
		return ErrNotAuthorized
	}

	// Create PDS client for this session
	pdsClient, err := s.getPDSClient(ctx, session)
	if err != nil {
		s.logger.Error("failed to create PDS client",
			"error", err,
			"commenter", session.AccountDID)
		return fmt.Errorf("failed to create PDS client: %w", err)
	}

	// Verify comment exists on PDS before deleting
	_, err = pdsClient.GetRecord(ctx, commentCollection, rkey)
	if err != nil {
		s.logger.Error("failed to verify comment exists on PDS",
			"error", err,
			"uri", req.URI,
			"rkey", rkey)
		if pds.IsAuthError(err) {
			return fmt.Errorf("%w: %w", ErrNotAuthorized, err)
		}
		if errors.Is(err, pds.ErrNotFound) {
			return fmt.Errorf("%w: %w", ErrCommentNotFound, err)
		}
		return fmt.Errorf("failed to verify comment: %w", err)
	}

	// Delete the comment record from user's PDS
	if err := pdsClient.DeleteRecord(ctx, commentCollection, rkey); err != nil {
		s.logger.Error("failed to delete comment on PDS",
			"error", err,
			"uri", req.URI,
			"rkey", rkey)
		if pds.IsAuthError(err) {
			return fmt.Errorf("%w: %w", ErrNotAuthorized, err)
		}
		return fmt.Errorf("failed to delete comment: %w", err)
	}

	s.logger.Info("comment deleted",
		"commenter", session.AccountDID,
		"uri", req.URI)

	return nil
}

// validateReplyRef validates that reply references are well-formed
func validateReplyRef(reply ReplyRef) error {
	// Validate root reference
	if reply.Root.URI == "" {
		return ErrInvalidReply
	}
	if !strings.HasPrefix(reply.Root.URI, "at://") {
		return ErrInvalidReply
	}
	if reply.Root.CID == "" {
		return ErrInvalidReply
	}

	// Validate parent reference
	if reply.Parent.URI == "" {
		return ErrInvalidReply
	}
	if !strings.HasPrefix(reply.Parent.URI, "at://") {
		return ErrInvalidReply
	}
	if reply.Parent.CID == "" {
		return ErrInvalidReply
	}

	return nil
}

// buildPostView converts a Post entity to a PostView for the comment response
// Hydrates author handle and community name per lexicon requirements
func (s *commentService) buildPostView(ctx context.Context, post *posts.Post, viewerDID *string) *posts.PostView {
	// Build author view - fetch user to get handle (required by lexicon)
	// The lexicon marks authorView.handle with format:"handle", so DIDs are invalid
	authorHandle := post.AuthorDID // Fallback if user not found
	var author *users.User
	if user, err := s.userRepo.GetByDID(ctx, post.AuthorDID); err == nil {
		author = user
		authorHandle = user.Handle
	} else {
		// Log warning but don't fail the entire request
		slog.Warn("failed to fetch user for post author", "author_did", post.AuthorDID, "error", err)
	}

	authorView := &posts.AuthorView{
		DID:    post.AuthorDID,
		Handle: authorHandle,
	}
	hydrateAuthorProfile(authorView, author)

	// Build community reference - fetch community to get name and avatar (required by lexicon)
	// The lexicon marks communityRef.name and handle as required, so DIDs alone are insufficient
	// DATA INTEGRITY: Community should always exist for posts. If missing, it indicates orphaned data.
	community, err := s.communityRepo.GetByDID(ctx, post.CommunityDID)
	if err != nil {
		// This indicates a data integrity issue: post references non-existent community
		// Log as ERROR (not warning) since this should never happen in normal operation
		slog.Error("data integrity issue - post references non-existent community",
			"post_uri", post.URI, "community_did", post.CommunityDID, "error", err)
		// Use DID as fallback for both handle and name to prevent breaking the API
		// This allows the response to be returned while surfacing the integrity issue in logs
		community = &communities.Community{
			DID:    post.CommunityDID,
			Handle: post.CommunityDID, // Fallback: use DID as handle
			Name:   post.CommunityDID, // Fallback: use DID as name
		}
	}

	// Capture handle for communityRef (required by lexicon)
	communityHandle := community.Handle

	// Determine display name: prefer DisplayName, fall back to Name, then Handle
	var communityName string
	if community.DisplayName != "" {
		communityName = community.DisplayName
	} else if community.Name != "" {
		communityName = community.Name
	} else {
		communityName = community.Handle
	}

	// Build the community avatar URL through the shared helper, which routes it
	// to the image proxy (avatar_small, matching post and feed community
	// avatars). Hand-rolling a getBlob URL here served this one avatar around
	// the proxy — the one place all media has to converge for scanning — and its
	// HTTPS-only guard silently dropped the avatar in dev, where the PDS is
	// plain HTTP.
	var avatarURL *string
	if hydrated := blobs.HydrateImageURL(blobs.GetImageURLConfig(),
		community.PDSURL, community.DID, community.AvatarCID, "avatar_small"); hydrated != "" {
		avatarURL = &hydrated
	}

	var communityOrigin *string
	if origin := community.EffectiveOrigin(); origin != "" {
		communityOrigin = &origin
	}

	communityRef := &posts.CommunityRef{
		DID:    post.CommunityDID,
		Handle: communityHandle,
		Name:   communityName,
		Avatar: avatarURL,
		Origin: communityOrigin,
	}

	// Build aggregated statistics
	stats := &posts.PostStats{
		Upvotes:      post.UpvoteCount,
		Downvotes:    post.DownvoteCount,
		Score:        post.Score,
		CommentCount: post.CommentCount,
	}

	// Build viewer state if authenticated
	var viewer *posts.ViewerState
	if viewerDID != nil {
		viewer = &posts.ViewerState{}
	}

	// Build minimal post record to satisfy lexicon contract
	// The record field is required by social.coves.community.post.get#postView
	postRecord := s.buildPostRecord(post)

	return &posts.PostView{
		URI:       post.URI,
		CID:       post.CID,
		RKey:      post.RKey,
		Author:    authorView,
		Record:    postRecord,
		Community: communityRef,
		CreatedAt: post.CreatedAt,
		IndexedAt: post.IndexedAt,
		EditedAt:  post.EditedAt,
		Stats:     stats,
		Viewer:    viewer,
	}
}

// buildPostRecord constructs a minimal PostRecord from a Post entity
// Satisfies the lexicon requirement that postView.record is a required field
//
// THE SHAPE FOLLOWS THE URI, exactly as the repository's own hydration does
// (postgres.scanPostView): the two post collections are different records rather
// than two spellings of one. An author-owned post lives in the AUTHOR's repo
// under social.coves.community.postv2 and has NO author field — its removal is
// what makes authorship unforgeable (docs/POSTS.md §3.1) — so stamping the deprecated NSID
// here would tell a client to read the authority of that URI as a community, and
// hand it a self-asserted author this AppView invented, which is precisely the
// mis-indexing §3.0 gave the successor a new NSID to prevent.
//
// It returns a map rather than a typed posts.PostRecord for the same reason:
// that struct carries a non-optional author field, so a postv2 record built from
// it would serialize one whatever this code assigned. A map lets the field be
// ABSENT, which is the only honest rendering — and it is the shape every other
// producer of postView.record already emits (postgres.scanPostView, the feed
// queries), so the two paths can no longer disagree about what a post record
// looks like.
//
// TODO: Unmarshal JSON fields (embed, facets, labels) for complete record.
func (s *commentService) buildPostRecord(post *posts.Post) map[string]interface{} {
	collection := posts.CollectionOfPostURI(post.URI)
	if !posts.IsPostCollection(collection) {
		// A URI naming neither collection is not something this AppView indexed
		// as a post, so there is no better answer than the shape every pre-flip
		// row has.
		collection = posts.LegacyPostCollection
	}

	record := map[string]interface{}{
		"$type":     collection,
		"community": post.CommunityDID,
		"createdAt": post.CreatedAt.Format(time.RFC3339),
	}
	if collection == posts.LegacyPostCollection {
		// The deprecated community-repo record DOES carry an author, and it is
		// part of what a client may verify against the community's repo.
		record["author"] = post.AuthorDID
	}
	if post.Title != nil {
		record["title"] = *post.Title
	}
	if post.Content != nil {
		record["content"] = *post.Content
	}

	// TODO: Parse JSON fields from database for complete record:
	// - Unmarshal post.Embed (*string) → record["embed"]
	// - Unmarshal post.ContentFacets (*string) → record["facets"]
	// - Unmarshal post.ContentLabels (*string) → record["labels"]

	return record
}

type privateHydrationKey struct{}

// WithPrivateHydration marks a private Saved read. Nested author lookups
// must propagate failures for retry instead of logging and serving fallbacks.
func WithPrivateHydration(ctx context.Context) context.Context {
	return context.WithValue(ctx, privateHydrationKey{}, true)
}

// GetCommentViewsByURIs returns the views of the indexed comments among uris
// for viewerDID, keyed by URI; a URI with no indexed comment has no entry. A
// deleted, removed or hidden comment gets the placeholder view a thread shows.
// A comment whose author viewerDID has blocked gets no view and is reported in
// blocked, the block rule the thread read paths apply.
func (s *commentService) GetCommentViewsByURIs(ctx context.Context, uris []string, viewerDID string) (map[string]*CommentView, map[string]bool, error) {
	views := make(map[string]*CommentView, len(uris))
	if len(uris) == 0 {
		return views, map[string]bool{}, nil
	}
	byURI, err := s.commentRepo.GetByURIsBatch(ctx, uris)
	if err != nil {
		return nil, nil, fmt.Errorf("fetching comments by URI: %w", err)
	}
	blocked, err := s.commentRepo.BlockedCommentURIs(ctx, viewerDID, uris)
	if err != nil {
		return nil, nil, fmt.Errorf("checking viewer blocks on comments: %w", err)
	}
	found := make([]*Comment, 0, len(byURI))
	for _, uri := range uris {
		if comment, ok := byURI[uri]; ok && comment != nil && !blocked[uri] {
			found = append(found, comment)
		}
	}
	var viewer *string
	if viewerDID != "" {
		viewer = &viewerDID
	}
	threadViews, err := s.buildLevelViews(ctx, found, 0, viewer)
	if err != nil {
		return nil, nil, err
	}
	for _, threadView := range threadViews {
		views[threadView.Comment.URI] = threadView.Comment
	}
	return views, blocked, nil
}

// GetActorComments retrieves comments by a user for their profile page
// Supports optional community filtering and cursor-based pagination
// Algorithm:
// 1. Validate and normalize request parameters (limit bounds)
// 2. Resolve community identifier to DID if provided
// 3. Fetch comments from repository with cursor-based pagination
// 4. Build CommentView for each comment with author info and stats
// 5. Return response with pagination cursor
func (s *commentService) GetActorComments(ctx context.Context, req *GetActorCommentsRequest) (*GetActorCommentsResponse, error) {
	// 1. Validate and normalize request
	if err := validateGetActorCommentsRequest(req); err != nil {
		return nil, fmt.Errorf("invalid request: %w", err)
	}

	// Add timeout to prevent runaway queries
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// 2. Resolve community identifier to DID if provided
	var communityDID *string
	if req.Community != "" {
		// Check if it's already a DID
		if strings.HasPrefix(req.Community, "did:") {
			communityDID = &req.Community
		} else {
			// It's a handle - resolve to DID via community repository.
			// LookupByHandle also accepts the prefix-free form clients display.
			community, err := communities.LookupByHandle(ctx, s.communityRepo, req.Community)
			if err != nil {
				// If community not found, return empty results rather than error
				// This matches behavior of other endpoints
				if errors.Is(err, communities.ErrCommunityNotFound) {
					return &GetActorCommentsResponse{
						Comments: []*CommentView{},
						Cursor:   nil,
					}, nil
				}
				return nil, fmt.Errorf("failed to resolve community: %w", err)
			}
			communityDID = &community.DID
		}
	}

	// 3. Fetch comments from repository
	//
	// The viewer DID is threaded because the community filter resolves each
	// comment's root through the read-path visibility predicate (docs/POSTS.md §6.2): it
	// decides whether a caller may see comments rooted at posts the named
	// community has not admitted. An authenticated author keeps the carve-out over
	// their own pending/rejected/removed roots; everyone else, including the
	// anonymous "" viewer, sees admitted roots only.
	var viewerDID string
	if req.ViewerDID != nil {
		viewerDID = *req.ViewerDID
	}

	repoReq := ListByCommenterRequest{
		CommenterDID: req.ActorDID,
		CommunityDID: communityDID,
		ViewerDID:    viewerDID,
		Limit:        req.Limit,
		Cursor:       req.Cursor,
	}

	dbComments, nextCursor, err := s.commentRepo.ListByCommenterWithCursor(ctx, repoReq)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch comments: %w", err)
	}

	// 4. Build CommentViews for each comment
	// Batch fetch user data for comment authors (should all be the same user, but handle consistently)
	usersByDID := make(map[string]*users.User)
	if len(dbComments) > 0 {
		// For actor comments, all comments are by the same user
		// But we still use the batch pattern for consistency with other methods
		user, err := s.userRepo.GetByDID(ctx, req.ActorDID)
		if err != nil {
			// Log error but don't fail request - user data is optional
			slog.Warn("failed to fetch user for actor", "actor_did", req.ActorDID, "error", err)
		} else if user != nil {
			usersByDID[user.DID] = user
		}
	}

	// The repository returns the author's own community-removed comments only
	// to the author; attribute those removals so the author sees why.
	commentURIs := make([]string, 0, len(dbComments))
	for _, comment := range dbComments {
		commentURIs = append(commentURIs, comment.URI)
	}
	var removals map[string][]RemovalSource
	if viewerDID == req.ActorDID && len(dbComments) > 0 {
		removals, err = s.commentRepo.ActiveRemovalsByURIs(ctx, commentURIs)
		if err != nil {
			return nil, fmt.Errorf("checking active comment removals: %w", err)
		}
	}
	contentLabels, err := s.activeContentLabels(ctx, commentURIs)
	if err != nil {
		return nil, err
	}

	// Build comment views
	commentViews := make([]*CommentView, 0, len(dbComments))
	for _, comment := range dbComments {
		commentView := s.buildCommentView(comment, usersByDID)
		if sources := removals[comment.URI]; len(sources) > 0 {
			// The author still reads the body, so its active labels stay.
			commentView.Moderation = removedModerationView(sources)
			commentView.Moderation.ContentLabels = contentLabels[comment.URI]
		} else {
			commentView.Moderation = labelledModerationView(contentLabels[comment.URI])
		}
		commentViews = append(commentViews, commentView)
	}

	// 5. Return response with comments and cursor
	return &GetActorCommentsResponse{
		Comments: commentViews,
		Cursor:   nextCursor,
	}, nil
}

// GetActorLikes page sizes: the default when a request names none, and the
// largest a request may ask for.
const (
	defaultActorLikesLimit = 50
	maxActorLikesLimit     = 100
)

// GetActorLikes returns one page of what req.ActorDID upvoted, in vote order.
// The repository page already applies the viewer's visibility rules. An item
// is dropped when it cannot be served whole: a liked post with no view or by
// an author the viewer blocked; a liked comment with no view, a placeholder
// view (deleted, removed or hidden), an author the viewer blocked, or a root
// post that is dropped by the same post rules. The page cursor is returned
// unchanged so pagination never skips the rows that follow. Any lookup
// failure, a signed-in viewer with no block checker installed, and a page row
// of an unknown kind or a comment row with no root post fail the request.
func (s *commentService) GetActorLikes(ctx context.Context, req *GetActorLikesRequest) (*ActorLikesResponse, error) {
	if req.ViewerDID != "" && s.blockChecker == nil {
		return nil, errors.New("getLikes for a signed-in viewer requires a block checker")
	}
	pageRequest := *req
	if pageRequest.Limit <= 0 {
		pageRequest.Limit = defaultActorLikesLimit
	} else if pageRequest.Limit > maxActorLikesLimit {
		pageRequest.Limit = maxActorLikesLimit
	}

	refs, cursor, err := s.commentRepo.GetLikedSubjectRefs(ctx, pageRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to get liked subject page: %w", err)
	}
	feed := make([]*LikedItem, 0, len(refs))
	if len(refs) == 0 {
		return &ActorLikesResponse{Feed: feed, Cursor: cursor}, nil
	}

	var commentURIs, postURIs []string
	for _, ref := range refs {
		switch ref.Kind {
		case LikedSubjectComment:
			if ref.RootURI == "" {
				return nil, fmt.Errorf("liked comment %s has no root post", ref.URI)
			}
			commentURIs = append(commentURIs, ref.URI)
			postURIs = append(postURIs, ref.RootURI)
		case LikedSubjectPost:
			postURIs = append(postURIs, ref.URI)
		default:
			return nil, fmt.Errorf("liked subject %s has unknown kind %q", ref.URI, ref.Kind)
		}
	}

	commentViews, _, err := s.GetCommentViewsByURIs(ctx, commentURIs, pageRequest.ViewerDID)
	if err != nil {
		return nil, fmt.Errorf("failed to hydrate liked comments: %w", err)
	}
	postViews, err := s.servablePostViews(ctx, postURIs, pageRequest.ViewerDID)
	if err != nil {
		return nil, err
	}

	for _, ref := range refs {
		switch ref.Kind {
		case LikedSubjectPost:
			if view := postViews[ref.URI]; view != nil {
				feed = append(feed, &LikedItem{Post: view})
			}
		case LikedSubjectComment:
			commentView := commentViews[ref.URI]
			rootView := postViews[ref.RootURI]
			// A comment whose author the viewer blocked has no view.
			if commentView == nil || commentView.IsDeleted || rootView == nil {
				continue
			}
			// Hydration does not resolve the comment's community; the page
			// row did.
			commentView.CommunityDID = ref.CommunityDID
			feed = append(feed, &LikedItem{Comment: commentView, Post: rootView})
		default:
			return nil, fmt.Errorf("liked subject %s has unknown kind %q", ref.URI, ref.Kind)
		}
	}

	return &ActorLikesResponse{Feed: feed, Cursor: cursor}, nil
}

// servablePostViews returns the views of the posts at uris for viewerDID,
// keyed by URI, leaving out posts with no view and, for a signed-in viewer,
// posts whose author viewerDID has blocked. GetActorLikes and SearchComments
// ensure a block checker is installed before calling it with a viewer.
func (s *commentService) servablePostViews(ctx context.Context, uris []string, viewerDID string) (map[string]*posts.PostView, error) {
	if len(uris) == 0 {
		return map[string]*posts.PostView{}, nil
	}
	views, err := s.postRepo.GetViewsByURIs(ctx, uris, viewerDID)
	if err != nil {
		return nil, fmt.Errorf("failed to hydrate posts: %w", err)
	}
	if viewerDID == "" {
		return views, nil
	}

	seen := make(map[string]struct{}, len(views))
	authorDIDs := make([]string, 0, len(views))
	for _, view := range views {
		if view == nil || view.Author == nil || view.Author.DID == "" {
			continue
		}
		if _, ok := seen[view.Author.DID]; ok {
			continue
		}
		seen[view.Author.DID] = struct{}{}
		authorDIDs = append(authorDIDs, view.Author.DID)
	}
	if len(authorDIDs) == 0 {
		return views, nil
	}
	blocked, err := s.blockChecker.AreBlocked(ctx, viewerDID, authorDIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to check viewer blocks on post authors: %w", err)
	}
	servable := make(map[string]*posts.PostView, len(views))
	for uri, view := range views {
		if view != nil && (view.Author == nil || !blocked[view.Author.DID]) {
			servable[uri] = view
		}
	}
	return servable, nil
}

// validateGetActorCommentsRequest validates and normalizes request parameters
// Applies default values and enforces bounds per API specification
func validateGetActorCommentsRequest(req *GetActorCommentsRequest) error {
	if req == nil {
		return errors.New("request cannot be nil")
	}

	// ActorDID is required
	if req.ActorDID == "" {
		return errors.New("actor DID is required")
	}

	// Validate DID format
	if !strings.HasPrefix(req.ActorDID, "did:") {
		return errors.New("invalid actor DID format")
	}

	// Apply limit defaults and bounds (1-100, default 50)
	if req.Limit <= 0 {
		req.Limit = 50
	}
	if req.Limit > 100 {
		req.Limit = 100
	}

	return nil
}

// validateGetCommentsRequest validates and normalizes request parameters
// Applies default values and enforces bounds per API specification
func validateGetCommentsRequest(req *GetCommentsRequest) error {
	if req == nil {
		return errors.New("request cannot be nil")
	}

	// Validate PostURI is present and well-formed
	if req.PostURI == "" {
		return fmt.Errorf("%w: post URI is required", ErrInvalidPostURI)
	}

	if _, err := syntax.ParseATURI(req.PostURI); err != nil {
		return fmt.Errorf("%w: invalid AT-URI format for post", ErrInvalidPostURI)
	}

	// Validate ParentRkey syntax if provided (defense-in-depth; the handler also validates)
	if req.ParentRkey != "" {
		if _, err := syntax.ParseRecordKey(req.ParentRkey); err != nil {
			return errors.New("invalid parentRkey: must be a valid record key")
		}

		// Depth 0 loads no replies, so a cursor (which paginates the parent's direct
		// replies) can never be honored — reject the combination instead of silently
		// ending the client's pagination loop
		if req.Depth == 0 && req.Cursor != nil && *req.Cursor != "" {
			return fmt.Errorf("%w: cursor cannot be combined with depth=0 for a subtree request", ErrInvalidCursor)
		}
	}

	// Apply depth defaults and bounds (0-100, default 10)
	if req.Depth < 0 {
		req.Depth = 10
	}
	if req.Depth > 100 {
		req.Depth = 100
	}

	// Apply limit defaults and bounds (1-100, default 50)
	if req.Limit <= 0 {
		req.Limit = 50
	}
	if req.Limit > 100 {
		req.Limit = 100
	}

	// Apply sort default and validate
	if req.Sort == "" {
		req.Sort = "hot"
	}

	validSorts := map[string]bool{
		"hot": true,
		"top": true,
		"new": true,
	}
	if !validSorts[req.Sort] {
		return fmt.Errorf("invalid sort: must be one of [hot, top, new], got '%s'", req.Sort)
	}

	// Validate timeframe (only applies to "top" sort)
	if req.Timeframe != "" {
		validTimeframes := map[string]bool{
			"hour":  true,
			"day":   true,
			"week":  true,
			"month": true,
			"year":  true,
			"all":   true,
		}
		if !validTimeframes[req.Timeframe] {
			return fmt.Errorf("invalid timeframe: must be one of [hour, day, week, month, year, all], got '%s'", req.Timeframe)
		}
	}

	return nil
}
