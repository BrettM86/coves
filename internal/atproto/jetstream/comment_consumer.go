package jetstream

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"Coves/internal/atproto/embedblobs"
	"Coves/internal/atproto/utils"
	"Coves/internal/core/blobreferences"
	"Coves/internal/core/classification"
	"Coves/internal/core/comments"
	"Coves/internal/core/embeds"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/internal/core/richtext"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"

	"github.com/lib/pq"
	"github.com/rivo/uniseg"
)

// Constants for comment validation and processing
const (
	// CommentCollection is the lexicon collection identifier for comments
	CommentCollection = "social.coves.community.comment"

	// ATProtoScheme is the URI scheme for atProto AT-URIs
	ATProtoScheme = "at://"

	// MaxCommentContentBytes is the comment content byte limit (lexicon maxLength)
	MaxCommentContentBytes = 100000

	// MaxCommentContentGraphemes is the comment content grapheme limit (lexicon maxGraphemes)
	MaxCommentContentGraphemes = 10000
)

// CommentEventConsumer consumes comment-related events from Jetstream
// Handles CREATE, UPDATE, and DELETE operations for social.coves.community.comment
type CommentEventConsumer struct {
	identityRefreshFailures *identityRefreshFailureDebounce
	serverIdentity          users.UserService
	commentRepo             comments.Repository
	db                      *sql.DB // Direct DB access for atomic count updates
	// bridgeTrust gates whether a comment's user repo may assert bridgedStats.
	// nil means default-deny (bridgedStats are ignored for every comment).
	bridgeTrust     *BridgeTrust
	mediaReconciler MediaReconciler
	// notifications writes reply and mention notifications, removes an author-deleted
	// comment's notifications and repoints its upvote groups, all inside the event's
	// transaction. nil means notifications are neither written nor removed.
	notifications notifications.Repository
	// communityRemovals applies community removals held for a newly indexed
	// comment. nil disables that path.
	communityRemovals moderation.CommunityCommentRemovalStore
	// communityContentLabels applies community marks held for a newly indexed
	// comment. nil disables that path.
	communityContentLabels moderation.CommunityContentLabelStore
	// now is the Coves clock read when a comment is classified against the
	// community ban history.
	now func() time.Time
	// accountBanAuthorityDID is the instance whose in-force account bans hide
	// a comment at index time and suppress its edit fan-out. Empty applies no
	// account ban.
	accountBanAuthorityDID string
	// nil disables blob reference writes.
	blobReferences blobreferences.Repository
	// classificationEnqueuer queues a classification job, under
	// classificationEvaluation, in the transaction that indexes or edits a
	// comment. nil disables classification enqueueing.
	classificationEnqueuer   ClassificationEnqueuer
	classificationEvaluation classification.Evaluation
}

// CommentEventConsumerOption configures optional CommentEventConsumer behaviour.
type CommentEventConsumerOption func(*CommentEventConsumer)

// MediaReconciler blocks images introduced on removed comments or posts.
// ReconcileIncomingTx covers incoming content the consumer does not index,
// because the stored row cannot name its blobs.
type MediaReconciler interface {
	ReconcileTx(ctx context.Context, tx *sql.Tx, subjectURI string) ([]moderation.MediaBlock, error)
	ReconcileIncomingTx(ctx context.Context, tx *sql.Tx, subjectURI, ownerDID string, blobCIDs []string) ([]moderation.MediaBlock, error)
	Purge(ctx context.Context, blocks []moderation.MediaBlock)
}

// WithCommentMediaReconciler reconciles media blocks when a removed comment is rewritten.
func WithCommentMediaReconciler(reconciler MediaReconciler) CommentEventConsumerOption {
	return func(c *CommentEventConsumer) { c.mediaReconciler = reconciler }
}

// commitCommentWrite reconciles the indexed embed within the write transaction;
// cached bytes are purged only after both the comment and its blocks commit.
func (c *CommentEventConsumer) commitCommentWrite(ctx context.Context, tx *sql.Tx, uri string) error {
	return commitMediaWrite(ctx, tx, uri, c.mediaReconciler, "comment")
}

