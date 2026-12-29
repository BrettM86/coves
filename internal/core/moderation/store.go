package moderation

import (
	"context"
	"time"

	"Coves/internal/core/imageproxy"
	"Coves/internal/core/labels"
	"Coves/internal/core/notifications"
)

// Action kinds, scope kinds and origins recorded on moderation actions.
const (
	ActionRemove       = "remove"
	ActionRestore      = "restore"
	ActionLabel        = "label"
	ActionRetractLabel = "retract-label"
	// ActionApplyRemoval and ActionRetractRemoval record a removal decided
	// elsewhere (a community's removal record) taking and losing effect here.
	ActionApplyRemoval   = "apply-removal"
	ActionRetractRemoval = "retract-removal"
	// ActionRemoveRole records a community role record's removal: a
	// moderator's resignation or an owner's or admin's removal of a moderator.
	ActionRemoveRole = "remove-role"
	// ActionGrantRole records a community role record being indexed: the
	// owner record a community's creation writes, or a role record written
	// outside this instance.
	ActionGrantRole = "grant-role"
	// ActionTransferOwnership records an accepted ownership offer.
	ActionTransferOwnership = "transfer-ownership"
	ActionBanServer         = "ban-server"
	ActionUnbanServer       = "unban-server"

	// LabelNSFW is the only content label value the local classification
	// procedures accept.
	LabelNSFW = "nsfw"

	ScopeInstance  = "instance"
	ScopeCommunity = "community"

	OriginLocal     = "local"
	OriginInherited = "inherited"

	// ModerationStateRemoved is the effective state of a subject with an
	// active removal decision.
	ModerationStateRemoved = "removed"

	OutcomeApplied   = "applied"
	OutcomeUnchanged = "unchanged"
)

// Action is one immutable row of the moderation action log.
type Action struct {
	ID string
	// ActorDID is the DID of the account that acted. It is "" only for system
	// actions: the subject-moved retract-removal/apply-removal pair the AppView
	// logs when a comment moves between communities' posts (Reason is
	// ReasonSubjectMoved). The database enforces this.
	ActorDID            string
	AuthorityDID        string
	ScopeKind           string
	ScopeCommunityDID   string
	SubjectURI          string
	SubjectCollection   string
	SubjectCommunityDID string
	SubjectRootURI      string `json:",omitempty"` // omitempty keeps stored idempotency result JSON (pinned in idempotency_golden_test.go) unchanged for actions without a root.
	ObservedCID         string
	Action              string
	LabelValue          string
	Reason              string
	PrivateNote         string
	ReversesActionID    string
	// ReversedActionReason is the reason of the action named by ReversesActionID,
	// read with the row rather than stored as a column. Store.ListActions must
	// populate it: it decides whether the action is hidden, and an empty value
	// reads as not hidden.
	ReversedActionReason string
	Origin               string
	CreatedAt            time.Time
	ExpiresAt            *time.Time `json:",omitempty"`
	// SubjectAccess is whether the public may know the subject exists, decided
	// when the log is read. Store.ListActions must set it on every row; the
	// service refuses a row that leaves it unset. It is read-time state, so it
	// stays out of stored idempotency results.
	SubjectAccess SubjectAccess `json:"-"`
	// ContentSnapshot is read-time state too: only Store.ListActions sets it,
	// so mutation results and stored idempotency results never carry it.
	ContentSnapshot *ContentSnapshot `json:"-"`
	// SubjectAuthorDeleted is read-time state set by Store.ListActions: the author has deleted the subject.
	// Any reader that sets ContentSnapshot must set it too, or the public log shows text the author deleted.
	SubjectAuthorDeleted bool `json:"-"`
	// SubjectRootWithheld is read-time state set by Store.ListActions: the public log must not name the
	// subject's root post, which has a hidden-reason action or is no longer indexed.
	SubjectRootWithheld bool `json:"-"`
	// SubjectKind is the kind of a DID or server subject, empty for a record
	// subject. Not serialized, so stored idempotency results keep their shape.
	SubjectKind SubjectKind `json:"-"`
	AdminActing bool        `json:",omitempty"`
	Role        string      `json:",omitempty"`
	// Automatic is set on a label the instance applied from a classification
	// result; nil for every admin action.
	Automatic *AutomaticAttribution `json:",omitempty"`
}

