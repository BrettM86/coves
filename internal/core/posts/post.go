package posts

import (
	"encoding/json"
	"time"
)

// SelfLabels represents self-applied content labels per com.atproto.label.defs#selfLabels
// This is the structured format used in atProto for content warnings
type SelfLabels struct {
	Values []SelfLabel `json:"values"`
}

// SelfLabel represents a single label value per com.atproto.label.defs#selfLabel
// Neg is optional and negates the label when true
type SelfLabel struct {
	Neg *bool  `json:"neg,omitempty"`
	Val string `json:"val"`
}

// Post represents a post in the AppView database
// Posts are indexed from the firehose after being written to community repositories
type Post struct {
	CreatedAt     time.Time  `json:"createdAt" db:"created_at"`
	IndexedAt     time.Time  `json:"indexedAt" db:"indexed_at"`
	EditedAt      *time.Time `json:"editedAt,omitempty" db:"edited_at"`
	Embed         *string    `json:"embed,omitempty" db:"embed"`
	DeletedAt     *time.Time `json:"deletedAt,omitempty" db:"deleted_at"`
	ContentLabels *string    `json:"labels,omitempty" db:"content_labels"`
	Title         *string    `json:"title,omitempty" db:"title"`
	Content       *string    `json:"content,omitempty" db:"content"`
	ContentFacets *string    `json:"contentFacets,omitempty" db:"content_facets"`
	CID           string     `json:"cid" db:"cid"`
	CommunityDID  string     `json:"communityDid" db:"community_did"`
	RKey          string     `json:"rkey" db:"rkey"`
	URI           string     `json:"uri" db:"uri"`
	AuthorDID     string     `json:"authorDid" db:"author_did"`
	// Set by the batched raw read for content-free moderation tombstones.
	CommunityHandle string `json:"-"`
	CommunityName   string `json:"-"`
	ID              int64  `json:"id" db:"id"`
	UpvoteCount     int    `json:"upvoteCount" db:"upvote_count"`
	DownvoteCount   int    `json:"downvoteCount" db:"downvote_count"`
	Score           int    `json:"score" db:"score"`
	CommentCount    int    `json:"commentCount" db:"comment_count"`

	// Bridge-asserted origin-platform vote aggregates for federated/bridged content.
	// Populated from the record's bridgedStats field; kept separate from native votes.
	// BridgedStatsAsOf is nil when no bridgedStats have ever been applied.
	BridgedUpvoteCount   int        `json:"bridgedUpvoteCount" db:"bridged_upvote_count"`
	BridgedDownvoteCount int        `json:"bridgedDownvoteCount" db:"bridged_downvote_count"`
	BridgedStatsAsOf     *time.Time `json:"bridgedStatsAsOf,omitempty" db:"bridged_stats_as_of"`

	// Set by the batched raw read: the post's community is under an active
	// instance removal, so post.get serves it to non-authors as notFound.
	CommunityRemoved bool `json:"-"`

	// Set by the batched raw read: the post's author is account-restricted on
	// this instance, so post.get serves it to non-authors as notFound.
	AuthorRestricted bool `json:"-"`

	// Set by the batched raw read: the post's admission status in its own
	// community, "" when it has no admission row.
	CommunityStatus string `json:"-"`
}

// CreatePostRequest represents input for creating a new post
// Matches social.coves.community.post.create lexicon input schema
type CreatePostRequest struct {
	OriginalAuthor interface{}            `json:"originalAuthor,omitempty"`
	FederatedFrom  interface{}            `json:"federatedFrom,omitempty"`
	Location       interface{}            `json:"location,omitempty"`
	Title          *string                `json:"title,omitempty"`
	Content        *string                `json:"content,omitempty"`
	Embed          map[string]interface{} `json:"embed,omitempty"`
	ThumbnailURL   *string                `json:"thumbnailUrl,omitempty"`
	Labels         *SelfLabels            `json:"labels,omitempty"`
	Community      string                 `json:"community"`
	AuthorDID      string                 `json:"authorDid"`
	Facets         []interface{}          `json:"facets,omitempty"`

	// Langs and Tags are declared by the post.create lexicon and by the postv2
	// record, and were the two fields this struct did not carry — so a client
	// that sent them had them silently dropped on submission and could then set
	// them one second later with an edit, which DID honour them. Carrying them
	// here closes that asymmetry; their caps are enforced in the shared content
	// gate, so create and update bound them identically.
	Langs []string `json:"langs,omitempty"`
	Tags  []string `json:"tags,omitempty"`
}