// commitMediaWrite reconciles newly indexed media before committing the content
// and its blocks together, then purges cached copies only after a successful commit.
func commitMediaWrite(ctx context.Context, tx *sql.Tx, uri string, reconciler MediaReconciler, kind string) error {
	var blocks []moderation.MediaBlock
	if reconciler != nil {
		var err error
		blocks, err = reconciler.ReconcileTx(ctx, tx, uri)
		if err != nil {
			return fmt.Errorf("reconcile %s media: %w", kind, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if reconciler != nil {
		reconciler.Purge(ctx, blocks)
	}
	return nil
}

// commitIncomingCommentMedia blocks, for the commenter only, the images of an
// incoming comment record the consumer does not index, when the comment has an
// active removal. It commits tx unless reconciliation fails, and purges cached
// copies only after the blocks commit.
func (c *CommentEventConsumer) commitIncomingCommentMedia(ctx context.Context, tx *sql.Tx, uri, commenterDID string, blobCIDs []string) error {
	if c.mediaReconciler == nil || len(blobCIDs) == 0 {
		return tx.Commit()
	}
	blocks, err := c.mediaReconciler.ReconcileIncomingTx(ctx, tx, uri, commenterDID, blobCIDs)
	if err != nil {
		return fmt.Errorf("reconcile incoming comment media: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.mediaReconciler.Purge(ctx, blocks)
	return nil
}

// incomingCommentImageCIDs returns the image CIDs of a serialized incoming
// comment embed. A malformed embed has no served images to block.
func incomingCommentImageCIDs(embed *string) []string {
	if embed == nil {
		return nil
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal([]byte(*embed), &decoded); err != nil {
		return nil
	}
	return embeds.CommentImageCIDs(decoded)
}

// WithCommentBridgeTrust installs the provenance gate that decides which user repos may
// assert bridgedStats on their comments. Without it, bridgedStats are default-denied.
func WithCommentBridgeTrust(bt *BridgeTrust) CommentEventConsumerOption {
	return func(c *CommentEventConsumer) { c.bridgeTrust = bt }
}

// WithCommentNotifications makes the consumer write reply and mention notifications for
// the comments it indexes and remove or repoint them when an author deletes or
// re-creates a comment.
func WithCommentNotifications(repository notifications.Repository) CommentEventConsumerOption {
	return func(c *CommentEventConsumer) { c.notifications = repository }
}

// NotificationsWired reports whether the consumer maintains comment notifications.
func (c *CommentEventConsumer) NotificationsWired() bool { return c.notifications != nil }

// ErasureGated reports whether comment events from erased accounts are dropped.
// The gate rides on the notifications repository's or the classification
// enqueuer's ErasureGateTx, which reads the erasure marker under the shared
// erasure lock inside the write transaction, so it is active exactly when
// either is wired.
func (c *CommentEventConsumer) ErasureGated() bool {
	return c.notifications != nil || c.classificationEnqueuer != nil
}

// commenterErasureGateTx takes commenterDID's shared erasure lock in tx and
// reports whether the account is erased, through the notifications repository
// or, when only classification is wired, the classification enqueuer. With
// neither wired it reports false.
func (c *CommentEventConsumer) commenterErasureGateTx(ctx context.Context, tx *sql.Tx, commenterDID string) (bool, error) {
	if c.notifications != nil {
		return c.notifications.ErasureGateTx(ctx, tx, commenterDID)
	}
	if c.classificationEnqueuer != nil {
		return c.classificationEnqueuer.ErasureGateTx(ctx, tx, commenterDID)
	}
	return false, nil
}

// WithCommentBlobReferences indexes the blobs served by an indexed comment embed.
func WithCommentBlobReferences(repository blobreferences.Repository) CommentEventConsumerOption {
	return func(c *CommentEventConsumer) { c.blobReferences = repository }
}

// BlobReferencesWired reports whether the consumer writes blob references.
func (c *CommentEventConsumer) BlobReferencesWired() bool { return c.blobReferences != nil }

// replaceCommentBlobReferences extracts references from the serialized embed
// written to the comment row in this transaction.
func (c *CommentEventConsumer) replaceCommentBlobReferences(ctx context.Context, tx *sql.Tx, ownerDID, subjectURI string, storedEmbed *string) error {
	var embed map[string]interface{}
	if storedEmbed != nil {
		if err := json.Unmarshal([]byte(*storedEmbed), &embed); err != nil {
			return fmt.Errorf("decode stored comment embed: %w", err)
		}
	}
	if err := c.blobReferences.ReplaceSubjectTx(ctx, tx, ownerDID, subjectURI, embedblobs.CommentReferences(embed)); err != nil {
		return fmt.Errorf("replace comment blob references: %w", err)
	}
	return nil
}

// lockCommentRootLifecycle takes the erasure and root locks before content
// rows. Resurrection also locks the stored root, since deletion can still be
// sweeping that thread. A missing root is allowed; only a durable marker stops
// publishing. The marker read follows the lock wait in its own statement so a
// READ COMMITTED transaction sees a deletion that committed while it waited.
func (c *CommentEventConsumer) lockCommentRootLifecycle(ctx context.Context, tx *sql.Tx, actorDID, uri, incomingRootURI string) (bool, error) {
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared("+postgres.ErasureLockKeySQL+")", actorDID); err != nil {
		return false, fmt.Errorf("lock comment actor against erasure: %w", err)
	}
	var storedRootURI string
	err := tx.QueryRowContext(ctx, `SELECT root_uri FROM comments WHERE uri = $1`, uri).Scan(&storedRootURI)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read comment root before lifecycle lock: %w", err)
	}
	if incomingRootURI == "" {
		incomingRootURI = storedRootURI
	}
	if err := postgres.LockPostRootLifecyclesTx(ctx, tx, []string{storedRootURI, incomingRootURI}, true); err != nil {
		return false, err
	}
	var deleted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM deleted_community_post_roots WHERE root_uri = $1
	)`, incomingRootURI).Scan(&deleted); err != nil {
		return false, fmt.Errorf("check deleted community root: %w", err)
	}
	return deleted, nil
}

// BridgeTrustWired reports whether the consumer holds a bridge trust gate.
func (c *CommentEventConsumer) BridgeTrustWired() bool { return c.bridgeTrust != nil }

// NewCommentEventConsumer creates a new Jetstream consumer for comment events
func NewCommentEventConsumer(
	commentRepo comments.Repository,
	db *sql.DB,
	opts ...CommentEventConsumerOption,
) *CommentEventConsumer {
	c := &CommentEventConsumer{
		identityRefreshFailures: newIdentityRefreshFailureDebounce(0),
		commentRepo:             commentRepo,
		db:                      db,
		now:                     time.Now,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// RevGated reports whether this consumer applies the per-record rev gate; always true
// for comments (gating is hardwired via c.db). main.go checks this at boot to refuse
// multi-feed operation with an ungated consumer.
func (c *CommentEventConsumer) RevGated() bool { return true }

// commenterBridged screens a comment that carries
// bridgedStats or will be enqueued for classification, and false without a
// lookup otherwise.
func (c *CommentEventConsumer) commenterBridged(ctx context.Context, repoDID string, hasBridgedStats bool) bool {
	if !hasBridgedStats && c.classificationEnqueuer == nil {
		return false
	}
	return c.bridgeTrust.pairedActor(ctx, c.db, repoDID)
}

// HandleEvent processes a Jetstream event for comment records
func (c *CommentEventConsumer) HandleEvent(ctx context.Context, event *JetstreamEvent) error {
	// We only care about commit events for comment records
	if event.Kind != "commit" || event.Commit == nil {
		return nil
	}

	commit := event.Commit

	// Handle comment record operations
	if commit.Collection == CommentCollection {
		switch commit.Operation {
		case "create":
			return c.createComment(ctx, event.Did, commit, event.TimeUS)
		case "update":
			return c.updateComment(ctx, event.Did, commit, event.TimeUS)
		case "delete":
			return c.deleteComment(ctx, event.Did, commit)
		}
	}

	// Silently ignore other operations and collections
	return nil
}

// createComment indexes a new comment from the firehose and updates parent counts
func (c *CommentEventConsumer) createComment(ctx context.Context, repoDID string, commit *CommitEvent, timeUS int64) error {
	if commit.Record == nil {
		return fmt.Errorf("%w: comment create event missing record data", ErrPermanentEvent)
	}

	// Parse the comment record
	commentRecord, err := parseCommentRecord(commit.Record)
	if err != nil {
		return fmt.Errorf("failed to parse comment record: %w", err)
	}

	// SECURITY: Validate this is a legitimate comment event
	if err := c.validateCommentEvent(ctx, repoDID, commentRecord); err != nil {
		log.Printf("🚨 SECURITY: Rejecting comment event: %v", err)
		return err
	}

	_, err = c.identityRefreshFailures.checkServerBan(ctx, c.db, c.serverIdentity, c.accountBanAuthorityDID, repoDID)
	if err != nil {
		return err
	}

	// Build AT-URI for this comment
	// Format: at://commenter_did/social.coves.community.comment/rkey
	uri := fmt.Sprintf("at://%s/social.coves.community.comment/%s", repoDID, commit.RKey)

	createdAt := utils.ParseRecordCreatedAt(commentRecord.CreatedAt, uri)

	// Serialize optional JSON fields
	facetsJSON, embedJSON, labelsJSON, err := serializeOptionalFields(commentRecord, uri)
	if err != nil {
		return fmt.Errorf("failed to serialize optional fields: %w", err)
	}

	// Build comment entity
	comment := &comments.Comment{
		URI:           uri,
		CID:           commit.CID,
		RKey:          commit.RKey,
		CommenterDID:  repoDID, // Comment comes from user's repository
		RootURI:       commentRecord.Reply.Root.URI,
		RootCID:       commentRecord.Reply.Root.CID,
		ParentURI:     commentRecord.Reply.Parent.URI,
		ParentCID:     commentRecord.Reply.Parent.CID,
		Content:       commentRecord.Content,
		ContentFacets: facetsJSON,
		Embed:         embedJSON,
		ContentLabels: labelsJSON,
		Langs:         commentRecord.Langs,
		CreatedAt:     createdAt,
		IndexedAt:     indexedAtForEvent(timeUS), // recency-guard watermark (see indexedAtForEvent in post_consumer.go)
	}

	// Apply bridge-asserted origin-platform vote aggregates if the record carries them,
	// the user repo is a trusted bridge (provenance gate, default-deny), and the
	// aggregate passes input hygiene. At create there are no native votes, so the
	// inclusive score is the bridged delta. bridgedStats is optional (absent for
	// natively-authored comments). Counts + asOf are applied atomically: an unparseable
	// or out-of-hygiene aggregate is ignored WHOLE, never leaving counts with a NULL
	// asOf (which would defeat the update-path regression guard).
	bridged := c.commenterBridged(ctx, repoDID, commentRecord.BridgedStats != nil)
	if commentRecord.BridgedStats != nil {
		if bridged {
			if up, down, asOf, ok := validatedBridgedStats(commentRecord.BridgedStats, uri); ok {
				comment.BridgedUpvoteCount = up
				comment.BridgedDownvoteCount = down
				comment.BridgedStatsAsOf = &asOf
				comment.Score = up - down
			}
		} else {
			log.Printf("debug: ignoring bridgedStats on comment %s from untrusted repo %s (not a trusted bridge PDS)", uri, repoDID)
		}
	}

	// Atomically: Rev-gate + Index comment + Update parent counts
	createEventTime, _ := eventTime(timeUS)
	if err := c.indexCommentAndUpdateCounts(ctx, comment, commit.Rev, createEventTime, bridged); err != nil {
		return fmt.Errorf("failed to index comment and update counts: %w", err)
	}
	// After the index commit, and also on a rev-gated replay, so a failure
	// here is repaired by redelivery.
	if c.communityRemovals != nil {
		if err := c.communityRemovals.ApplyHeldForComment(ctx, uri); err != nil {
			return fmt.Errorf("applying held community removals of %s: %w", uri, err)
		}
	}
	if c.communityContentLabels != nil {
		if err := c.communityContentLabels.ApplyHeldForComment(ctx, uri); err != nil {
			return fmt.Errorf("applying held community content labels of %s: %w", uri, err)
		}
	}

	log.Printf("✓ Indexed comment: %s (on %s)", uri, comment.ParentURI)
	return nil
}

// updateComment updates an existing comment's content fields.
//
// Like updatePost, this is idempotent. The connector retries a returned error
// in-line, then dead-letters the event for the DeadLetterRedriver to replay, so
// benign no-ops (soft-deleted row, superseded event) return nil
// rather than an error that would be retried and dead-lettered for nothing.
func (c *CommentEventConsumer) updateComment(ctx context.Context, repoDID string, commit *CommitEvent, timeUS int64) error {
	if commit.Record == nil {
		return fmt.Errorf("%w: comment update event missing record data", ErrPermanentEvent)
	}

	// Parse the updated comment record
	commentRecord, err := parseCommentRecord(commit.Record)
	if err != nil {
		return fmt.Errorf("failed to parse comment record: %w", err)
	}

	// SECURITY: Validate this is a legitimate update
	if err := c.validateCommentEvent(ctx, repoDID, commentRecord); err != nil {
		log.Printf("🚨 SECURITY: Rejecting comment update: %v", err)
		return err
	}

	// Build AT-URI for the comment being updated
	uri := fmt.Sprintf("at://%s/social.coves.community.comment/%s", repoDID, commit.RKey)

	// Load the raw stored columns needed to enforce threading immutability, skip
	// soft-deleted rows, and run the bridgedStats regression guard. This is a dedicated
	// consumer-only query (mirroring post_consumer's inline SELECT): it reads the RAW
	// native and bridged columns, deliberately NOT the folded display counts that
	// GetByURI now returns, so the guard reasons about the true separate aggregates.
	var (
		storedRootURI, storedRootCID     string
		storedParentURI, storedParentCID string
		storedDeletedAt                  *time.Time
		storedAsOf                       *time.Time
		storedIndexedAt                  time.Time
	)
	err = c.db.QueryRowContext(ctx,
		`SELECT root_uri, root_cid, parent_uri, parent_cid, deleted_at, bridged_stats_as_of, indexed_at
		 FROM comments WHERE uri = $1`, uri,
	).Scan(&storedRootURI, &storedRootCID, &storedParentURI, &storedParentCID, &storedDeletedAt, &storedAsOf, &storedIndexedAt)
	if errors.Is(err, sql.ErrNoRows) {
		// Comment not indexed yet: its CREATE event will index it when it arrives.
		// A live edit can overtake a create deferred for identity evidence.
		// Preserve both events in revision order rather than losing the edit.
		if commit.Rev != "" && c.accountBanAuthorityDID != "" {
			status, gateErr := recordRevStatus(ctx, c.db, uri, commit.Rev)
			if gateErr != nil {
				return gateErr
			}
			// The create may have committed between the row read and this
			// gate read. Only an equal or newer stored revision settles the edit.
			if status != RevGateStale {
				// Erased accounts and deleted roots cannot supply the missing
				// create. Do not retain the edit payload for redrive.
				var terminal bool
				if err := c.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM deleted_accounts WHERE did=$1)
					OR EXISTS (SELECT 1 FROM deleted_community_post_roots WHERE root_uri=$2)`, repoDID, commentRecord.Reply.Root.URI).Scan(&terminal); err != nil {
					return fmt.Errorf("check missing comment lifecycle: %w", err)
				}
				if !terminal {
					// Match the create's retry budget while both events wait for
					// server evidence. A missing create alone still costs a retry.
					if _, err := c.identityRefreshFailures.checkServerBan(ctx, c.db, c.serverIdentity, c.accountBanAuthorityDID, repoDID); err != nil {
						return err
					}
					return fmt.Errorf("%w: waiting for comment create", ErrUnresolvedReference)
				}
			}
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to load stored comment for update: %w", err)
	}

	_, err = c.identityRefreshFailures.checkServerBan(ctx, c.db, c.serverIdentity, c.accountBanAuthorityDID, repoDID)
	if err != nil {
		return err
	}

	// RECENCY GUARD, for rev-less events only (old dead letters, synthetic
	// events): a redriven (DeadLetterRedriver) or rewound update can arrive
	// AFTER a newer update was already indexed. indexed_at is the watermark of the
	// last applied event for this row (event time, see indexedAtForEvent in
	// post_consumer.go); a rev-less event whose time_us is not strictly newer is
	// skipped, or a stale replay would silently revert newer content. Skipping is
	// SUCCESS (the newer state wins) — an error would re-dead-letter an event
	// that must never be applied. The UPDATE below repeats this comparison
	// atomically.
	//
	// An event that carries a rev is ordered by the rev gate: each Jetstream
	// feed stamps its own time_us, so a newer-rev edit can carry an older
	// time_us than the edit it supersedes, and comparing times would wrongly
	// reject it. A row the gate has never ordered (no gate row, such as one
	// indexed before rev gating) still needs the time guard, which the UPDATE
	// below applies once the gate claim reports that.
	if evTime, ok := eventTime(timeUS); ok && commit.Rev == "" && !storedIndexedAt.Before(evTime) {
		log.Printf("INFO: skipping stale comment update for %s (event time %s <= last indexed %s; newer state already applied)",
			uri, evTime.Format(time.RFC3339Nano), storedIndexedAt.Format(time.RFC3339Nano))
		return nil
	}

	// Skip soft-deleted rows. A moderator-removed (or author-deleted) comment must not be
	// resurrected by a debounced stats edit; the repo Update's deleted_at IS NULL guard
	// would otherwise match no rows and surface as a spurious ErrCommentNotFound failure
	// recurring on every stats refresh (mirrors post_consumer's soft-deleted skip).
	if storedDeletedAt != nil {
		log.Printf("Update event for soft-deleted comment: %s (skipping)", uri)
		return nil
	}

	// SECURITY: Threading references are IMMUTABLE after creation
	// Reject updates that attempt to change root/parent (prevents thread hijacking)
	if storedRootURI != commentRecord.Reply.Root.URI ||
		storedRootCID != commentRecord.Reply.Root.CID ||
		storedParentURI != commentRecord.Reply.Parent.URI ||
		storedParentCID != commentRecord.Reply.Parent.CID {
		log.Printf("🚨 SECURITY: Rejecting comment update - threading references are immutable: %s", uri)
		log.Printf("  Existing root: %s (CID: %s)", storedRootURI, storedRootCID)
		log.Printf("  Incoming root: %s (CID: %s)", commentRecord.Reply.Root.URI, commentRecord.Reply.Root.CID)
		log.Printf("  Existing parent: %s (CID: %s)", storedParentURI, storedParentCID)
		log.Printf("  Incoming parent: %s (CID: %s)", commentRecord.Reply.Parent.URI, commentRecord.Reply.Parent.CID)
		// The commenter's repo still serves the rejected record's images, so a
		// removed comment blocks them for the commenter (docs/MODERATION.md Q-I6). A stale
		// event, by rev or by event time, blocks nothing.
		if err := c.blockRejectedUpdateMedia(ctx, uri, repoDID, commit.Rev, timeUS, commentRecord.Embed); err != nil {
			return err
		}
		// PERMANENT: threading reassignment is a policy rejection that no retry or
		// redrive can ever make valid.
		return fmt.Errorf("%w: comment threading references cannot be changed after creation", ErrPermanentEvent)
	}

	// Serialize optional JSON fields
	facetsJSON, embedJSON, labelsJSON, err := serializeOptionalFields(commentRecord, uri)
	if err != nil {
		return fmt.Errorf("failed to serialize optional fields: %w", err)
	}

	// Decide the candidate bridged aggregate handed to repo.Update. It is applied only
	// when the record carried bridgedStats AND the user repo is a trusted bridge
	// (provenance gate, default-deny) AND the aggregate passes input hygiene AND its asOf
	// parses. Otherwise we pass a nil incoming asOf, and the atomic SQL guard in
	// repo.Update leaves the stored bridged columns untouched. The newer-or-equal
	// regression comparison happens ATOMICALLY inside the UPDATE; storedAsOf is read here
	// only to log the strictly-older case.
	var (
		incomingUp, incomingDn int
		incomingAsOf           *time.Time
	)
	bridged := c.commenterBridged(ctx, repoDID, commentRecord.BridgedStats != nil)
	if commentRecord.BridgedStats != nil {
		if bridged {
			if up, down, asOf, ok := validatedBridgedStats(commentRecord.BridgedStats, uri); ok {
				incomingUp, incomingDn, incomingAsOf = up, down, &asOf
				if storedAsOf != nil && asOf.Before(*storedAsOf) {
					log.Printf("debug: ignoring strictly-older bridgedStats for %s (incoming asOf %s < stored %s)",
						uri, asOf.Format(time.RFC3339), storedAsOf.Format(time.RFC3339))
				}
			}
		} else {
			log.Printf("debug: ignoring bridgedStats on comment %s from untrusted repo %s (not a trusted bridge PDS)", uri, repoDID)
		}
	}

	// Single atomic UPDATE, issued inline (mirroring post_consumer) rather than via
	// commentRepo.Update because the consumer additionally needs the recency guard.
	// For an event the rev gate did not order ($12 false: no rev, or no gate
	// row before this event) the WHERE clause re-checks that indexed_at
	// is strictly older than the event's time_us ($11) and the SET moves indexed_at
	// to the event time, so a stale redriven update can never clobber a
	// concurrently applied newer one (the Go pre-check above only exists for clean
	// logging). For a gate-ordered event ($12 true) the rev gate orders the write,
	// the time condition is inert, and indexed_at only moves forward (GREATEST),
	// keeping the watermark that rev-less stale-redrive checks use monotone.
	// The bridged columns and inclusive score keep repo.Update's semantics: apply the
	// incoming aggregate only when incomingAsOf ($10) is non-NULL and newer-or-equal
	// to the stored asOf, and always recompute score from LIVE native counts so
	// concurrent votes survive.
	//
	// The FROM subquery locks the row and reads its pre-update classified
	// fields, so RETURNING can report whether content or embed changed, or
	// whether the nsfw self-label was removed or negated. Losing the nsfw
	// self-label counts because the automatic label skips self-labelled
	// subjects, so the new CID must be scored. Adding nsfw or changing other
	// labels does not count.
	updateQuery := `
		UPDATE comments
		SET
			cid = $2,
			content = $3,
			content_facets = $4,
			embed = $5,
			content_labels = $6,
			langs = $7,
			indexed_at = CASE
				WHEN $11::bigint <= 0 THEN indexed_at
				WHEN $12::boolean THEN GREATEST(indexed_at, to_timestamp($11::bigint / 1000000.0))
				ELSE to_timestamp($11::bigint / 1000000.0) END,
			bridged_upvote_count = CASE
				WHEN $10::timestamptz IS NOT NULL AND (bridged_stats_as_of IS NULL OR $10 >= bridged_stats_as_of)
				THEN $8 ELSE bridged_upvote_count END,
			bridged_downvote_count = CASE
				WHEN $10::timestamptz IS NOT NULL AND (bridged_stats_as_of IS NULL OR $10 >= bridged_stats_as_of)
				THEN $9 ELSE bridged_downvote_count END,
			bridged_stats_as_of = CASE
				WHEN $10::timestamptz IS NOT NULL AND (bridged_stats_as_of IS NULL OR $10 >= bridged_stats_as_of)
				THEN $10 ELSE bridged_stats_as_of END,
			score = upvote_count - downvote_count
				+ CASE
					WHEN $10::timestamptz IS NOT NULL AND (bridged_stats_as_of IS NULL OR $10 >= bridged_stats_as_of)
					THEN $8 ELSE bridged_upvote_count END
				- CASE
					WHEN $10::timestamptz IS NOT NULL AND (bridged_stats_as_of IS NULL OR $10 >= bridged_stats_as_of)
					THEN $9 ELSE bridged_downvote_count END
		FROM (
			SELECT id AS old_id, content AS old_content, embed AS old_embed,
				` + postgres.NSFWSelfLabelledSQL("content_labels") + ` AS old_nsfw_self_labelled
			FROM comments WHERE uri = $1 FOR UPDATE
		) old
		WHERE id = old.old_id AND deleted_at IS NULL
		  AND ($12::boolean OR $11::bigint <= 0 OR indexed_at < to_timestamp($11::bigint / 1000000.0))
		RETURNING (old.old_content IS DISTINCT FROM content OR old.old_embed IS DISTINCT FROM embed
			OR (old.old_nsfw_self_labelled AND NOT ` + postgres.NSFWSelfLabelledSQL("comments.content_labels") + `))
	`
	// REV GATE + UPDATE in one transaction. The gate (strictly-newer rev wins)
	// is the cross-feed ordering guard: time_us cannot order events across
	// feeds, because each feed stamps its own emission time — a pre-edit update
	// replayed by the lagging bsky feed carries a NEWER time_us than the edit it
	// would regress, and a newer edit can carry an OLDER one. Only rev, assigned
	// by the repo itself, orders events across feeds.
	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
			log.Printf("Failed to rollback transaction: %v", rollbackErr)
		}
	}()

	won, revOrdered, err := claimRecordRev(ctx, tx, uri, commit.Rev)
	if err != nil {
		return err
	}
	if !won {
		logSkippedStaleRev(ConsumerComments, "update", uri, commit.Rev)
		return nil
	}

	var erased bool
	var storedFacets, lockedParentURI, lockedRootURI string
	var storedCreatedAt time.Time
	if c.ErasureGated() {
		// Acquire the erasure lock before locking any content row, so Delete
		// cannot wait for a row held by an edit waiting for the erasure lock.
		erased, err = c.commenterErasureGateTx(ctx, tx, repoDID)
		if err != nil {
			return fmt.Errorf("check comment actor erasure before updating: %w", err)
		}
		if erased {
			// Nil, not an error: a refused event would dead-letter, redrive and
			// fail identically. The deferred rollback discards the rev advance.
			log.Printf("INFO: dropping %s update for erased account %s", CommentCollection, repoDID)
			return nil
		}
	}
	deletedRoot, err := c.lockCommentRootLifecycle(ctx, tx, repoDID, uri, "")
	if err != nil {
		return err
	}
	if deletedRoot {
		log.Printf("INFO: dropping %s update under a deleted community post root: %s", CommentCollection, uri)
		return nil
	}
	var serverBanned bool
	if c.notifications != nil || bridged {
		// The ban subject lock, before the comment row (lock order on
		// lockBanSubjectTx in community_ban_hides.go), so the account-ban check
		// of the edit fan-out below serializes with a ban or unban of the author.
		if err := lockBanSubjectTx(ctx, tx, repoDID); err != nil {
			return err
		}
		if c.notifications != nil {
			serverBanned, err = postgres.ServerBan(ctx, tx, c.accountBanAuthorityDID, repoDID)
			if err != nil {
				return serverBanEventError(err)
			}
		}
	}
	if bridged && !c.bridgeTrust.pairedActor(ctx, tx, repoDID) {
		bridged = false
		incomingAsOf = nil
	}
	if c.notifications != nil {
		err = tx.QueryRowContext(ctx,
			`SELECT COALESCE(content_facets::text, ''), created_at, parent_uri, root_uri
			 FROM comments WHERE uri = $1 AND deleted_at IS NULL FOR UPDATE`, uri,
		).Scan(&storedFacets, &storedCreatedAt, &lockedParentURI, &lockedRootURI)
		if errors.Is(err, sql.ErrNoRows) {
			log.Printf("Update event for comment that was deleted between load and write: %s (skipping)", uri)
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to load stored comment for edit notifications: %w", err)
		}
	}

	var classifiedFieldsChanged bool
	err = tx.QueryRowContext(ctx, updateQuery,
		uri, commit.CID, commentRecord.Content,
		facetsJSON, embedJSON, labelsJSON, pq.Array(commentRecord.Langs),
		incomingUp, incomingDn, incomingAsOf,
		timeUS, revOrdered,
	).Scan(&classifiedFieldsChanged)

	// The comment can be soft-deleted — or, for an event the gate did not
	// order, be newer than the event (recency guard) — between the load above
	// and this UPDATE; the WHERE guards then match no rows. Both cases are success: the row's current state supersedes this
	// event, so skip instead of erroring (an error would re-dead-letter the event).
	// The deferred rollback also reverts the gate advance, which is the conservative
	// choice: a replay re-evaluates against whatever state superseded this event.
	if errors.Is(err, sql.ErrNoRows) {
		log.Printf("Update event for comment that was deleted or superseded by a newer update between load and write: %s (skipping)", uri)
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to update comment: %w", err)
	}
	if c.blobReferences != nil {
		if err := c.replaceCommentBlobReferences(ctx, tx, repoDID, uri, embedJSON); err != nil {
			return err
		}
	}
	if err := c.enqueueCommentClassificationTx(ctx, tx, uri, commit.CID, repoDID, storedRootURI, incomingCreatedAt(commentRecord.CreatedAt), embedJSON, classifiedFieldsChanged, bridged); err != nil {
		return err
	}

	if c.notifications != nil && !erased && !serverBanned {
		// An edit by an account under an in-force account ban or a stored
		// PDS-confirmed status restriction notifies no one, as a comment it
		// creates while restricted does not.
		accountRestricted, err := accountRestrictionSuppressesFanoutTx(ctx, tx, repoDID, c.accountBanAuthorityDID, c.now().UTC())
		if err != nil {
			return fmt.Errorf("check account restriction before comment edit notifications: %w", err)
		}
		if !accountRestricted {
			editEventTime, _ := eventTime(timeUS)
			if err := c.writeCommentEditNotifications(ctx, tx, notifications.CommentRecord{
				URI: uri, CID: commit.CID, AuthorDID: repoDID,
				ParentURI: lockedParentURI, RootURI: lockedRootURI, CreatedAt: storedCreatedAt,
				EditEventTime: editEventTime,
			}, facetsJSON, storedFacets); err != nil {
				return err
			}
		}
	}

	if err := c.commitCommentWrite(ctx, tx, uri); err != nil {
		return fmt.Errorf("failed to commit comment update transaction: %w", err)
	}

	if incomingAsOf != nil {
		log.Printf("✓ Updated comment: %s (bridgedStats candidate applied if newer-or-equal: up=%d down=%d)", uri, incomingUp, incomingDn)
	} else {
		log.Printf("✓ Updated comment: %s", uri)
	}
	return nil
}

