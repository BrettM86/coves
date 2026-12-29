package comments

import (
	"time"
)

// Deletion reason constants
const (
	DeletionReasonAuthor    = "author"    // User deleted their own comment
	DeletionReasonModerator = "moderator" // Community moderator removed the comment
)

// HideReasonCommunityBan marks a comment (or vote) recorded hidden at index
// time because a community ban on its author was in force then. A ban-hidden
// comment is served as a placeholder in threads and left out of its author's
// activity for everyone but the author.
const HideReasonCommunityBan = "community_ban"

// HideReasonAccountBan marks a comment (or vote) recorded hidden at index time
// because an instance account ban on its author was in force then. It hides
// like HideReasonCommunityBan, and stays after the ban is lifted or lapses.
const HideReasonAccountBan = "account_ban"

// Comment represents a comment in the AppView database
// Comments are indexed from the firehose after being written to user repositories
type Comment struct {
	IndexedAt       time.Time  `json:"indexedAt" db:"indexed_at"`
	CreatedAt       time.Time  `json:"createdAt" db:"created_at"`
	ContentFacets   *string    `json:"contentFacets,omitempty" db:"content_facets"`
	DeletedAt       *time.Time `json:"deletedAt,omitempty" db:"deleted_at"`
	DeletionReason  *string    `json:"deletionReason,omitempty" db:"deletion_reason"`
	DeletedBy       *string    `json:"deletedBy,omitempty" db:"deleted_by"`
	HideReason      *string    `json:"hideReason,omitempty" db:"hide_reason"`
	ContentLabels   *string    `json:"labels,omitempty" db:"content_labels"`
	Embed           *string    `json:"embed,omitempty" db:"embed"`
	CommenterHandle string     `json:"commenterHandle,omitempty" db:"-"`
	CommenterDID    string     `json:"commenterDid" db:"commenter_did"`
	ParentURI       string     `json:"parentUri" db:"parent_uri"`
	ParentCID       string     `json:"parentCid" db:"parent_cid"`
	Content         string     `json:"content" db:"content"`
	RootURI         string     `json:"rootUri" db:"root_uri"`
	URI             string     `json:"uri" db:"uri"`
	RootCID         string     `json:"rootCid" db:"root_cid"`
	CID             string     `json:"cid" db:"cid"`
	RKey            string     `json:"rkey" db:"rkey"`
	Langs           []string   `json:"langs,omitempty" db:"langs"`
	ID              int64      `json:"id" db:"id"`
	UpvoteCount     int        `json:"upvoteCount" db:"upvote_count"`
	DownvoteCount   int        `json:"downvoteCount" db:"downvote_count"`
	Score           int        `json:"score" db:"score"`
	ReplyCount      int        `json:"replyCount" db:"reply_count"`

	// Bridge-asserted origin-platform vote aggregates for federated/bridged content.
	// Populated from the record's bridgedStats field; kept separate from native votes.
	// BridgedStatsAsOf is nil when no bridgedStats have ever been applied.
	BridgedUpvoteCount   int        `json:"bridgedUpvoteCount" db:"bridged_upvote_count"`
	BridgedDownvoteCount int        `json:"bridgedDownvoteCount" db:"bridged_downvote_count"`
	BridgedStatsAsOf     *time.Time `json:"bridgedStatsAsOf,omitempty" db:"bridged_stats_as_of"`

	// ExcludedReplies are placeholders that still link to descendants but
	// must not contribute to the public reply count.
	ExcludedReplies int `json:"-" db:"-"`

	// CommenterRestricted is true when the commenter's account is restricted
	// on this instance at read time (an in-force instance account ban). It is
	// read, never stored, and set only by the thread reads (replies by parent
	// and the permalink anchor).
	CommenterRestricted bool `json:"-" db:"-"`

	// CommunityDID is the community of the indexed post the comment's parent
	// chain reaches, "" while the chain does not resolve. It is read, never
	// stored, and set by the thread reads and the actor comment read.
	CommunityDID string `json:"-" db:"-"`
}

// CommentRecord represents the atProto record structure indexed from Jetstream
// This is the data structure that gets stored in the user's repository
// Matches social.coves.community.comment lexicon
type CommentRecord struct {
	Embed     interface{}   `json:"embed,omitempty"`
	Labels    *SelfLabels   `json:"labels,omitempty"`
	Reply     ReplyRef      `json:"reply"`
	Type      string        `json:"$type"`
	Content   string        `json:"content"`
	CreatedAt string        `json:"createdAt"`
	Facets    []interface{} `json:"facets,omitempty"`
	Langs     []string      `json:"langs,omitempty"`
}

// ReplyRef represents the threading structure from the comment lexicon
// Root always points to the original post, parent points to the immediate parent
type ReplyRef struct {
	Root   StrongRef `json:"root"`
	Parent StrongRef `json:"parent"`
}

// StrongRef represents a strong reference to a record (URI + CID)
// Matches com.atproto.repo.strongRef
type StrongRef struct {
	URI string `json:"uri"`
	CID string `json:"cid"`
}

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

// ListByCommenterRequest defines the parameters for fetching a user's comments
// Used by social.coves.actor.getComments endpoint
type ListByCommenterRequest struct {
	CommenterDID string  // Required: DID of the commenter
	CommunityDID *string // Optional: filter to comments in a specific community
	// ViewerDID is the AUTHENTICATED caller's DID ("" for an anonymous read), and
	// it is a security parameter rather than a personalization one: the community
	// filter resolves each comment's root through the read-path visibility
	// predicate, where the viewer unlocks the author's own carve-out over their
	// pending / rejected / removed posts (docs/POSTS.md §6.2). It MUST come from the auth
	// middleware — never from a query parameter — or any caller can read any
	// author's unadmitted content.
	ViewerDID string
	Limit     int     // Max comments to return (1-100)
	Cursor    *string // Pagination cursor from previous response
}

// IsHiddenFromViewer reports whether a thread serves the comment to viewerDID
// as a placeholder because of its recorded hide reason. A community-ban or
// account-ban hide applies to every viewer. Any other recorded reason (a ban check still
// pending, possibly for good) fails closed: only the author sees the comment.
func (c *Comment) IsHiddenFromViewer(viewerDID *string) bool {
	if c.HideReason == nil {
		return false
	}
	if *c.HideReason == HideReasonCommunityBan || *c.HideReason == HideReasonAccountBan {
		return true
	}
	return viewerDID == nil || *viewerDID != c.CommenterDID
}

// IsHiddenByAccountRestriction reports whether a thread serves the comment to
// viewerDID as a placeholder because its commenter's account is restricted.
// The commenter still sees its own comment; every other viewer, signed in or
// not, gets the placeholder until the restriction ends.
func (c *Comment) IsHiddenByAccountRestriction(viewerDID *string) bool {
	return c.CommenterRestricted && (viewerDID == nil || *viewerDID != c.CommenterDID)
}