// SubjectKind distinguishes account, community and server actions in the log.
// Use the recorded kind even if a DID also has a communities row.
type SubjectKind string

const (
	// SubjectKindAccount marks an account ban or unban of the DID.
	SubjectKindAccount SubjectKind = "account"
	// SubjectKindCommunity marks a community removal or restore of the DID. A
	// community removal is always permanent (no expiry; migration 075 checks it).
	SubjectKindCommunity SubjectKind = "community"
	// SubjectKindServer is a local server URI rather than an AT subject.
	SubjectKindServer SubjectKind = "server"
)

// ContentSnapshot is the text of a removed subject, as indexed when it was
// removed. CapturedCID is the version it was read from.
type ContentSnapshot struct {
	Title       string
	Text        string
	LinkURL     string
	CapturedCID string
}

// SubjectAccess says whether the public log may name an action's subject.
// Removals are public by default regardless of the subject's community
// admission status: a subject is public while its own post or comment row is
// indexed (soft-deleted or not), and restricted once its row is gone (as after
// account erasure).
type SubjectAccess string

const (
	SubjectAccessPublic     SubjectAccess = "public"
	SubjectAccessRestricted SubjectAccess = "restricted"
)

// IndexedComment is the indexed comment row a mutation inspects, read under a
// share lock so consumer writes serialize against the CID check.
type IndexedComment struct {
	URI           string
	CID           string
	AuthorDeleted bool
	// OwnerDID is the repository holding the comment and its blobs.
	OwnerDID string
	// CommunityDID is the root post's community, empty when the root post is
	// not indexed.
	CommunityDID string
	// ImageCIDs are the blob CIDs of the comment's indexed image embed.
	ImageCIDs []string
	// RootURI is the post at the root of the comment's thread.
	RootURI string
	Text    string
}

// IndexedPost is the indexed post row a mutation inspects, read under a share
// lock so consumer writes serialize against the CID check.
type IndexedPost struct {
	URI           string
	CID           string
	AuthorDeleted bool
	// OwnerDID is the repository holding the post's blobs: the author for
	// postv2, the community for legacy posts.
	OwnerDID     string
	CommunityDID string
	// BlobCIDs are the canonical CIDs of the post's proxy-served blobs.
	BlobCIDs []string
	// AuthorDID is the person who wrote the post, which differs from OwnerDID
	// for legacy posts.
	AuthorDID string
	Title     string
	Text      string
	// LinkURL is the URI of an external link embed.
	LinkURL string
}

// MediaBlock suppresses Coves-served bytes of a blob. An empty OwnerDID
// blocks the CID for every owner.
type MediaBlock struct {
	OwnerDID string
	BlobCID  string
	ActionID string
}