// blockRejectedUpdateMedia blocks the images of a rejected comment update for
// the commenter when the comment has an active removal. An event stale by rev,
// or by event time when the gate cannot order it (no rev, or no gate row),
// blocks nothing. Both guards are decided under the gate and comment row
// locks, in the transaction that inserts the blocks, and advance nothing,
// because the rejected content is never applied.
func (c *CommentEventConsumer) blockRejectedUpdateMedia(ctx context.Context, uri, commenterDID, rev string, timeUS int64, embed map[string]interface{}) error {
	blobCIDs := embeds.CommentImageCIDs(embed)
	if c.mediaReconciler == nil || len(blobCIDs) == 0 {
		return nil
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin media block transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
			log.Printf("Failed to rollback transaction: %v", rollbackErr)
		}
	}()
	stale, _, err := lockedRecordRevIsStale(ctx, tx, uri, rev)
	if err != nil {
		return err
	}
	if stale {
		logSkippedStaleRev(ConsumerComments, "update", uri, rev)
		return nil
	}
	if _, err := c.lockCommentRootLifecycle(ctx, tx, commenterDID, uri, ""); err != nil {
		return err
	}
	current, err := lockCurrentIncomingEvent(ctx, tx, lockCommentRowQuery, ConsumerComments, uri, rev, timeUS)
	if err != nil {
		return fmt.Errorf("failed to check rejected comment update is current: %w", err)
	}
	if !current {
		return nil
	}
	if err := c.commitIncomingCommentMedia(ctx, tx, uri, commenterDID, blobCIDs); err != nil {
		return fmt.Errorf("failed to block media of rejected comment update: %w", err)
	}
	return nil
}