// CreatePostResponse represents the response from creating a post
// Matches social.coves.community.post.create lexicon output schema
type CreatePostResponse struct {
	URI string `json:"uri"` // AT-URI of created post
	CID string `json:"cid"` // CID of created post

	// Status is the community's decision as of this response: PostStatusAccepted
	// when the local fast path settled it synchronously, PostStatusPending when
	// the community still owes a decision (§4.2 steps 4 and 5).
	//
	// IT IS NOT AN ERROR CHANNEL. Pending is a SUCCESS: the author's record
	// exists and is theirs whatever the community decides, and the acceptance
	// this AppView failed to write is retried idempotently by the firehose
	// engine. A client that treated pending as a failure and resubmitted would
	// be answered with its own post's URI, because the rkey is deterministic —
	// but it would also show its author an error over a post that was written.
	//
	// Omitted when empty so pre-flip clients, which have never seen the field,
	// decode a response identical to the one they used to get.
	Status string `json:"status,omitempty"`
}

// UpdatePostRequest represents input for editing an existing post.
//
// It carries the post's URI and the mutable content fields ONLY. There is
// deliberately no community field: the postv2 lexicon calls `community`
// immutable — retargeting a post means writing a new post record, and consumers
// discard an update event that changes it — so an edit that could express a
// retarget would be an edit whose only possible outcome is being ignored by
// every reader.
type UpdatePostRequest struct {
	Title   *string                `json:"title,omitempty"`
	Content *string                `json:"content,omitempty"`
	Embed   map[string]interface{} `json:"embed,omitempty"`
	Labels  *SelfLabels            `json:"labels,omitempty"`

	// Community is accepted so that a client which sends it can be REFUSED
	// rather than silently obeyed-in-part. See the type comment: it is not a
	// field an edit may change, and a request naming a different community is a
	// validation error, not a partially applied update.
	Community string `json:"community,omitempty"`

	URI    string        `json:"uri"`
	Facets []interface{} `json:"facets,omitempty"`
	Langs  []string      `json:"langs,omitempty"`
	Tags   []string      `json:"tags,omitempty"`
}

// UpdatePostResponse is the edited record's identity: the same URI it always
// had, and the NEW CID the edit committed.
type UpdatePostResponse struct {
	URI string `json:"uri"`
	CID string `json:"cid"`
}

// DeletePostRequest represents input for deleting a post
// Matches social.coves.community.post.delete lexicon input schema
type DeletePostRequest struct {
	URI string `json:"uri"` // AT-URI of the post to delete
}

// GetPostsRequest represents input for batch-fetching post views by AT-URI.
// Matches social.coves.community.post.get parameters (plus viewer context).
// URIs must be canonical DID-based AT-URIs (at://<community-did>/.../<rkey>);
// handle-based authorities are rejected (handles are mutable and would break on rename).
type GetPostsRequest struct {
	URIs      []string // 1..25 canonical DID-based post AT-URIs to hydrate
	ViewerDID string   // Optional viewer DID (from OptionalAuth) for viewer state
}

// NotFoundPost is a union member of the social.coves.community.post.get output,
// emitted when a requested URI cannot be resolved (deleted, never indexed, or an
// unresolvable/invalid authority). Matches social.coves.community.post.get#notFoundPost.
type NotFoundPost struct {
	URI      string `json:"uri"`
	NotFound bool   `json:"notFound"` // Always true (const per lexicon); discriminates the union on the wire
}

// BlockedAuthor is the minimal author info carried on a BlockedPost.
// Matches social.coves.community.post.get#blockedAuthor.
type BlockedAuthor struct {
	DID string `json:"did"`
}