// IdempotencyRecord is a stored mutation result bound to a request
// fingerprint, scoped to (actor DID, authority DID, key).
type IdempotencyRecord struct {
	ActorDID     string
	AuthorityDID string
	Key          string
	Fingerprint  string
	Result       MutationResult
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

// SubjectModeration is the stored moderation state of a subject.
type SubjectModeration struct {
	Version       int64
	ActiveRemoval *Action
	ActiveLabels  []Action
}

// Store persists moderation state. Mutations run inside InTransaction.
type Store interface {
	InTransaction(ctx context.Context, fn func(ctx context.Context, tx Transaction) error) error
	SubjectModeration(ctx context.Context, authorityDID, subjectURI string) (*SubjectModeration, error)
	// ListActions returns up to query.Limit actions, newest first, each with
	// ReversedActionReason and SubjectAccess populated. Under ExcludeHidden it
	// must omit every hidden action, under ExcludeInstanceLabelActions every
	// instance-scope action whose kind is in PublicExcludedActions, and under ExcludeRestricted every
	// action whose subject is not SubjectAccessPublic; the service fails closed
	// if any of them comes back.
	ListActions(ctx context.Context, query ActionListQuery) ([]Action, error)
}

// ActionListQuery selects a page of the action log, newest first.
type ActionListQuery struct {
	// Limit is the page size plus one look-ahead row, which tells the service
	// whether a next page exists.
	Limit             int
	Before            *ActionKey
	SubjectURI        string
	SubjectCollection string
	Action            string
	Origin            string
	AuthorityDID      string
	ActorDID          string
	CommunityDID      string
	ActionID          string
	Since             *time.Time
	Until             *time.Time
	ExcludeHidden     bool
	// ExcludeRestricted omits every action whose subject is restricted.
	ExcludeRestricted bool
	// ExcludeInstanceLabelActions omits every instance-scope action whose kind
	// is in PublicExcludedActions.
	ExcludeInstanceLabelActions bool
	// ServerAuthorityDID is set only for the local instance's admin log.
	ServerAuthorityDID string
}

// ActionKey is an action log position: rows strictly older than it follow.
type ActionKey struct {
	CreatedAt time.Time
	ID        string
}

// Notification reasons of moderation outcome notifications (wire strings).
const (
	NotificationReasonContentLabeled = "contentLabeled"
	NotificationReasonAppealResolved = "appealResolved"
)

// Appeal outcomes an appealResolved notification carries.
const (
	AppealOutcomeGranted = "granted"
	AppealOutcomeDenied  = "denied"
)

// ModerationNotification is a moderation outcome notification row: an
// appealResolved one a moderation transaction writes, or the row
// NotifyModerationOutcome maps a change to.
type ModerationNotification struct {
	Reason                                                           string
	EventID                                                          string
	RecipientDID, SubjectURI, SubjectCID, RootPostURI, AppealOutcome string
	// Detail is stored as the row's moderation_detail; the zero value stores
	// NULL (contentLabeled, appealResolved).
	Detail notifications.ModerationDetail
}

// GrantedAppeal is an appeal ResolveGrantedAppeals resolved as granted.
type GrantedAppeal struct {
	ID           int64
	AppellantDID string
}

// Transaction is the set of operations a mutation performs atomically.
type Transaction interface {
	// LockActor serializes idempotency admission for one actor.
	LockActor(ctx context.Context, actorDID string) error
	// LiveIdempotencyRecord returns the unexpired record for the key, or nil.
	LiveIdempotencyRecord(ctx context.Context, actorDID, authorityDID, key string, now time.Time) (*IdempotencyRecord, error)
	CountLiveIdempotencyKeys(ctx context.Context, actorDID string, now time.Time) (int, error)
	// SaveIdempotencyRecord stores the record, replacing an expired one.
	SaveIdempotencyRecord(ctx context.Context, record IdempotencyRecord) error
	// LockSubject locks the subject's version row, creating it at 0.
	LockSubject(ctx context.Context, subjectURI string) (int64, error)
	// AccountSubjectFacts reads did's account activity and indexed community row. Call after LockSubject on at://<did>.
	AccountSubjectFacts(ctx context.Context, did string) (AccountSubjectFacts, error)
	// ReadIndexedComment returns ErrSubjectNotIndexed for a never-indexed URI.
	ReadIndexedComment(ctx context.Context, subjectURI string) (*IndexedComment, error)
	// ReadIndexedPost returns ErrSubjectNotIndexed for a never-indexed URI.
	ReadIndexedPost(ctx context.Context, subjectURI string) (*IndexedPost, error)
	// GetAction returns ErrDecisionNotFound for an unknown id.
	GetAction(ctx context.Context, actionID string) (*Action, error)
	// ActiveRemoval returns the active removal action, or nil.
	ActiveRemoval(ctx context.Context, authorityDID, subjectURI string) (*Action, error)
	// ActiveLabels returns active instance-scope label actions, ordered by value.
	ActiveLabels(ctx context.Context, authorityDID, subjectURI string) ([]Action, error)
	InsertAction(ctx context.Context, action Action) (*Action, error)
	// AutomaticLabelActionExists reports whether an automatic label action
	// from classification result resultID observed observedCID.
	AutomaticLabelActionExists(ctx context.Context, resultID int64, observedCID string) (bool, error)
	// InstanceLabelRetractedAt reports whether authorityDID retracted, at
	// instance scope, an nsfw label on subjectURI while the indexed CID was
	// cid (the retraction's observed CID).
	InstanceLabelRetractedAt(ctx context.Context, authorityDID, subjectURI, cid string) (bool, error)
	// SubjectMarkedNSFW reports whether the indexed post or comment at
	// subjectURI is self-labelled nsfw (a content_labels value "nsfw" whose
	// neg is absent or false) or belongs to a community whose content warnings include
	// "nsfw". A comment's community is its root post's; the root post's own
	// self-label does not mark the comment. An unindexed URI is not marked.
	SubjectMarkedNSFW(ctx context.Context, subjectURI string) (bool, error)
	// ResolveGrantedAppeals resolves the open appeals of the label action
	// labelActionID as granted by adminDID at now through the retraction
	// retractActionID.
	ResolveGrantedAppeals(ctx context.Context, labelActionID, retractActionID, adminDID string, now time.Time) ([]GrantedAppeal, error)
	// NotifyModerationOutcome writes the notification the committed change
	// produces, if any, in the mutation's transaction.
	NotifyModerationOutcome(ctx context.Context, change notifications.ModerationChange) error
	// WriteModerationNotification writes an appealResolved notification in
	// the mutation's transaction. Other outcomes go through
	// NotifyModerationOutcome.
	WriteModerationNotification(ctx context.Context, n ModerationNotification) error
	// InsertContentSnapshot stores the snapshot of a removal's subject,
	// written by authorDID, keyed to the removal's action.
	InsertContentSnapshot(ctx context.Context, actionID, authorDID string, snapshot ContentSnapshot) error
	// DeleteSubjectContentSnapshots deletes the snapshots of every action on subjectURI.
	DeleteSubjectContentSnapshots(ctx context.Context, subjectURI string) error
	SetRemovalDecision(ctx context.Context, authorityDID, subjectURI, actionID string, active bool) error
	// SetLabelDecision changes the instance-scope label decision for
	// (authorityDID, subjectURI, value). With active true it activates the
	// decision keyed to actionID, inserting it or reactivating an inactive row,
	// and fails if the decision is already active. With active false it
	// deactivates exactly one active decision whose action is actionID, and
	// fails if there is none.
	SetLabelDecision(ctx context.Context, authorityDID, subjectURI, value, actionID string, active bool) error
	SetSubjectVersion(ctx context.Context, subjectURI string, version int64) error
	// InsertLabel signs and stores the label a decision publishes. It takes
	// the label allocation lock, held to commit so labels commit in seq order,
	// and assigns cts under it.
	InsertLabel(ctx context.Context, issue labels.Issue) error
	InsertMediaBlocks(ctx context.Context, blocks []MediaBlock) error
	DeactivateMediaBlocks(ctx context.Context, actionID string) error
	RecordCDNPurgeTargets(ctx context.Context, blobs []imageproxy.BlockedBlob) error
	// RependCDNPurgeTargets re-pends every recorded CDN purge target of each
	// CID, pending or completed, bumping its generation and claim so an
	// in-flight attempt sent before this transaction commits cannot complete
	// it. It returns the targets it re-pended. An every-owner block activation
	// calls it so each already-recorded owner is purged again exactly once per
	// activation.
	RependCDNPurgeTargets(ctx context.Context, cids []string) ([]imageproxy.BlockedBlob, error)
	// IsHostedCommunity reports whether this AppView holds the community's PDS
	// credentials (a communities row with a PDS refresh token). It never
	// consults hosted_by_did.
	IsHostedCommunity(ctx context.Context, communityDID string) (bool, error)
	// RequireCommunityRecordRemoval makes the row for (write.CommunityDID,
	// write.SubjectURI) desire a removal owned by write.RemovalActionID,
	// inserting it or taking it over, bumping its generation and making it
	// pending and due now. What the row records about the repo (every
	// attempt progress field CommunityRecordWriteStore persists) is kept, and
	// so is the claim.
	RequireCommunityRecordRemoval(ctx context.Context, write CommunityRecordWrite) error
	// RequestCommunityRecordRestore makes the row desire a restore, pinning
	// acceptanceCID (empty for a comment), only when the row's
	// RemovalActionID is removalActionID; it bumps the generation and makes
	// the row pending and due now. It reports whether it changed a row.
	RequestCommunityRecordRestore(ctx context.Context, communityDID, subjectURI, removalActionID, acceptanceCID string) (bool, error)
}

// MediaPurger removes cached bytes of newly blocked blobs.
type MediaPurger interface {
	PurgeOwnerBlob(ctx context.Context, ownerDID, blobCID string) error
	PurgeBlob(ctx context.Context, blobCID string) error
}