// deleteComment soft-deletes a comment, blanking content to preserve thread
// structure while respecting user privacy: the row remains and is shown as
// "[deleted]" in thread views, so parent counts are intentionally NOT
// decremented.
//
// The rev-gate claim runs FIRST, inside the same transaction as the soft
// delete (mirrors deletePost). Claiming before touching the comments table
// closes the not-found tombstone race: a concurrent create of the same
// comment (another feed's copy, or a DeadLetterRedriver replay) serializes on
// the gate row lock, so it either commits before our delete (which then finds
// and soft-deletes the row) or blocks until our tombstone commits (its
// equal-or-older rev then loses the gate). The gate row is advanced — and
// committed — even when the comment was never indexed, so the create's late
// copy is rejected too.
//
// With notifications wired, the shared erasure lock is taken before the comment
// row. The comment's existing notifications remain after author deletion.
func (c *CommentEventConsumer) deleteComment(ctx context.Context, repoDID string, commit *CommitEvent) error {
	// Build AT-URI for the comment being deleted
	uri := fmt.Sprintf("at://%s/social.coves.community.comment/%s", repoDID, commit.RKey)

	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
			log.Printf("Failed to rollback transaction: %v", rollbackErr)
		}
	}()

	// 0. REV GATE (see indexCommentAndUpdateCounts): skip duplicate replays and
	// stale cross-feed copies; the claimed row doubles as the tombstone that
	// rejects the create's later copies.
	won, err := tryAdvanceRecordRev(ctx, tx, uri, commit.Rev)
	if err != nil {
		return err
	}
	if !won {
		logSkippedStaleRev(ConsumerComments, "delete", uri, commit.Rev)
		return nil
	}

	if c.notifications != nil {
		// Take the erasure lock before touching the comment row, so a delete
		// cannot wait on erasure while holding a row needed by account deletion.
		if _, err := c.notifications.ErasureGateTx(ctx, tx, repoDID); err != nil {
			return fmt.Errorf("check comment actor erasure before deleting: %w", err)
		}
	}

	if _, err := c.lockCommentRootLifecycle(ctx, tx, repoDID, uri, ""); err != nil {
		return err
	}

	// 1. Soft-delete the comment: blank content but preserve structure.
	// DELETE event from Jetstream = author deleted their own comment (the repo
	// owner IS the commenter), so deleted_by is the repo DID.
	// Use the repository's transaction-aware method for DRY.
	repoTx, ok := c.commentRepo.(comments.RepositoryTx)
	if !ok {
		return fmt.Errorf("comment repository does not support transactional operations")
	}

	rowsAffected, err := repoTx.SoftDeleteWithReasonTx(ctx, tx, uri, comments.DeletionReasonAuthor, repoDID)
	if err != nil {
		return fmt.Errorf("failed to delete comment: %w", err)
	}

	// Idempotent: zero rows means the comment was already deleted or never
	// indexed. Commit anyway — the gate advance is the tombstone that rejects
	// a stale cross-feed copy of the CREATE arriving later for a record that
	// no longer exists on the PDS.
	if rowsAffected == 0 {
		if commitErr := tx.Commit(); commitErr != nil {
			return fmt.Errorf("failed to commit transaction: %w", commitErr)
		}
		log.Printf("Comment already deleted or not found: %s", uri)
		return nil
	}
	if c.blobReferences != nil {
		if err := c.blobReferences.DeactivateSubjectTx(ctx, tx, uri); err != nil {
			return fmt.Errorf("deactivate comment blob references: %w", err)
		}
	}

	// NOTE: We intentionally do NOT decrement parent counts (comment_count/reply_count)
	// Deleted comments are shown as "[deleted]" placeholders to preserve thread structure,
	// so they should still count toward the displayed total.

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	log.Printf("✓ Deleted comment: %s", uri)
	return nil
}