// BlockedPost is a union member of the social.coves.community.post.get output, emitted
// when a found post is hidden from the viewer because the viewer has blocked its author.
// This keeps get-by-URI (permalink/cold-load) consistent with feed/timeline block
// filtering. Matches social.coves.community.post.get#blockedPost.
//
// blockedBy is always "author", and that IS a design choice: a community block
// (social.coves.community.block) is a mute of the AGGREGATE surfaces — Discover and
// the subscribed timeline today, cross-community search when it lands — enforced by
// viewerBlockFilters(…, aggregateSurface) in internal/db/postgres. Opening the
// community itself, a post permalink, or its comment thread is an explicit request and
// is honoured (Reddit/Lemmy semantics), so post.get never emits a "community" marker.
// The author feed (actor.getPosts, GetByAuthor) is likewise an explicit request for
// that author and applies neither block kind today. Moderator removals surface as
// notFoundPost / removedPost, not here. The union member keeps room for a "community"
// value in case that product decision is ever reversed; do not add it without a read
// path that emits it.
type BlockedPost struct {
	URI       string         `json:"uri"`
	Blocked   bool           `json:"blocked"` // Always true (const per lexicon); discriminates the union on the wire
	BlockedBy string         `json:"blockedBy,omitempty"`
	Author    *BlockedAuthor `json:"author,omitempty"`
}

// RemovedPost is a union member of the social.coves.community.post.get output,
// emitted when a found post has been REMOVED by its own community. It mirrors
// notFoundPost (uri + a const discriminator) and additionally carries the removal
// `code`, so a client can render "removed by moderators: rule-violation" rather
// than the blank permalink a notFoundPost would produce. A removed post is a
// tombstone the author is owed the reason for, not a post that never existed.
// Matches social.coves.community.post.defs#removedPost.
type RemovedPost struct {
	URI     string `json:"uri"`
	Removed bool   `json:"removed"` // Always true (const per lexicon); discriminates the union on the wire
	Code    string `json:"code,omitempty"`
	// Viewer carries the community moderation actions the viewer may take on
	// the removed post. Omitted when there are none.
	Viewer *RemovedPostViewerState `json:"viewer,omitempty"`
	// CommunityDID is the community that removed the post. Not serialized.
	CommunityDID string `json:"-"`
}

// RemovedPostViewerState is the viewer state on a community removal tombstone.
type RemovedPostViewerState struct {
	CommunityModeration []string `json:"communityModeration,omitempty"`
}

// RemovalSource attributes one active removal decision on a post.
type RemovalSource struct {
	AuthorityDID string
	ScopeKind    string
}

// ModerationView states served on the wire.
const (
	// ModerationViewStateClear is served with content labels. It is correct only
	// on rows already filtered by visiblePostsPredicate, which drops removed posts.
	ModerationViewStateClear = "clear"
	// ModerationViewStateRemoved is served on a removal tombstone.
	ModerationViewStateRemoved = "removed"
)

// ModerationView is a post's public removal or content-label state
// (social.coves.moderation.defs#moderationView).
type ModerationView struct {
	State         string                 `json:"state"`
	Sources       []ModerationSourceView `json:"sources,omitempty"`
	ContentLabels []ContentLabelView     `json:"contentLabels,omitempty"`
}

// ContentLabelView is one active moderator classification value
// (social.coves.moderation.defs#contentLabelView).
type ContentLabelView struct {
	Value   string                 `json:"value"`
	Sources []ModerationSourceView `json:"sources,omitempty"`
}

// ModerationSourceView attributes a removal or label (social.coves.moderation.defs#sourceView).
type ModerationSourceView struct {
	AuthorityDID string              `json:"authorityDid"`
	Scope        ModerationScopeView `json:"scope"`
}

// ModerationScopeView is a removal or label's scope (social.coves.moderation.defs#scopeView).
type ModerationScopeView struct {
	Kind         string `json:"kind"`
	CommunityDID string `json:"communityDid,omitempty"`
}

// ModeratedPost is the content-free social.coves.community.post.defs#moderatedPost
// tombstone for a post under an instance-scoped removal.
type ModeratedPost struct {
	Moderation *ModerationView           `json:"moderation"`
	Community  *CommunityRef             `json:"community,omitempty"`
	URI        string                    `json:"uri"`
	AuthorDID  string                    `json:"authorDid,omitempty"`
	Viewer     *ModeratedPostViewerState `json:"viewer,omitempty"`
	// CommunityStatus is the post's admission status in its community. Not serialized.
	CommunityStatus string `json:"-"`
}

// ModeratedPostViewerState is the viewer state on a removal tombstone. It
// carries only moderation actions: the tombstone has no content to vote on,
// save, or tag.
type ModeratedPostViewerState struct {
	Moderation          []string `json:"moderation,omitempty"`
	CommunityModeration []string `json:"communityModeration,omitempty"`
}