// indexCommentAndUpdateCounts atomically indexes a comment and updates parent counts.
// editEventTime is the create event's Jetstream time, used when an active re-create is an edit.
// bridged is repoIsTrustedBridge for the commenter, for the classification age limit.
func (c *CommentEventConsumer) indexCommentAndUpdateCounts(ctx context.Context, comment *comments.Comment, rev string, editEventTime time.Time, bridged bool) error {
	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
			log.Printf("Failed to rollback transaction: %v", rollbackErr)
		}
	}()

	// 0. REV GATE: apply this create only if its rev is strictly newer than the
	// last applied event for this record. This is what makes the resurrection
	// branch below SAFE: a stale cross-feed copy of the original create arriving
	// after the comment's delete carries an older rev than the tombstoned delete
	// and is rejected here, while a genuine re-creation of the rkey carries a
	// fresh, higher rev and passes through to the resurrection path. Runs first,
	// inside the transaction, so gate and writes commit or roll back together.
	won, err := tryAdvanceRecordRev(ctx, tx, comment.URI, rev)
	if err != nil {
		return err
	}
	if !won {
		logSkippedStaleRev(ConsumerComments, "create", comment.URI, rev)
		return nil
	}

	var erased bool
	if c.ErasureGated() {
		// Lock before touching comments or posts: waiting for the shared erasure
		// lock while holding a content row could deadlock with Delete, which holds
		// the exclusive erasure lock while waiting for that row.
		erased, err = c.commenterErasureGateTx(ctx, tx, comment.CommenterDID)
		if err != nil {
			return fmt.Errorf("check comment actor erasure before indexing: %w", err)
		}
		if erased {
			// Checked here, under the shared erasure lock, rather than before the
			// transaction, so erasure cannot sweep between the check and the insert.
			// Nil, not an error: a refused event would dead-letter, redrive and
			// fail identically. The deferred rollback discards the rev advance.
			log.Printf("INFO: dropping %s create for erased account %s", CommentCollection, comment.CommenterDID)
			return nil
		}
	}

	deletedRoot, err := c.lockCommentRootLifecycle(ctx, tx, comment.CommenterDID, comment.URI, comment.RootURI)
	if err != nil {
		return err
	}
	if deletedRoot {
		log.Printf("INFO: dropping %s create under a deleted community post root: %s", CommentCollection, comment.URI)
		return nil
	}
	// Ban subject lock, then thread root lock, both before any comment row
	// (lock order on lockBanSubjectTx in community_ban_hides.go). Held until
	// commit; the index order classifyIndexedComment draws is drawn under them.
	if err := lockBanSubjectTx(ctx, tx, comment.CommenterDID); err != nil {
		return err
	}
	serverBanned, err := postgres.ServerBan(ctx, tx, c.accountBanAuthorityDID, comment.CommenterDID)
	if err != nil {
		return serverBanEventError(err)
	}
	if bridged && !c.bridgeTrust.pairedActor(ctx, tx, comment.CommenterDID) {
		bridged = false
		comment.BridgedUpvoteCount, comment.BridgedDownvoteCount, comment.BridgedStatsAsOf, comment.Score = 0, 0, nil, 0
	}
	if err := lockThreadRootTx(ctx, tx, comment.RootURI); err != nil {
		return err
	}

	// 1. Check if comment exists and handle resurrection case
	// In atProto, deleted records' rkeys become available - users can recreate with same rkey
	// We must distinguish: idempotent replay (skip) vs resurrection (update + restore counts)
	var existingID int64
	var existingCID string
	var existingDeletedAt *time.Time
	var existingParentURI, existingRootURI string
	var alreadyCounted bool
	checkQuery := `SELECT id, cid, deleted_at, parent_uri, root_uri, count_exclusion IS NULL FROM comments WHERE uri = $1`
	checkErr := tx.QueryRowContext(ctx, checkQuery, comment.URI).Scan(&existingID, &existingCID, &existingDeletedAt, &existingParentURI, &existingRootURI, &alreadyCounted)

	var commentID int64
	var isResurrectionWithSameParent bool // Track if we should skip parent count increment
	var repairKeptNotifications bool      // Different-parent resurrection: kept rows need repair

	if checkErr == nil {
		// Comment exists
		if existingDeletedAt == nil {
			// Active row. Usually this is an idempotent replay of the same create
			// (same CID; equal revs are already rejected by the gate, and empty-rev
			// synthetic events land here too). But the gate can also admit a create
			// with a STRICTLY NEWER rev for an rkey whose row is still active:
			// create A applied → delete dead-lettered (failed, never applied) →
			// genuine re-create B of the same rkey. B carries new content and a new
			// CID; treating it as a duplicate would drop that content forever (the
			// gate has advanced to B's rev, so no replay can fix it). When the gate
			// won with a real rev, the incoming CID differs, and the threading refs
			// are UNCHANGED, apply B's record content in place — without touching
			// deletion metadata, reply counts, or native votes.
			if rev != "" && comment.CID != existingCID &&
				existingParentURI == comment.ParentURI && existingRootURI == comment.RootURI {
				log.Printf("Re-create of active comment with newer rev: %s (applying new content, CID %s -> %s)",
					comment.URI, existingCID, comment.CID)
				var storedFacets, lockedParentURI, lockedRootURI string
				var storedCreatedAt time.Time
				if c.notifications != nil {
					err := tx.QueryRowContext(ctx, `SELECT COALESCE(content_facets::text, ''), created_at, parent_uri, root_uri
						FROM comments WHERE id = $1 FOR UPDATE`, existingID).Scan(&storedFacets, &storedCreatedAt, &lockedParentURI, &lockedRootURI)
					if err != nil {
						return fmt.Errorf("read stored comment before re-create: %w", err)
					}
				}
				recreateQuery := `
					UPDATE comments
					SET
						cid = $1,
						root_cid = $2,
						parent_cid = $3,
						content = $4,
						content_facets = $5,
						embed = $6,
						content_labels = $7,
						langs = $8,
						created_at = $9,
						indexed_at = $10,
						bridged_upvote_count = $11,
						bridged_downvote_count = $12,
						bridged_stats_as_of = $13,
						-- Recompute the inclusive score from the SURVIVING native
						-- counts plus the incoming bridged values (see the resurrect
						-- path below for the migration 031 invariant).
						score = upvote_count + $11 - downvote_count - $12
					FROM (
						SELECT id AS old_id, content AS old_content, embed AS old_embed,
							` + postgres.NSFWSelfLabelledSQL("content_labels") + ` AS old_nsfw_self_labelled
						FROM comments WHERE id = $14 FOR UPDATE
					) old
					WHERE id = old.old_id
					RETURNING (old.old_content IS DISTINCT FROM content OR old.old_embed IS DISTINCT FROM embed
						OR (old.old_nsfw_self_labelled AND NOT ` + postgres.NSFWSelfLabelledSQL("comments.content_labels") + `))
				`
				// As in updateComment: a new CID whose content and embed are
				// unchanged, and which did not lose an nsfw self-label, enqueues
				// only while a non-terminal job exists.
				var classifiedFieldsChanged bool
				if err = tx.QueryRowContext(ctx, recreateQuery,
					comment.CID, comment.RootCID, comment.ParentCID,
					comment.Content, comment.ContentFacets, comment.Embed, comment.ContentLabels,
					pq.Array(comment.Langs), comment.CreatedAt, comment.IndexedAt,
					comment.BridgedUpvoteCount, comment.BridgedDownvoteCount, comment.BridgedStatsAsOf,
					existingID,
				).Scan(&classifiedFieldsChanged); err != nil {
					return fmt.Errorf("failed to apply re-created comment content: %w", err)
				}
				if c.blobReferences != nil {
					if err := c.replaceCommentBlobReferences(ctx, tx, comment.CommenterDID, comment.URI, comment.Embed); err != nil {
						return err
					}
				}
				// An active re-create is an edit: use the pre-update creation time for
				// activation, and let edit fan-out suppress the unchanged reply recipient.
				// Like an edit, it notifies no one while the commenter's account ban is
				// in force (checked under the ban subject lock taken above) or its
				// PDS-confirmed status restriction is stored.
				if c.notifications != nil && !erased && !serverBanned {
					accountRestricted, err := accountRestrictionSuppressesFanoutTx(ctx, tx, comment.CommenterDID, c.accountBanAuthorityDID, c.now().UTC())
					if err != nil {
						return fmt.Errorf("check account restriction before re-created comment notifications: %w", err)
					}
					if !accountRestricted {
						if err := c.writeCommentEditNotifications(ctx, tx, notifications.CommentRecord{
							URI: comment.URI, CID: comment.CID, AuthorDID: comment.CommenterDID,
							ParentURI: lockedParentURI, RootURI: lockedRootURI, CreatedAt: storedCreatedAt,
							EditEventTime: editEventTime,
						}, comment.ContentFacets, storedFacets); err != nil {
							return err
						}
					}
				}
				if err := c.enqueueCommentClassificationTx(ctx, tx, comment.URI, comment.CID, comment.CommenterDID, comment.RootURI, comment.CreatedAt, comment.Embed, classifiedFieldsChanged, bridged); err != nil {
					return err
				}
				// Parent unchanged and the row was never decounted, so parent counts
				// are already correct — commit without the increment sections below.
				if commitErr := c.commitCommentWrite(ctx, tx, comment.URI); commitErr != nil {
					return fmt.Errorf("failed to commit transaction: %w", commitErr)
				}
				return nil
			}
			// KNOWN LIMITATION (accepted): the same dead-lettered-delete +
			// same-rkey-re-create sequence with a CHANGED parent/root lands here
			// and is skipped as a duplicate, keeping the OLD row. Applying it
			// would require decrementing the old parent's reply/comment counts
			// and incrementing the new ones for a row that was never decounted —
			// re-plumbing the count machinery for a case that additionally needs
			// a dead-lettered delete AND a cross-thread rkey reuse inside the
			// redrive window. Documented rather than fixed.
			log.Printf("Comment already indexed: %s (idempotent replay)", comment.URI)
			// The dropped record's images are still served from the commenter's
			// repo, so a removed comment blocks them for the commenter (docs/MODERATION.md Q-I6).
			// The gate claim above already orders this against same-record
			// events; the row lock orders it against a removal that has read
			// the comment, as the re-create UPDATE above would.
			if _, _, lockErr := lockContentRow(ctx, tx, lockCommentRowQuery, comment.URI); lockErr != nil {
				return lockErr
			}
			if commitErr := c.commitIncomingCommentMedia(ctx, tx, comment.URI, comment.CommenterDID,
				incomingCommentImageCIDs(comment.Embed)); commitErr != nil {
				return fmt.Errorf("failed to commit transaction: %w", commitErr)
			}
			return nil
		}

		// Comment was soft-deleted, now being recreated (resurrection)
		// This is a NEW record with same rkey - update ALL fields including threading refs
		// User may have deleted old comment and created a new one on a different parent/root
		// Clear deletion metadata to restore the comment
		log.Printf("Resurrecting previously deleted comment: %s", comment.URI)
		commentID = existingID

		// Check if parent is the same - if so, we should NOT increment parent counts
		// because deleteComment() no longer decrements counts (deleted = placeholder)
		// If parent is different, we need to increment the NEW parent's count
		isResurrectionWithSameParent = alreadyCounted && (existingParentURI == comment.ParentURI && existingRootURI == comment.RootURI)

		resurrectQuery := `
			UPDATE comments
			SET
				cid = $1,
				commenter_did = $2,
				root_uri = $3,
				root_cid = $4,
				parent_uri = $5,
				parent_cid = $6,
				content = $7,
				content_facets = $8,
				embed = $9,
				content_labels = $10,
				langs = $11,
				created_at = $12,
				indexed_at = $13,
				deleted_at = NULL,
				deletion_reason = NULL,
				deleted_by = NULL,
				reply_count = 0,
				bridged_upvote_count = $14,
				bridged_downvote_count = $15,
				bridged_stats_as_of = $16,
				-- Recompute the inclusive score in SQL from the SURVIVING native counts
				-- (upvote_count/downvote_count are intentionally not reset on resurrect)
				-- plus the incoming bridged values, upholding migration 031's invariant
				-- score = (up+bUp) - (down+bDown). Using comment.Score here would have
				-- written only the bridged delta and dropped the retained native votes.
				score = upvote_count + $14 - downvote_count - $15
			WHERE id = $17
		`

		_, err = tx.ExecContext(
			ctx, resurrectQuery,
			comment.CID,
			comment.CommenterDID,
			comment.RootURI,
			comment.RootCID,
			comment.ParentURI,
			comment.ParentCID,
			comment.Content,
			comment.ContentFacets,
			comment.Embed,
			comment.ContentLabels,
			pq.Array(comment.Langs),
			comment.CreatedAt,
			comment.IndexedAt,
			comment.BridgedUpvoteCount,
			comment.BridgedDownvoteCount,
			comment.BridgedStatsAsOf,
			commentID,
		)
		if err != nil {
			return fmt.Errorf("failed to resurrect comment: %w", err)
		}
		// Author delete leaves groups (which have no record_uri) and native votes
		// intact. Group roots are written on insert only, so repoint them here.
		// Not gated on erased: erasure deleted every row whose recipient is the
		// author, so an erased author has no group for this to match.
		if c.notifications != nil && existingRootURI != comment.RootURI {
			if err := c.notifications.ReplaceUpvoteGroupRootTx(ctx, tx, comment.CommenterDID, comment.URI, comment.RootURI); err != nil {
				return fmt.Errorf("replace comment upvote group root: %w", err)
			}
		}
		repairKeptNotifications = !isResurrectionWithSameParent

	} else if errors.Is(checkErr, sql.ErrNoRows) {
		// Comment doesn't exist - insert new comment
		// Use ON CONFLICT DO NOTHING to handle race conditions gracefully
		// (e.g., duplicate Jetstream events from reconnections/retries)
		insertQuery := `
			INSERT INTO comments (
				uri, cid, rkey, commenter_did,
				root_uri, root_cid, parent_uri, parent_cid,
				content, content_facets, embed, content_labels, langs,
				created_at, indexed_at,
				bridged_upvote_count, bridged_downvote_count, bridged_stats_as_of, score
			) VALUES (
				$1, $2, $3, $4,
				$5, $6, $7, $8,
				$9, $10, $11, $12, $13,
				$14, $15,
				$16, $17, $18, $19
			)
			ON CONFLICT (uri) DO NOTHING
			RETURNING id
		`

		err = tx.QueryRowContext(
			ctx, insertQuery,
			comment.URI, comment.CID, comment.RKey, comment.CommenterDID,
			comment.RootURI, comment.RootCID, comment.ParentURI, comment.ParentCID,
			comment.Content, comment.ContentFacets, comment.Embed, comment.ContentLabels, pq.Array(comment.Langs),
			comment.CreatedAt, comment.IndexedAt,
			comment.BridgedUpvoteCount, comment.BridgedDownvoteCount, comment.BridgedStatsAsOf, comment.Score,
		).Scan(&commentID)
		if errors.Is(err, sql.ErrNoRows) {
			// ON CONFLICT triggered - comment was inserted by concurrent process
			// This is an idempotent replay, skip gracefully
			log.Printf("Comment already indexed (concurrent insert): %s", comment.URI)
			if commitErr := tx.Commit(); commitErr != nil {
				return fmt.Errorf("failed to commit transaction: %w", commitErr)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to insert comment: %w", err)
		}

	} else {
		// Unexpected error checking for existing comment
		return fmt.Errorf("failed to check for existing comment: %w", checkErr)
	}
	if c.blobReferences != nil {
		if err := c.replaceCommentBlobReferences(ctx, tx, comment.CommenterDID, comment.URI, comment.Embed); err != nil {
			return err
		}
	}
	// A resurrection or a fresh insert is a new record: classify it.
	if err := c.enqueueCommentClassificationTx(ctx, tx, comment.URI, comment.CID, comment.CommenterDID, comment.RootURI, comment.CreatedAt, comment.Embed, true, bridged); err != nil {
		return err
	}

	// 1.2. Classify the new (or re-created) record against the community ban
	// history. Only here: a replay or redelivery keeps the recorded value.
	hideReason, err := c.classifyIndexedComment(ctx, tx, commentID, comment.URI, comment.CommenterDID, serverBanned, isResurrectionWithSameParent)
	if err != nil {
		return err
	}
	// A comment recorded ban-hidden (community or account ban) notifies no one, as if the AppView had
	// refused the write. A pending comment fans out now; the read path keeps its
	// notifications hidden until the root arrives and it is classified.
	skipCreateFanout := erased || hideReason.String == hideReasonCommunityBan || hideReason.String == hideReasonAccountBan
	// A comment by an account with a stored PDS-confirmed status restriction
	// also notifies no one; that source records no hide_reason.
	if !skipCreateFanout {
		skipCreateFanout, err = accountStatusRestrictedTx(ctx, tx, comment.CommenterDID, c.accountBanAuthorityDID)
		if err != nil {
			return err
		}
	}

	// 1.5. Reconcile reply_count for this newly inserted comment
	// In case any replies arrived out-of-order before this parent was indexed
	// NOTE: Counts include deleted comments since they're shown as "[deleted]" placeholders
	//
	// IMPORTANT: This reconciliation logic and the increment logic below (in parent count updates)
	// must stay in sync. Both use the same counting semantics:
	// - Count eligible comments (including deleted) since deleted comments appear as "[deleted]" placeholders
	// - This ensures reply_count matches the actual visible thread structure
	// If you modify one, you must review and potentially modify the other.
	reconcileQuery := `
		UPDATE comments
		SET reply_count = (
			SELECT COUNT(*)
			FROM comments c
			WHERE c.parent_uri = $1 AND c.count_exclusion IS NULL
		)
		WHERE id = $2
	`
	_, reconcileErr := tx.ExecContext(ctx, reconcileQuery, comment.URI, commentID)
	if reconcileErr != nil {
		// Reconciliation failure is a critical error - it means reply_count will be incorrect
		// This could cause data inconsistency where the displayed count doesn't match reality
		// Roll back the transaction to maintain consistency
		return fmt.Errorf("failed to reconcile reply_count for %s: %w", comment.URI, reconcileErr)
	}

	// 2. Update parent counts atomically
	// Parent could be a post (increment comment_count) or a comment (increment reply_count)
	// Parse collection from parent URI to determine target table
	//
	// SKIP if this is a resurrection with the same parent:
	// Since deleteComment() no longer decrements counts (deleted comments shown as "[deleted]" placeholders),
	// resurrecting a comment with the same parent should NOT increment the count again.
	// However, if the parent CHANGED (user recreated comment on different post/thread), we DO increment.
	// Author deletion keeps notifications. A resurrection under the same parent
	// retains those rows and fans out only to new recipients within the remaining
	// mention budget. A different-parent resurrection repairs the kept rows around
	// create fan-out (writeCreateNotificationsAfterCounts) so replies and roots
	// match the new threading.
	//
	// NOTE: Post comment_count reconciliation IS implemented in PostEventConsumer.createPostAndUpdateCounts()
	// When a comment arrives before its parent post, the post update below returns 0 rows
	// and we log a warning. Later, when the post is indexed, the post consumer reconciles
	// comment_count by counting all pre-existing comments. This ensures accurate counts
	// despite out-of-order Jetstream event delivery.
	//
	// Test coverage: TestPostConsumer_CommentCountReconciliation in post_consumer_test.go
	if serverBanned {
		if err := c.writeCreateNotificationsAfterCounts(ctx, tx, comment, true, repairKeptNotifications); err != nil {
			return err
		}
		if err := c.commitCommentWrite(ctx, tx, comment.URI); err != nil {
			return fmt.Errorf("commit hidden comment: %w", err)
		}
		return nil
	}
	if isResurrectionWithSameParent {
		log.Printf("Resurrection with same parent - skipping parent count increment for: %s", comment.URI)
		if c.notifications != nil && !skipCreateFanout {
			if err := c.writeCommentCreateNotifications(ctx, tx, comment); err != nil {
				return err
			}
		}
		if c.notifications != nil {
			if err := c.notifications.DeleteReplyRecipientMentionsTx(ctx, tx, comment.URI); err != nil {
				return fmt.Errorf("repair resurrected comment notifications: %w", err)
			}
		}
		if err := c.commitCommentWrite(ctx, tx, comment.URI); err != nil {
			return fmt.Errorf("failed to commit transaction: %w", err)
		}
		return nil
	}

	// The parent's collection is the only thing that says which table to count
	// into. BOTH post collections route to `posts`: a top-level comment on an
	// author-owned post (social.coves.community.postv2) and one on a pre-flip
	// post are the same thread shape over the same table, and until §11's drain
	// retires the deprecated NSID production holds rows of both kinds. Knowing
	// only one of them fails silently — the comment indexes, comment_count never
	// moves, and the thread renders under a post that reports zero replies.
	collection := utils.ExtractCollectionFromURI(comment.ParentURI)

	switch {
	case posts.IsPostCollection(collection):
		// Top-level comment on post - increment posts.comment_count
		// NOTE: No deleted_at filter - we increment even for deleted parents to match reconciliation behavior
		updateQuery := `
			UPDATE posts
			SET comment_count = comment_count + 1
			WHERE uri = $1
		`
		result, err := tx.ExecContext(ctx, updateQuery, comment.ParentURI)
		if err != nil {
			return fmt.Errorf("failed to update post comment_count: %w", err)
		}
		rowsAffected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to check update result: %w", err)
		}
		if rowsAffected == 0 {
			log.Printf("Warning: Post not found: %s (comment indexed anyway)", comment.ParentURI)
		}

	case collection == CommentCollection:
		// Nested reply to comment - update BOTH:
		// 1. Parent comment's reply_count (for thread structure)
		// 2. Root post's comment_count (for total thread count display)
		// NOTE: No deleted_at filter - we increment even for deleted parents to match reconciliation behavior

		// Update parent comment's reply_count
		replyQuery := `
			UPDATE comments
			SET reply_count = reply_count + 1
			WHERE uri = $1
		`
		result, err := tx.ExecContext(ctx, replyQuery, comment.ParentURI)
		if err != nil {
			return fmt.Errorf("failed to update parent reply_count: %w", err)
		}
		rowsAffected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to check reply update result: %w", err)
		}
		if rowsAffected == 0 {
			log.Printf("Warning: Parent comment not found: %s (comment indexed anyway)", comment.ParentURI)
		}

		// Also increment root post's comment_count for total thread count
		postQuery := `
			UPDATE posts
			SET comment_count = comment_count + 1
			WHERE uri = $1
		`
		result, err = tx.ExecContext(ctx, postQuery, comment.RootURI)
		if err != nil {
			return fmt.Errorf("failed to update root post comment_count: %w", err)
		}
		rowsAffected, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to check post update result: %w", err)
		}
		if rowsAffected == 0 {
			log.Printf("Warning: Root post not found: %s (comment indexed anyway)", comment.RootURI)
		}

	default:
		// Unknown or unsupported parent collection
		// Comment is still indexed, we just don't update parent counts
		log.Printf("Comment parent has unsupported collection: %s (comment indexed, parent count not updated)", collection)
		if err := c.writeCreateNotificationsAfterCounts(ctx, tx, comment, skipCreateFanout, repairKeptNotifications); err != nil {
			return err
		}
		if commitErr := c.commitCommentWrite(ctx, tx, comment.URI); commitErr != nil {
			return fmt.Errorf("failed to commit transaction: %w", commitErr)
		}
		return nil
	}

	if err := c.writeCreateNotificationsAfterCounts(ctx, tx, comment, skipCreateFanout, repairKeptNotifications); err != nil {
		return err
	}

	// Commit transaction
	if err := c.commitCommentWrite(ctx, tx, comment.URI); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

// writeCommentEditNotifications writes the mentions an edit adds in the edit's
// transaction. record carries the edit's URI, CID, author and Jetstream event time,
// with the threading and creation time read under lock; facets are the edit's new facets.
func (c *CommentEventConsumer) writeCommentEditNotifications(ctx context.Context, tx *sql.Tx, record notifications.CommentRecord, facets *string, storedFacets string) error {
	if facets != nil {
		record.FacetsJSON = *facets
	}
	intents, err := notifications.FanoutCommentEdit(ctx, c.notifications.LookupsTx(tx), c.bridgeTrust, record, storedFacets)
	if err != nil {
		return fmt.Errorf("compute comment edit notifications: %w", err)
	}
	if err := c.notifications.ApplyTx(ctx, tx, intents); err != nil {
		return fmt.Errorf("write comment edit notifications: %w", err)
	}
	return nil
}

// writeCreateNotificationsAfterCounts runs create fan-out for a new comment or a
// different-parent resurrection, after the parent and root count updates. Those
// updates lock the new reply recipient's content row before any notification row
// is touched, the order account erasure also uses, so the repair cannot deadlock
// with erasure of that recipient.
//
// skipFanout (an erased actor or a ban-hidden comment) writes no new rows.
// With repairKeptRows, the kept rows are repaired before fan-out, whether or not
// fan-out is skipped. A mention is removed only after fan-out, and only
// when the same recipient now holds a reply row for the record, so a recipient
// whose reply was gated out keeps its mention.
func (c *CommentEventConsumer) writeCreateNotificationsAfterCounts(ctx context.Context, tx *sql.Tx, comment *comments.Comment, skipFanout, repairKeptRows bool) error {
	if c.notifications == nil {
		return nil
	}
	if repairKeptRows {
		subjectURI, err := notifications.CommentReplySubject(ctx, c.notifications.LookupsTx(tx), notifications.CommentRecord{
			ParentURI: comment.ParentURI, RootURI: comment.RootURI,
		})
		if err != nil {
			return fmt.Errorf("resolve resurrected comment reply subject: %w", err)
		}
		if err := c.notifications.RepairResurrectedCommentNotificationsTx(ctx, tx, comment.URI, subjectURI, comment.RootURI); err != nil {
			return fmt.Errorf("repair resurrected comment notifications: %w", err)
		}
	}
	if !skipFanout {
		if err := c.writeCommentCreateNotifications(ctx, tx, comment); err != nil {
			return err
		}
	}
	if repairKeptRows {
		if err := c.notifications.DeleteReplyRecipientMentionsTx(ctx, tx, comment.URI); err != nil {
			return fmt.Errorf("repair resurrected comment notifications: %w", err)
		}
	}
	return nil
}