// MarshalJSON identifies this tombstone as the moderatedPost union member.
func (p ModeratedPost) MarshalJSON() ([]byte, error) {
	type wirePost ModeratedPost
	return json.Marshal(struct {
		Type string `json:"$type"`
		wirePost
	}{Type: "social.coves.community.post.defs#moderatedPost", wirePost: wirePost(p)})
}

// PostResult is one ordered element of a GetPosts response. Exactly one of Post,
// Blocked, Removed, Moderated, or NotFound is set: Post when visible, Blocked
// when the viewer has blocked the author, Removed when the post's own community
// removed it, Moderated when an active instance removal hides it, and NotFound
// when the URI could not be resolved or the author deleted it.
// Construct results via the result helpers so the const discriminators
// (notFound/blocked/removed == true) cannot be left unset.
type PostResult struct {
	Post      *PostView
	Blocked   *BlockedPost
	Removed   *RemovedPost
	NotFound  *NotFoundPost
	Moderated *ModeratedPost
}

// foundResult builds a found (postView) union member.
func foundResult(view *PostView) *PostResult {
	return &PostResult{Post: view}
}

// notFoundResult builds a notFoundPost union member with its const discriminator set.
func notFoundResult(uri string) *PostResult {
	return &PostResult{NotFound: &NotFoundPost{URI: uri, NotFound: true}}
}

// removedResult builds a removedPost union member with its const discriminator set,
// carrying the community's removal code so the client can explain the takedown.
func removedResult(uri, code, communityDID string) *PostResult {
	return &PostResult{Removed: &RemovedPost{URI: uri, Removed: true, Code: code, CommunityDID: communityDID}}
}

// moderatedResult builds a content-free removal tombstone from indexed metadata.
func moderatedResult(post *Post, sources []RemovalSource) *PostResult {
	viewSources := make([]ModerationSourceView, 0, len(sources))
	for _, source := range sources {
		viewSources = append(viewSources, ModerationSourceView{
			AuthorityDID: source.AuthorityDID,
			Scope:        ModerationScopeView{Kind: source.ScopeKind},
		})
	}
	result := &ModeratedPost{
		URI: post.URI, AuthorDID: post.AuthorDID, CommunityStatus: post.CommunityStatus,
		Moderation: &ModerationView{State: ModerationViewStateRemoved, Sources: viewSources},
	}
	if post.CommunityDID != "" && post.CommunityName != "" {
		result.Community = &CommunityRef{DID: post.CommunityDID, Handle: post.CommunityHandle, Name: post.CommunityName}
	}
	return &PostResult{Moderated: result}
}

// blockedByAuthorResult builds a blockedPost union member (blockedBy "author") with its
// const discriminator set.
func blockedByAuthorResult(uri, authorDID string) *PostResult {
	return &PostResult{Blocked: &BlockedPost{
		URI:       uri,
		Blocked:   true,
		BlockedBy: "author",
		Author:    &BlockedAuthor{DID: authorDID},
	}}
}

// GetPost returns the underlying PostView (nil for tombstones), satisfying the
// viewer-state enrichment helper's FeedPostProvider interface. Content-free
// results are skipped by viewer enrichment and embed transforms.
func (r *PostResult) GetPost() *PostView {
	return r.Post
}

// Member returns the single populated union member for wire encoding and true, or
// (nil, false) when the result is NOT in the valid exactly-one-member state — either
// empty (no member set) or, defensively, more than one member set. The latter would be
// an assembly bug; reporting it (rather than silently picking one by priority) is the
// whole point of this guard, so a mis-assembled result surfaces as an internal error
// instead of emitting a null or ambiguous array entry that violates the lexicon's union
// (postView | blockedPost | removedPost | moderatedPost | notFoundPost).
func (r *PostResult) Member() (interface{}, bool) {
	var member interface{}
	count := 0
	if r.Post != nil {
		member = r.Post
		count++
	}
	if r.Blocked != nil {
		member = r.Blocked
		count++
	}
	if r.Removed != nil {
		member = r.Removed
		count++
	}
	if r.Moderated != nil {
		member = r.Moderated
		count++
	}
	if r.NotFound != nil {
		member = r.NotFound
		count++
	}
	if count != 1 {
		return nil, false
	}
	return member, true
}