// writeCommentCreateNotifications writes eligible reply and mention intents in the index transaction.
func (c *CommentEventConsumer) writeCommentCreateNotifications(ctx context.Context, tx *sql.Tx, comment *comments.Comment) error {
	var facetsJSON string
	if comment.ContentFacets != nil {
		facetsJSON = *comment.ContentFacets
	}
	intents, err := notifications.FanoutCommentCreate(ctx, c.notifications.LookupsTx(tx), c.bridgeTrust, notifications.CommentRecord{
		URI: comment.URI, CID: comment.CID, AuthorDID: comment.CommenterDID,
		ParentURI: comment.ParentURI, RootURI: comment.RootURI, CreatedAt: comment.CreatedAt,
		FacetsJSON: facetsJSON,
	})
	if err != nil {
		return fmt.Errorf("compute comment notifications: %w", err)
	}
	if err := c.notifications.ApplyTx(ctx, tx, intents); err != nil {
		return fmt.Errorf("write comment notifications: %w", err)
	}
	return nil
}

// validateCommentEvent performs security validation on comment events
func (c *CommentEventConsumer) validateCommentEvent(ctx context.Context, repoDID string, comment *CommentRecordFromJetstream) error {
	// SECURITY: Comments MUST come from user repositories (repo owner = commenter DID)
	// The repository owner (repoDID) IS the commenter - comments are stored in user repos.
	//
	// We do NOT check if the user exists in AppView because:
	// 1. Comment events may arrive before user events in Jetstream (race condition)
	// 2. The comment came from the user's PDS repository (authenticated by PDS)
	// 3. The database FK constraint was removed to allow out-of-order indexing
	// 4. Orphaned comments (from never-indexed users) are harmless
	//
	// Security is maintained because:
	// - Comment must come from user's own PDS repository (verified by atProto)
	// - Fake DIDs will fail PDS authentication

	// All rejections below are PERMANENT (ErrPermanentEvent): they depend only on
	// the immutable event payload, so retries and redrives would fail identically.

	// Validate DID format (basic sanity check)
	if !strings.HasPrefix(repoDID, "did:") {
		return fmt.Errorf("%w: invalid commenter DID format: %s", ErrPermanentEvent, repoDID)
	}

	// Validate content is not empty (required per lexicon) unless the comment
	// carries images: an image-only comment may have empty content.
	if comment.Content == "" && !richtext.EmbedHasImages(comment.Embed) {
		return fmt.Errorf("%w: comment content is required", ErrPermanentEvent)
	}

	// Validate content length against the lexicon (defensive check - PDS should enforce this).
	// The byte check runs first so oversized content is rejected before grapheme counting.
	if len(comment.Content) > MaxCommentContentBytes {
		return fmt.Errorf("%w: comment content exceeds maximum length (%d bytes): got %d bytes", ErrPermanentEvent, MaxCommentContentBytes, len(comment.Content))
	}
	if graphemes := uniseg.GraphemeClusterCount(comment.Content); graphemes > MaxCommentContentGraphemes {
		return fmt.Errorf("%w: comment content exceeds maximum length (%d graphemes): got %d graphemes", ErrPermanentEvent, MaxCommentContentGraphemes, graphemes)
	}

	// Validate reply references exist
	if comment.Reply.Root.URI == "" || comment.Reply.Root.CID == "" {
		return fmt.Errorf("%w: invalid root reference: must have both URI and CID", ErrPermanentEvent)
	}

	if comment.Reply.Parent.URI == "" || comment.Reply.Parent.CID == "" {
		return fmt.Errorf("%w: invalid parent reference: must have both URI and CID", ErrPermanentEvent)
	}

	// Validate AT-URI structure for root and parent
	if err := validateATURI(comment.Reply.Root.URI); err != nil {
		return fmt.Errorf("%w: invalid root URI: %v", ErrPermanentEvent, err)
	}

	if err := validateATURI(comment.Reply.Parent.URI); err != nil {
		return fmt.Errorf("%w: invalid parent URI: %v", ErrPermanentEvent, err)
	}

	if err := validateEmbedImageCount(comment.Embed); err != nil {
		return err
	}

	return nil
}