// PostRecord represents the actual atProto record structure written to PDS
// This is the data structure that gets stored in the community's repository
type PostRecord struct {
	OriginalAuthor interface{}            `json:"originalAuthor,omitempty"`
	FederatedFrom  interface{}            `json:"federatedFrom,omitempty"`
	Location       interface{}            `json:"location,omitempty"`
	Title          *string                `json:"title,omitempty"`
	Content        *string                `json:"content,omitempty"`
	Embed          map[string]interface{} `json:"embed,omitempty"`
	Labels         *SelfLabels            `json:"labels,omitempty"`
	Type           string                 `json:"$type"`
	Community      string                 `json:"community"`
	Author         string                 `json:"author"`
	CreatedAt      string                 `json:"createdAt"`
	Facets         []interface{}          `json:"facets,omitempty"`

	// Langs and Tags are APPENDED, and the position matters as much as the
	// fields do. This struct is what submissionFingerprint hashes, so its JSON
	// encoding is a live dedupe key: appending two `omitempty` fields leaves the
	// bytes of every submission that carries neither — which is every submission
	// on the ledger today, because create discarded both — byte-identical, and
	// therefore leaves every standing reservation valid. Inserting them earlier,
	// or without omitempty, would repartition the whole ledger. See
	// submissionFingerprint, whose comment states the rule this obeys: a field on
	// the record and not here is a field the fingerprint cannot see.
	Langs []string `json:"langs,omitempty"`
	Tags  []string `json:"tags,omitempty"`
}

// PostView represents the full view of a post with all metadata
// Matches social.coves.community.post.get#postView lexicon
// Used in feeds and get endpoints
type PostView struct {
	IndexedAt time.Time     `json:"indexedAt"`
	CreatedAt time.Time     `json:"createdAt"`
	Record    interface{}   `json:"record,omitempty"`
	Embed     interface{}   `json:"embed,omitempty"`
	Language  *string       `json:"language,omitempty"`
	EditedAt  *time.Time    `json:"editedAt,omitempty"`
	Viewer    *ViewerState  `json:"viewer,omitempty"`
	Author    *AuthorView   `json:"author"`
	Stats     *PostStats    `json:"stats,omitempty"`
	Community *CommunityRef `json:"community"`
	// Moderation carries active content labels on visible posts; absent when none apply.
	Moderation *ModerationView `json:"moderation,omitempty"`
	RKey       string          `json:"rkey"`
	CID        string          `json:"cid"`
	URI        string          `json:"uri"`

	// Status and AcceptanceURI are the per-community admission context (docs/POSTS.md §6.2),
	// populated from the visibility join. Both are additive-optional: a public
	// postView carries status "accepted" (and the acceptance URI), while an
	// author's own non-accepted post carries "pending"/"removed"/etc.; a
	// legacy/bridged row that holds no admission omits them entirely.
	Status           string            `json:"status,omitempty"`
	AcceptanceURI    string            `json:"acceptanceUri,omitempty"`
	CommunityRemoval *CommunityRemoval `json:"communityRemoval,omitempty"`

	UpvoteCount   int `json:"-"`
	DownvoteCount int `json:"-"`
	Score         int `json:"-"`
	CommentCount  int `json:"-"`
}

// CommunityRemoval is the community removal code and reason on the author's own view of a removed post.
type CommunityRemoval struct {
	Code   string `json:"code"`
	Reason string `json:"reason,omitempty"`
}

// AuthorView represents author information in post views
type AuthorView struct {
	DisplayName *string `json:"displayName,omitempty"`
	Avatar      *string `json:"avatar,omitempty"`
	Reputation  *int    `json:"reputation,omitempty"`
	DID         string  `json:"did"`
	Handle      string  `json:"handle"`

	Origin         string `json:"origin,omitempty"`
	OriginUsername string `json:"originUsername,omitempty"`
	OriginSoftware string `json:"originSoftware,omitempty"`

	Aggregator bool `json:"aggregator,omitempty"`

	// PDSURL is the author's PDS, not exposed to the API — the mirror of
	// CommunityRef.PDSURL beside it, and needed for the same reason: a postv2
	// post's blobs live in the AUTHOR's repository, so building their URLs
	// means knowing which server holds them.
	//
	// The repository query has always SELECTed this column (it hydrates the
	// author's avatar) and always dropped it here. Carrying it is what lets the
	// blob transform pick an owner per record instead of assuming every post's
	// media is the community's.
	PDSURL string `json:"-"`
}