// validateATURI performs basic structure validation on AT-URIs
// Format: at://did:method:id/collection/rkey
// This is defensive validation - we trust PDS but catch obviously malformed URIs
func validateATURI(uri string) error {
	if !strings.HasPrefix(uri, ATProtoScheme) {
		return fmt.Errorf("must start with %s", ATProtoScheme)
	}

	// Remove at:// prefix and split by /
	withoutScheme := strings.TrimPrefix(uri, ATProtoScheme)
	parts := strings.Split(withoutScheme, "/")

	// Must have at least 3 parts: did, collection, rkey
	if len(parts) < 3 {
		return fmt.Errorf("invalid structure (expected at://did/collection/rkey)")
	}

	// First part should be a DID
	if !strings.HasPrefix(parts[0], "did:") {
		return fmt.Errorf("repository identifier must be a DID")
	}

	// Collection and rkey should not be empty
	if parts[1] == "" || parts[2] == "" {
		return fmt.Errorf("collection and rkey cannot be empty")
	}

	return nil
}

// CommentRecordFromJetstream represents a comment record as received from Jetstream
// Matches social.coves.community.comment lexicon
type CommentRecordFromJetstream struct {
	Labels       interface{}                `json:"labels,omitempty"`
	Embed        map[string]interface{}     `json:"embed,omitempty"`
	BridgedStats *BridgedStatsFromJetstream `json:"bridgedStats,omitempty"`
	Reply        ReplyRefFromJetstream      `json:"reply"`
	Type         string                     `json:"$type"`
	Content      string                     `json:"content"`
	CreatedAt    string                     `json:"createdAt"`
	Facets       []interface{}              `json:"facets,omitempty"`
	Langs        []string                   `json:"langs,omitempty"`
}

// ReplyRefFromJetstream represents the threading structure
type ReplyRefFromJetstream struct {
	Root   StrongRefFromJetstream `json:"root"`
	Parent StrongRefFromJetstream `json:"parent"`
}

// parseCommentRecord parses a comment record from Jetstream event data
func parseCommentRecord(record map[string]interface{}) (*CommentRecordFromJetstream, error) {
	// Marshal to JSON and back for proper type conversion
	recordJSON, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal record: %w", err)
	}

	var comment CommentRecordFromJetstream
	if err := json.Unmarshal(recordJSON, &comment); err != nil {
		// PERMANENT: the record's shape doesn't match the lexicon; replaying the
		// identical bytes can never parse differently.
		return nil, fmt.Errorf("%w: failed to unmarshal comment record: %v", ErrPermanentEvent, err)
	}
	embed, err := canonicalizeRecordEmbed(comment.Embed)
	if err != nil {
		return nil, err
	}
	comment.Embed = embed

	// Validate required fields. PERMANENT: structurally invalid forever.
	// The content field must be present; it may be empty only when the comment
	// carries images.
	if content, present := record["content"]; !present || content == nil {
		return nil, fmt.Errorf("%w: comment record missing content field", ErrPermanentEvent)
	}
	if comment.Content == "" && !richtext.EmbedHasImages(comment.Embed) {
		return nil, fmt.Errorf("%w: comment record missing content field", ErrPermanentEvent)
	}

	if comment.CreatedAt == "" {
		return nil, fmt.Errorf("%w: comment record missing createdAt field", ErrPermanentEvent)
	}

	return &comment, nil
}

// serializeOptionalFields serializes facets, embed, and labels from a comment record to JSON strings
// Returns nil pointers for empty/nil fields (DRY helper to avoid duplication)
// Returns an error if any non-empty field fails to serialize (prevents silent data loss)
// Facets whose byte ranges fall outside the content (or are otherwise structurally
// invalid) are dropped rather than failing the event: firehose records from federated
// repos cannot be rejected back to their author, and clients must never receive
// ranges that slice outside the content. The input record is not mutated.
// uri is used only for the drop log line.
func serializeOptionalFields(commentRecord *CommentRecordFromJetstream, uri string) (facetsJSON, embedJSON, labelsJSON *string, err error) {
	// Sanitize + serialize facets if any survive
	if len(commentRecord.Facets) > 0 {
		kept, dropped := richtext.SanitizeFacets(commentRecord.Facets, len(commentRecord.Content))
		if dropped > 0 {
			log.Printf("Warning: dropped %d invalid facet(s) on comment %s during indexing", dropped, uri)
		}
		if len(kept) > 0 {
			facetsBytes, marshalErr := json.Marshal(kept)
			if marshalErr != nil {
				return nil, nil, nil, fmt.Errorf("failed to serialize facets: %w", marshalErr)
			}
			facetsStr := string(facetsBytes)
			facetsJSON = &facetsStr
		}
	}

	// Serialize embed if present
	if len(commentRecord.Embed) > 0 {
		embedBytes, marshalErr := json.Marshal(commentRecord.Embed)
		if marshalErr != nil {
			return nil, nil, nil, fmt.Errorf("failed to serialize embed: %w", marshalErr)
		}
		embedStr := string(embedBytes)
		embedJSON = &embedStr
	}

	// Serialize labels if present
	if commentRecord.Labels != nil {
		labelsBytes, marshalErr := json.Marshal(commentRecord.Labels)
		if marshalErr != nil {
			return nil, nil, nil, fmt.Errorf("failed to serialize labels: %w", marshalErr)
		}
		labelsStr := string(labelsBytes)
		labelsJSON = &labelsStr
	}

	return facetsJSON, embedJSON, labelsJSON, nil
}