// CommunityRef represents minimal community info in post views
type CommunityRef struct {
	Avatar         *string `json:"avatar,omitempty"`
	Origin         *string `json:"origin,omitempty"` // Instance the community lives on (hostname); clients render !name@origin
	DID            string  `json:"did"`
	Handle         string  `json:"handle"`
	Name           string  `json:"name"`
	OriginSoftware string  `json:"originSoftware,omitempty"` // Bridge-written home instance software; display only
	PDSURL         string  `json:"-"`                        // Not exposed to API, used for blob URL transformation
}

// PostStats represents aggregated statistics
type PostStats struct {
	TagCounts    map[string]int `json:"tagCounts,omitempty"`
	Upvotes      int            `json:"upvotes"`
	Downvotes    int            `json:"downvotes"`
	Score        int            `json:"score"`
	CommentCount int            `json:"commentCount"`
	ShareCount   int            `json:"shareCount,omitempty"`
}

// ViewerState represents the viewer's relationship with the post
type ViewerState struct {
	Vote     *string  `json:"vote,omitempty"`
	VoteURI  *string  `json:"voteUri,omitempty"`
	SavedURI *string  `json:"savedUri,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	// Moderation lists the moderation actions the viewer may take on the post,
	// as modlog action tokens. Omitted when there are none.
	Moderation []string `json:"moderation,omitempty"`
	// CommunityModeration lists the community moderation actions the viewer
	// may take on the post. Omitted when there are none.
	CommunityModeration []string `json:"communityModeration,omitempty"`
	Saved               *bool    `json:"saved,omitempty"`
	SaveVersion         string   `json:"saveVersion,omitempty"`
}

// Filter constants for GetAuthorPosts
const (
	FilterPostsWithReplies = "posts-with-replies"
	FilterPostsNoReplies   = "posts-no-replies"
	FilterPostsWithMedia   = "posts-with-media"
)

// GetAuthorPostsRequest represents input for fetching author's posts
// Matches social.coves.actor.getPosts lexicon input
type GetAuthorPostsRequest struct {
	ActorDID  string  // Resolved DID from actor param (handle or DID)
	Filter    string  // FilterPostsWithReplies, FilterPostsNoReplies, FilterPostsWithMedia
	Community string  // Optional community DID filter
	Limit     int     // Number of posts to return (1-100, default 50)
	Cursor    *string // Pagination cursor
	ViewerDID string  // Viewer's DID for enriching viewer state
}

// GetAuthorPostsResponse represents author posts response
// Matches social.coves.actor.getPosts lexicon output
type GetAuthorPostsResponse struct {
	Feed   []*FeedViewPost `json:"feed"`
	Cursor *string         `json:"cursor,omitempty"`
}

// FeedViewPost matches social.coves.feed.defs#feedViewPost
// Wraps a post with optional context about why it appears in a feed
type FeedViewPost struct {
	Post   *PostView   `json:"post"`
	Reason *FeedReason `json:"reason,omitempty"` // Context for why post appears in feed
	Reply  *ReplyRef   `json:"reply,omitempty"`  // Reply context if post is a reply
}

// GetPost returns the underlying PostView for viewer state enrichment
func (f *FeedViewPost) GetPost() *PostView {
	return f.Post
}

// FeedReason represents the reason a post appears in a feed
// Matches social.coves.feed.defs union type for feed context
type FeedReason struct {
	Type   string        `json:"$type"`
	Repost *ReasonRepost `json:"repost,omitempty"`
	Pin    *ReasonPin    `json:"pin,omitempty"`
}

// ReasonRepost indicates the post was reposted by another user
type ReasonRepost struct {
	By        *AuthorView `json:"by"`
	IndexedAt string      `json:"indexedAt"`
}

// ReasonPin indicates the post is pinned by the community
type ReasonPin struct {
	Community *CommunityRef `json:"community"`
}

// ReplyRef contains context about post replies
// Matches social.coves.feed.defs#replyRef
type ReplyRef struct {
	Root   *PostRef `json:"root"`
	Parent *PostRef `json:"parent"`
}

// PostRef is a minimal reference to a post (URI + CID)
// Matches social.coves.feed.defs#postRef
type PostRef struct {
	URI string `json:"uri"`
	CID string `json:"cid"`
}
