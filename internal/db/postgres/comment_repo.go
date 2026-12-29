package postgres

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"Coves/internal/core/comments"

	"github.com/lib/pq"
)

type postgresCommentRepo struct {
	db *sql.DB
	accountRestriction
}

// NewCommentRepository creates a new PostgreSQL comment repository. Its read
// paths treat accounts restricted by the WithAccountRestrictionAuthority
// option's instance as restricted.
func NewCommentRepository(db *sql.DB, options ...AccountRestrictionOption) comments.Repository {
	return &postgresCommentRepo{db: db, accountRestriction: newAccountRestriction(options)}
}

// Create inserts a new comment into the comments table
// Called by Jetstream consumer after comment is created on PDS
// Idempotent: Returns success if comment already exists (for Jetstream replays)
func (r *postgresCommentRepo) Create(ctx context.Context, comment *comments.Comment) error {
	query := `
		INSERT INTO comments (
			uri, cid, rkey, commenter_did,
			root_uri, root_cid, parent_uri, parent_cid,
			content, content_facets, embed, content_labels, langs,
			created_at, indexed_at
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, $8,
			$9, $10, $11, $12, $13,
			$14, NOW()
		)
		ON CONFLICT (uri) DO NOTHING
		RETURNING id, indexed_at
	`

	err := r.db.QueryRowContext(
		ctx, query,
		comment.URI, comment.CID, comment.RKey, comment.CommenterDID,
		comment.RootURI, comment.RootCID, comment.ParentURI, comment.ParentCID,
		comment.Content, comment.ContentFacets, comment.Embed, comment.ContentLabels, pq.Array(comment.Langs),
		comment.CreatedAt,
	).Scan(&comment.ID, &comment.IndexedAt)

	// ON CONFLICT DO NOTHING returns no rows if duplicate - this is OK (idempotent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // Comment already exists, no error for idempotency
	}

	if err != nil {
		// Check for unique constraint violation
		if strings.Contains(err.Error(), "duplicate key") {
			return comments.ErrCommentAlreadyExists
		}

		return fmt.Errorf("failed to insert comment: %w", err)
	}

	return nil
}

// Update modifies an existing comment's content fields
// Called by Jetstream consumer after comment is updated on PDS
// Preserves native vote counts and created_at timestamp.
//
// The consumer passes the INCOMING bridgedStats candidate in comment.Bridged* and
// comment.BridgedStatsAsOf (nil asOf => the record carried no applicable bridgedStats).
// The bridged columns are overwritten ATOMICALLY only when an incoming asOf is present
// and is newer-or-equal to the stored bridged_stats_as_of (NULL stored => first
// application). Doing the regression comparison inside this UPDATE (rather than
// read-check-write in the consumer) makes it race-free. score is always recomputed
// inclusive of native + whichever bridged counts win, so concurrent native votes are
// never clobbered. $10 is the incoming asOf; the stored asOf is read from the row.
func (r *postgresCommentRepo) Update(ctx context.Context, comment *comments.Comment) error {
	query := `
		UPDATE comments
		SET
			cid = $1,
			content = $2,
			content_facets = $3,
			embed = $4,
			content_labels = $5,
			langs = $6,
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
		WHERE uri = $7 AND deleted_at IS NULL
		RETURNING id, indexed_at, created_at, upvote_count, downvote_count, score, reply_count
	`

	err := r.db.QueryRowContext(
		ctx, query,
		comment.CID,
		comment.Content,
		comment.ContentFacets,
		comment.Embed,
		comment.ContentLabels,
		pq.Array(comment.Langs),
		comment.URI,
		comment.BridgedUpvoteCount,
		comment.BridgedDownvoteCount,
		comment.BridgedStatsAsOf,
	).Scan(
		&comment.ID,
		&comment.IndexedAt,
		&comment.CreatedAt,
		&comment.UpvoteCount,
		&comment.DownvoteCount,
		&comment.Score,
		&comment.ReplyCount,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return comments.ErrCommentNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to update comment: %w", err)
	}

	return nil
}

// GetByURI retrieves a comment by its AT-URI
//
// This is a DISPLAY read: like every other read path (ListByParent, ListByRoot,
// GetByURIsBatch, ...) it folds the bridge-asserted aggregates into the displayed
// upvote/downvote counts (upvote_count + bridged_upvote_count, etc.) so federated
// content shows the origin platform's votes. The Jetstream update path does NOT use
// this to run its regression guard — it issues a dedicated raw-columns query so it can
// reason about the separate native and bridged aggregates (see comment_consumer's
// updateComment); folding here would conflate them.
func (r *postgresCommentRepo) GetByURI(ctx context.Context, uri string) (*comments.Comment, error) {
	query := `
		SELECT
			id, uri, cid, rkey, commenter_did,
			root_uri, root_cid, parent_uri, parent_cid,
			content, content_facets, embed, content_labels, langs,
			created_at, indexed_at, deleted_at, deletion_reason, deleted_by, hide_reason,
			upvote_count + bridged_upvote_count AS upvote_count, downvote_count + bridged_downvote_count AS downvote_count, score, reply_count
		FROM comments
		WHERE uri = $1
	`

	var comment comments.Comment
	var langs pq.StringArray

	err := r.db.QueryRowContext(ctx, query, uri).Scan(
		&comment.ID, &comment.URI, &comment.CID, &comment.RKey, &comment.CommenterDID,
		&comment.RootURI, &comment.RootCID, &comment.ParentURI, &comment.ParentCID,
		&comment.Content, &comment.ContentFacets, &comment.Embed, &comment.ContentLabels, &langs,
		&comment.CreatedAt, &comment.IndexedAt, &comment.DeletedAt, &comment.DeletionReason, &comment.DeletedBy, &comment.HideReason,
		&comment.UpvoteCount, &comment.DownvoteCount, &comment.Score, &comment.ReplyCount,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, comments.ErrCommentNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get comment by URI: %w", err)
	}

	comment.Langs = langs

	return &comment, nil
}

// Delete soft-deletes a comment (sets deleted_at)
// Called by Jetstream consumer after comment is deleted from PDS
// Idempotent: Returns success if comment already deleted
// Deprecated: Use SoftDeleteWithReason for new code to preserve thread structure
//
// KNOWN DEFECT: this sets deleted_at and blanks nothing, while every
// thread-shaped read below deliberately serves rows with deleted_at set. A
// comment removed through here keeps serving its full text, facets and embed
// to anonymous callers. No production caller remains (the consumer uses
// SoftDeleteWithReasonTx), but the method is still on the exported Repository
// interface (see TestCommentRepo_DeleteLeavesTheTextReadable).
func (r *postgresCommentRepo) Delete(ctx context.Context, uri string) error {
	query := `
		UPDATE comments
		SET deleted_at = NOW()
		WHERE uri = $1 AND deleted_at IS NULL
	`

	result, err := r.db.ExecContext(ctx, query, uri)
	if err != nil {
		return fmt.Errorf("failed to delete comment: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to check delete result: %w", err)
	}

	// Idempotent: If no rows affected, comment already deleted (OK for Jetstream replays)
	if rowsAffected == 0 {
		return nil
	}

	return nil
}

// SoftDeleteWithReason performs a soft delete that blanks content but preserves thread structure
// This allows deleted comments to appear as "[deleted]" placeholders in thread views
// Idempotent: Returns success if comment already deleted
// Validates that reason is a known deletion reason constant
func (r *postgresCommentRepo) SoftDeleteWithReason(ctx context.Context, uri, reason, deletedByDID string) error {
	// Validate deletion reason
	if reason != comments.DeletionReasonAuthor && reason != comments.DeletionReasonModerator {
		return fmt.Errorf("invalid deletion reason: %s", reason)
	}

	_, err := r.SoftDeleteWithReasonTx(ctx, nil, uri, reason, deletedByDID)
	return err
}

// SoftDeleteWithReasonTx performs a soft delete within an optional transaction
// If tx is nil, runs in a transaction of its own
// Returns rows affected count for callers that need to check idempotency
// This method is used by both the repository and the Jetstream consumer
func (r *postgresCommentRepo) SoftDeleteWithReasonTx(ctx context.Context, tx *sql.Tx, uri, reason, deletedByDID string) (int64, error) {
	if tx == nil {
		// The delete and the snapshot withdrawal below commit together.
		ownTx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return 0, fmt.Errorf("failed to begin comment delete transaction: %w", err)
		}
		defer func() {
			if rollbackErr := ownTx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				log.Printf("Failed to roll back comment delete transaction: %v", rollbackErr)
			}
		}()
		rowsAffected, err := r.SoftDeleteWithReasonTx(ctx, ownTx, uri, reason, deletedByDID)
		if err != nil {
			return 0, err
		}
		if err := ownTx.Commit(); err != nil {
			return 0, fmt.Errorf("failed to commit comment delete: %w", err)
		}
		return rowsAffected, nil
	}

	query := `
		UPDATE comments
		SET
			content = '',
			content_facets = NULL,
			embed = NULL,
			content_labels = NULL,
			deleted_at = NOW(),
			deletion_reason = $2,
			deleted_by = $3
		WHERE uri = $1 AND deleted_at IS NULL
	`

	result, err := tx.ExecContext(ctx, query, uri, reason, deletedByDID)
	if err != nil {
		return 0, fmt.Errorf("failed to soft delete comment: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to check delete result: %w", err)
	}

	if rowsAffected > 0 && reason == comments.DeletionReasonAuthor {
		// The author's delete withdraws the comment's removal snapshots from the
		// public log for good, even if a new record later re-creates the URI. This
		// runs after the UPDATE above, which waits on an in-flight removal's share
		// lock on the comment row, so under READ COMMITTED this statement sees
		// that removal's committed snapshot.
		if _, err := tx.ExecContext(ctx, `
			UPDATE moderation_content_snapshots snapshot
			SET author_deleted_at = NOW()
			FROM moderation_actions action
			WHERE action.id = snapshot.action_id
			  AND action.subject_uri = $1
			  AND snapshot.author_deleted_at IS NULL
		`, uri); err != nil {
			return 0, fmt.Errorf("failed to withdraw removal snapshots of deleted comment: %w", err)
		}
	}

	return rowsAffected, nil
}

// ListByRoot retrieves all comments in a thread (flat), including deleted ones
// Used for fetching entire comment threads on posts
// Includes deleted comments to preserve thread structure (shown as "[deleted]" placeholders)
func (r *postgresCommentRepo) ListByRoot(ctx context.Context, rootURI string, limit, offset int) ([]*comments.Comment, error) {
	query := `
		SELECT
			id, uri, cid, rkey, commenter_did,
			root_uri, root_cid, parent_uri, parent_cid,
			content, content_facets, embed, content_labels, langs,
			created_at, indexed_at, deleted_at, deletion_reason, deleted_by, hide_reason,
			upvote_count + bridged_upvote_count AS upvote_count, downvote_count + bridged_downvote_count AS downvote_count, score, reply_count
		FROM comments
		WHERE root_uri = $1
		ORDER BY created_at ASC
		LIMIT $2 OFFSET $3
	`

	rows, err := r.db.QueryContext(ctx, query, rootURI, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list comments by root: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("Failed to close rows: %v", err)
		}
	}()

	var result []*comments.Comment
	for rows.Next() {
		var comment comments.Comment
		var langs pq.StringArray

		err := rows.Scan(
			&comment.ID, &comment.URI, &comment.CID, &comment.RKey, &comment.CommenterDID,
			&comment.RootURI, &comment.RootCID, &comment.ParentURI, &comment.ParentCID,
			&comment.Content, &comment.ContentFacets, &comment.Embed, &comment.ContentLabels, &langs,
			&comment.CreatedAt, &comment.IndexedAt, &comment.DeletedAt, &comment.DeletionReason, &comment.DeletedBy, &comment.HideReason,
			&comment.UpvoteCount, &comment.DownvoteCount, &comment.Score, &comment.ReplyCount,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan comment: %w", err)
		}

		comment.Langs = langs
		result = append(result, &comment)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating comments: %w", err)
	}

	return result, nil
}

// ListByParent retrieves direct replies to a post or comment, including deleted ones
// Used for building nested/threaded comment views
// Includes deleted comments to preserve thread structure (shown as "[deleted]" placeholders)
func (r *postgresCommentRepo) ListByParent(ctx context.Context, parentURI string, limit, offset int) ([]*comments.Comment, error) {
	query := `
		SELECT
			id, uri, cid, rkey, commenter_did,
			root_uri, root_cid, parent_uri, parent_cid,
			content, content_facets, embed, content_labels, langs,
			created_at, indexed_at, deleted_at, deletion_reason, deleted_by, hide_reason,
			upvote_count + bridged_upvote_count AS upvote_count, downvote_count + bridged_downvote_count AS downvote_count, score, reply_count
		FROM comments
		WHERE parent_uri = $1
		ORDER BY created_at ASC
		LIMIT $2 OFFSET $3
	`

	rows, err := r.db.QueryContext(ctx, query, parentURI, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list comments by parent: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("Failed to close rows: %v", err)
		}
	}()

	var result []*comments.Comment
	for rows.Next() {
		var comment comments.Comment
		var langs pq.StringArray

		err := rows.Scan(
			&comment.ID, &comment.URI, &comment.CID, &comment.RKey, &comment.CommenterDID,
			&comment.RootURI, &comment.RootCID, &comment.ParentURI, &comment.ParentCID,
			&comment.Content, &comment.ContentFacets, &comment.Embed, &comment.ContentLabels, &langs,
			&comment.CreatedAt, &comment.IndexedAt, &comment.DeletedAt, &comment.DeletionReason, &comment.DeletedBy, &comment.HideReason,
			&comment.UpvoteCount, &comment.DownvoteCount, &comment.Score, &comment.ReplyCount,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan comment: %w", err)
		}

		comment.Langs = langs
		result = append(result, &comment)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating comments: %w", err)
	}

	return result, nil
}

// CountByParent counts direct replies to a post or comment
// Used for showing reply counts in threading UI
// NOTE: Includes deleted comments since they're shown as "[deleted]" placeholders
func (r *postgresCommentRepo) CountByParent(ctx context.Context, parentURI string) (int, error) {
	query := `
		SELECT COUNT(*)
		FROM comments
		WHERE parent_uri = $1
	`

	var count int
	err := r.db.QueryRowContext(ctx, query, parentURI).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count comments by parent: %w", err)
	}

	return count, nil
}

// ListByCommenter retrieves all active comments by a specific user
// Used for user comment history - filters out deleted comments
func (r *postgresCommentRepo) ListByCommenter(ctx context.Context, commenterDID string, limit, offset int) ([]*comments.Comment, error) {
	query := `
		SELECT
			id, uri, cid, rkey, commenter_did,
			root_uri, root_cid, parent_uri, parent_cid,
			content, content_facets, embed, content_labels, langs,
			created_at, indexed_at, deleted_at, deletion_reason, deleted_by, hide_reason,
			upvote_count + bridged_upvote_count AS upvote_count, downvote_count + bridged_downvote_count AS downvote_count, score, reply_count
		FROM comments
		WHERE commenter_did = $1 AND deleted_at IS NULL
		ORDER BY created_at DESC
		LIMIT $2 OFFSET $3
	`

	rows, err := r.db.QueryContext(ctx, query, commenterDID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list comments by commenter: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("Failed to close rows: %v", err)
		}
	}()

	var result []*comments.Comment
	for rows.Next() {
		var comment comments.Comment
		var langs pq.StringArray

		err := rows.Scan(
			&comment.ID, &comment.URI, &comment.CID, &comment.RKey, &comment.CommenterDID,
			&comment.RootURI, &comment.RootCID, &comment.ParentURI, &comment.ParentCID,
			&comment.Content, &comment.ContentFacets, &comment.Embed, &comment.ContentLabels, &langs,
			&comment.CreatedAt, &comment.IndexedAt, &comment.DeletedAt, &comment.DeletionReason, &comment.DeletedBy, &comment.HideReason,
			&comment.UpvoteCount, &comment.DownvoteCount, &comment.Score, &comment.ReplyCount,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan comment: %w", err)
		}

		comment.Langs = langs
		result = append(result, &comment)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating comments: %w", err)
	}

	return result, nil
}

// ListByCommenterWithCursor retrieves comments by a user with cursor-based pagination
// Used for user profile comment history (social.coves.actor.getComments)
// Supports optional community filtering and returns next page cursor
// Uses chronological ordering (newest first) with composite key cursor for stable pagination
// Excludes comments removed directly or under a removed root before pagination,
// except that the author viewing their own activity keeps community-removed comments.
func (r *postgresCommentRepo) ListByCommenterWithCursor(ctx context.Context, req comments.ListByCommenterRequest) ([]*comments.Comment, *string, error) {
	// Parse cursor for pagination
	cursorFilter, cursorValues, err := r.parseCommenterCursor(req.Cursor)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid cursor: %w", err)
	}

	// Build community filter if provided
	// Parameter numbering: $1=commenterDID, $2=limit+1 (for pagination detection)
	// Cursor values (if present) use $3 and $4, then the community DID and the
	// viewer DID the visibility predicate binds.
	//
	// SECURITY (docs/POSTS.md §6.2 lists "comment community filters" among the
	// read paths that must use the visibility predicate): naming a community in this query is a claim about that
	// community's scope, so the roots it selects must be the posts that community
	// actually ADMITTED. Under author-owned posts anyone can write a postv2 naming
	// any community, and the comment consumer indexes a comment whatever its root
	// is — so a bare `community_did = $n` subquery lets an attacker comment on
	// their own never-accepted post and have the comment served back, in full,
	// inside a listing clients render as "this user's comments in <community>".
	// That is the removed write barrier being rebuilt one table over.
	//
	// The subquery therefore runs the SAME centralized predicate every other posts
	// read path runs (visiblePostsJoin) plus the soft-delete gate, with the
	// viewer's DID bound so the author keeps the carve-out over their own
	// pending/rejected/removed posts and nobody else gains it. Reusing the helper
	// rather than hand-rolling the status rule is the point: a second copy of the
	// predicate is a second thing to forget to update.
	var communityFilter string
	var communityValue []interface{}
	var communityParam, viewerParam int
	paramOffset := 2 + len(cursorValues) // Start after $1, $2, and any cursor params
	filterByCommunity := req.CommunityDID != nil && *req.CommunityDID != ""
	if filterByCommunity {
		paramOffset++
		communityParam = paramOffset
		paramOffset++
		viewerParam = paramOffset
		communityValue = append(communityValue, *req.CommunityDID, req.ViewerDID)
	}
	// The author keeps their own community-removed comments and comments with a
	// recorded hide reason (community ban, or a ban check still pending) in their
	// activity (the comment service attributes a removal); instance removals and
	// removed roots stay hidden from everyone. A restricted commenter's
	// comments (accountRestrictedSQL), and comments whose parent chain reaches a
	// post in a community under an active instance removal
	// (commentChainCommunitySQL, communityRemovedSQL), are listed only to the
	// commenter.
	authorViewerParam := paramOffset + 1
	authorityParam := paramOffset + 2
	if filterByCommunity {
		visJoin, visWhere := visiblePostsJoin(viewerParam, authorityParam)
		communityFilter = fmt.Sprintf(`AND c.root_uri IN (
				SELECT p.uri
				FROM posts p%s
				WHERE p.community_did = $%d
					AND p.deleted_at IS NULL
					AND %s
			)
			AND %s`, visJoin, communityParam, visWhere, commentServedUnderDeclaredRootPredicate(viewerParam))
	}

	// Build complete query with JOINs and filters
	// LEFT JOIN prevents data loss when user record hasn't been indexed yet
	query := fmt.Sprintf(`
		SELECT
			c.id, c.uri, c.cid, c.rkey, c.commenter_did,
			c.root_uri, c.root_cid, c.parent_uri, c.parent_cid,
			c.content, c.content_facets, c.embed, c.content_labels, c.langs,
			c.created_at, c.indexed_at, c.deleted_at, c.deletion_reason, c.deleted_by, c.hide_reason,
			c.upvote_count + c.bridged_upvote_count AS upvote_count, c.downvote_count + c.bridged_downvote_count AS downvote_count, c.score, c.reply_count,
			COALESCE(u.handle, c.commenter_did) as author_handle,
			COALESCE(%[6]s, '') AS chain_community
		FROM comments c
		LEFT JOIN users u ON c.commenter_did = u.did
		WHERE c.commenter_did = $1
			AND c.deleted_at IS NULL
			AND NOT EXISTS (
				SELECT 1 FROM moderation_decisions d
				WHERE d.kind = 'removal' AND d.active
					AND (d.subject_uri = c.root_uri
						OR (d.subject_uri = c.uri AND NOT (d.scope_kind = 'community' AND $%[1]d = c.commenter_did)))
			)
			AND (c.hide_reason IS NULL OR $%[1]d = c.commenter_did)
			AND %[4]s
			AND ($%[1]d = c.commenter_did OR NOT %[5]s)
			%[2]s
			%[3]s
		ORDER BY c.created_at DESC, c.uri DESC
		LIMIT $2
	`, authorViewerParam, communityFilter, cursorFilter,
		visibleToViewerUnlessRestrictedSQL("c.commenter_did", fmt.Sprintf("$%d", authorViewerParam), fmt.Sprintf("$%d", authorityParam)),
		communityRemovedSQL(commentChainCommunitySQL("c"), fmt.Sprintf("$%d", authorityParam)),
		commentChainCommunitySQL("c"))

	// Prepare query arguments
	args := []interface{}{req.CommenterDID, req.Limit + 1} // +1 to detect next page
	args = append(args, cursorValues...)
	args = append(args, communityValue...)
	args = append(args, req.ViewerDID, r.authorityDID)

	// Execute query
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to query comments by commenter: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("Failed to close rows: %v", err)
		}
	}()

	// Scan results
	var result []*comments.Comment
	for rows.Next() {
		var comment comments.Comment
		var langs pq.StringArray
		var authorHandle string

		err := rows.Scan(
			&comment.ID, &comment.URI, &comment.CID, &comment.RKey, &comment.CommenterDID,
			&comment.RootURI, &comment.RootCID, &comment.ParentURI, &comment.ParentCID,
			&comment.Content, &comment.ContentFacets, &comment.Embed, &comment.ContentLabels, &langs,
			&comment.CreatedAt, &comment.IndexedAt, &comment.DeletedAt, &comment.DeletionReason, &comment.DeletedBy, &comment.HideReason,
			&comment.UpvoteCount, &comment.DownvoteCount, &comment.Score, &comment.ReplyCount,
			&authorHandle, &comment.CommunityDID,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to scan comment: %w", err)
		}

		comment.Langs = langs
		comment.CommenterHandle = authorHandle
		result = append(result, &comment)
	}

	if err = rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("error iterating comments: %w", err)
	}

	// Handle pagination cursor
	var nextCursor *string
	if len(result) > req.Limit && req.Limit > 0 {
		result = result[:req.Limit]
		lastComment := result[len(result)-1]
		cursorStr := r.buildCommenterCursor(lastComment)
		nextCursor = &cursorStr
	}

	return result, nextCursor, nil
}

// parseCommenterCursor decodes pagination cursor for commenter comments
// Cursor format: createdAt|uri (same as "new" sort for other comment queries)
//
// IMPORTANT: This function returns a filter string with hardcoded parameter numbers ($3, $4).
// The caller (ListByCommenterWithCursor) must ensure parameters are ordered as:
// $1=commenterDID, $2=limit+1, $3=createdAt, $4=uri, then community DID if present.
// If you modify the parameter order in the caller, you must update the filter here.
//
// KNOWN DEFECT: unlike parseCommentCursor below, none of these failures is
// wrapped in comments.ErrInvalidCursor, so a malformed cursor reaches
// actor/get_comments.go:handleCommentServiceError unclassifiable and answers
// 500 instead of 400 (see TestCommentRepo_CommenterCursorErrorsAreNotClassifiable).
func (r *postgresCommentRepo) parseCommenterCursor(cursor *string) (string, []interface{}, error) {
	if cursor == nil || *cursor == "" {
		return "", nil, nil
	}

	// Validate cursor size to prevent DoS via massive base64 strings
	const maxCursorSize = 1024
	if len(*cursor) > maxCursorSize {
		return "", nil, fmt.Errorf("cursor too large: maximum %d bytes", maxCursorSize)
	}

	// Decode base64 cursor
	decoded, err := base64.URLEncoding.DecodeString(*cursor)
	if err != nil {
		return "", nil, fmt.Errorf("invalid cursor encoding")
	}

	// Parse cursor: createdAt|uri
	parts := strings.Split(string(decoded), "|")
	if len(parts) != 2 {
		return "", nil, fmt.Errorf("invalid cursor format")
	}

	createdAt := parts[0]
	uri := parts[1]

	// Validate AT-URI format
	if !strings.HasPrefix(uri, "at://") {
		return "", nil, fmt.Errorf("invalid cursor URI")
	}

	filter := `AND (c.created_at < $3 OR (c.created_at = $3 AND c.uri < $4))`
	return filter, []interface{}{createdAt, uri}, nil
}

// buildCommenterCursor creates pagination cursor from last comment
// Uses createdAt|uri format for stable pagination
func (r *postgresCommentRepo) buildCommenterCursor(comment *comments.Comment) string {
	cursorStr := fmt.Sprintf("%s|%s",
		comment.CreatedAt.Format("2006-01-02T15:04:05.999999999Z07:00"),
		comment.URI)
	return base64.URLEncoding.EncodeToString([]byte(cursorStr))
}

// commentHotRankSQL builds the comment hot-rank SQL expression for a comments-table
// alias and a "now" expression.
//
// Without the age clamp, a comment more than two hours in the future makes the
// POWER base negative. PostgreSQL then errors with "a negative number raised to
// a non-integer power yields a complex result", aborting the whole thread query.
// GREATEST(age, 0) keeps the POWER base >= 2 and makes a future-dated comment rank
// exactly like a brand-new one instead of gaining a boost.
//
// The age is cast to double precision for the same reason as hotRankSQL's: POWER
// over EXTRACT's NUMERIC result costs about 20x the float8 version on every reply
// ranked, and the rank was already a float8.
func commentHotRankSQL(alias, nowExpr string) string {
	return commentHotRankFromValuesSQL(alias+".score", alias+".created_at", nowExpr)
}

// commentHotRankFromValuesSQL builds the same hot-rank expression as commentHotRankSQL
// from any score and created_at expressions. The hot cursor filter uses it to recompute
// the boundary's rank from the cursor's own values: with the same text and the same
// operand types as the row side, both sides of the comparison evaluate bit-identically.
func commentHotRankFromValuesSQL(scoreExpr, createdAtExpr, nowExpr string) string {
	return fmt.Sprintf(
		`LOG(GREATEST(2, %[1]s + 2)) / POWER(GREATEST(EXTRACT(EPOCH FROM (%[3]s - %[2]s))::float8/3600, 0) + 2, 1.8)`,
		scoreExpr, createdAtExpr, nowExpr)
}

// buildCommentSortClause returns the ORDER BY SQL and optional time filter.
// A sort other than hot, top or new returns ErrUnknownCommentSort.
func (r *postgresCommentRepo) buildCommentSortClause(sort, timeframe string) (string, string, error) {
	var orderBy string
	switch sort {
	case "hot":
		// Hot rank DESC, then score DESC as tiebreaker, then created_at DESC, then uri DESC
		orderBy = `hot_rank DESC, c.score DESC, c.created_at DESC, c.uri DESC`
	case "top":
		// Score DESC, then created_at DESC, then uri DESC
		orderBy = `c.score DESC, c.created_at DESC, c.uri DESC`
	case "new":
		// Created at DESC, then uri DESC
		orderBy = `c.created_at DESC, c.uri DESC`
	default:
		return "", "", fmt.Errorf("%w: %q", ErrUnknownCommentSort, sort)
	}

	// Add time filter for "top" sort
	var timeFilter string
	if sort == "top" {
		timeFilter = r.buildCommentTimeFilter(timeframe)
	}

	return orderBy, timeFilter, nil
}

// buildCommentTimeFilter returns SQL filter for timeframe
func (r *postgresCommentRepo) buildCommentTimeFilter(timeframe string) string {
	if timeframe == "" || timeframe == "all" {
		return ""
	}

	var interval string
	switch timeframe {
	case "hour":
		interval = "1 hour"
	case "day":
		interval = "1 day"
	case "week":
		interval = "7 days"
	case "month":
		interval = "30 days"
	case "year":
		interval = "1 year"
	default:
		return ""
	}

	return fmt.Sprintf("AND c.created_at >= NOW() - INTERVAL '%s'", interval)
}

// parseCommentCursor decodes pagination cursor for comments
// All parse failures are wrapped with comments.ErrInvalidCursor so callers can
// surface them as client input errors (HTTP 400) instead of server faults. The hot
// arm also refuses every value its query could not bind or compute with, so a hot
// cursor it accepts cannot make the query fail. The new and top arms do not check
// that far: a createdAt Postgres cannot read, or a top score outside the SQL
// INTEGER range, still fails in the query.
func (r *postgresCommentRepo) parseCommentCursor(cursor *string, sort string) (string, []interface{}, error) {
	if cursor == nil || *cursor == "" {
		return "", nil, nil
	}

	// Validate cursor size to prevent DoS via massive base64 strings
	const maxCursorSize = 1024
	if len(*cursor) > maxCursorSize {
		return "", nil, fmt.Errorf("%w: cursor too large: maximum %d bytes", comments.ErrInvalidCursor, maxCursorSize)
	}

	// Decode base64 cursor
	decoded, err := base64.URLEncoding.DecodeString(*cursor)
	if err != nil {
		return "", nil, fmt.Errorf("%w: invalid base64 encoding", comments.ErrInvalidCursor)
	}

	// Parse cursor based on sort type using | delimiter
	// Format: rankedAt|score|createdAt|uri (for hot)
	//         score|createdAt|uri (for top)
	//         createdAt|uri (for new)
	parts := strings.Split(string(decoded), "|")

	switch sort {
	case "new":
		// Cursor format: createdAt|uri
		if len(parts) != 2 {
			return "", nil, fmt.Errorf("%w: invalid cursor format for new sort", comments.ErrInvalidCursor)
		}

		createdAt := parts[0]
		uri := parts[1]

		// Validate AT-URI format
		if !strings.HasPrefix(uri, "at://") {
			return "", nil, fmt.Errorf("%w: invalid cursor URI", comments.ErrInvalidCursor)
		}

		filter := `AND (c.created_at < $3 OR (c.created_at = $3 AND c.uri < $4))`
		return filter, []interface{}{createdAt, uri}, nil

	case "top":
		// Cursor format: score|createdAt|uri
		if len(parts) != 3 {
			return "", nil, fmt.Errorf("%w: invalid cursor format for top sort", comments.ErrInvalidCursor)
		}

		scoreStr := parts[0]
		createdAt := parts[1]
		uri := parts[2]

		// Parse score as integer
		score := 0
		if _, err := fmt.Sscanf(scoreStr, "%d", &score); err != nil {
			return "", nil, fmt.Errorf("%w: invalid cursor score", comments.ErrInvalidCursor)
		}

		// Validate AT-URI format
		if !strings.HasPrefix(uri, "at://") {
			return "", nil, fmt.Errorf("%w: invalid cursor URI", comments.ErrInvalidCursor)
		}

		filter := `AND (c.score < $3 OR (c.score = $3 AND c.created_at < $4) OR (c.score = $3 AND c.created_at = $4 AND c.uri < $5))`
		return filter, []interface{}{score, createdAt, uri}, nil

	case "hot":
		// Cursor format: rankedAt|score|createdAt|uri
		//
		// rankedAt is the instant page one was ranked at. The comments-hot generator binds it
		// as $3, the rank clock of the SELECT, the ORDER BY and this filter alike, so time
		// decay is identical on every page of a walk. Scores are read live, so a reply
		// whose votes change between pages can still be skipped or served twice. The rank
		// itself is not carried: a printed float loses precision, which drops or repeats
		// replies near the boundary. The boundary's rank is recomputed here from its score
		// and created_at at $3.
		if len(parts) != 4 {
			return "", nil, fmt.Errorf("%w: invalid cursor format for hot sort", comments.ErrInvalidCursor)
		}

		scoreStr := parts[1]
		uri := parts[3]

		// Go's RFC3339 parser reads spellings Postgres refuses, such as a zone offset
		// past ±15:59 or a comma before the fraction, so both timestamps are bound as
		// their own UTC text rather than as the client's. Postgres has no year 0, which
		// the conversion alone can reach (0001-01-01T00:30:00+01:00 is 0000-12-31T23:30Z
		// in UTC), so the year is checked after it.
		rankedAtTime, err := time.Parse(time.RFC3339Nano, parts[0])
		if err != nil {
			return "", nil, fmt.Errorf("%w: invalid cursor rankedAt", comments.ErrInvalidCursor)
		}
		rankedAtTime = rankedAtTime.UTC()
		if rankedAtTime.Year() < 1 {
			return "", nil, fmt.Errorf("%w: invalid cursor rankedAt: before year 1", comments.ErrInvalidCursor)
		}
		rankedAt := rankedAtTime.Format(time.RFC3339Nano)

		// The whole field must be an integer that the rank's score + 2 keeps inside
		// the SQL INTEGER range.
		score, err := strconv.ParseInt(scoreStr, 10, 32)
		if err != nil || score > math.MaxInt32-2 {
			return "", nil, fmt.Errorf("%w: invalid cursor score", comments.ErrInvalidCursor)
		}

		createdAtTime, err := time.Parse(time.RFC3339Nano, parts[2])
		if err != nil {
			return "", nil, fmt.Errorf("%w: invalid cursor createdAt", comments.ErrInvalidCursor)
		}
		createdAtTime = createdAtTime.UTC()
		if createdAtTime.Year() < 1 {
			return "", nil, fmt.Errorf("%w: invalid cursor createdAt: before year 1", comments.ErrInvalidCursor)
		}
		createdAt := createdAtTime.Format(time.RFC3339Nano)

		// Validate AT-URI format
		if !strings.HasPrefix(uri, "at://") {
			return "", nil, fmt.Errorf("%w: invalid cursor URI", comments.ErrInvalidCursor)
		}

		// Rows strictly after the boundary in (hot_rank, score, created_at, uri) DESC
		// order. Both ranks come from one builder, and the casts give the cursor's values
		// the column types (score INTEGER, created_at TIMESTAMPTZ), so the boundary row's
		// own rank is bit-identical on both sides. The row-value comparison is safe
		// because every key is non-null and sorted descending.
		//
		// The boundary is not looked up by URI, so a boundary deleted since the last page
		// does not end the walk. The explicit c.uri <> $6 exclusion covers the boundary
		// reply changing score before the next request only: downvoted, it would rank
		// below its own cursor and be served again. A later page's cursor names another
		// reply, and the old boundary can come back below it.
		rowRank := commentHotRankSQL("c", "$3::timestamptz")
		boundaryRank := commentHotRankFromValuesSQL("$4::integer", "$5::timestamptz", "$3::timestamptz")
		filter := fmt.Sprintf(`AND (%s, c.score, c.created_at, c.uri) < (%s, $4::integer, $5::timestamptz, $6) AND c.uri <> $6`,
			rowRank, boundaryRank)
		return filter, []interface{}{rankedAt, int(score), createdAt, uri}, nil

	default:
		return "", nil, fmt.Errorf("%w: %q", ErrUnknownCommentSort, sort)
	}
}

// buildCommentCursor creates pagination cursor from last comment.
//
// rankedAt is used by the hot sort only: the rank clock of the walk, carried forward
// unchanged so every page ranks as of the instant page one was ranked at. The hot
// cursor carries no rank; the next page recomputes the boundary's rank in SQL.
// A sort other than hot, top or new returns ErrUnknownCommentSort.
func (r *postgresCommentRepo) buildCommentCursor(comment *comments.Comment, sort string, rankedAt time.Time) (string, error) {
	var cursorStr string
	const delimiter = "|"

	switch sort {
	case "new":
		// Format: createdAt|uri
		cursorStr = fmt.Sprintf("%s%s%s",
			comment.CreatedAt.Format("2006-01-02T15:04:05.999999999Z07:00"),
			delimiter,
			comment.URI)

	case "top":
		// Format: score|createdAt|uri
		cursorStr = fmt.Sprintf("%d%s%s%s%s",
			comment.Score,
			delimiter,
			comment.CreatedAt.Format("2006-01-02T15:04:05.999999999Z07:00"),
			delimiter,
			comment.URI)

	case "hot":
		// Format: rankedAt|score|createdAt|uri
		cursorStr = fmt.Sprintf("%s%s%d%s%s%s%s",
			rankedAt.Format(time.RFC3339Nano),
			delimiter,
			comment.Score,
			delimiter,
			comment.CreatedAt.Format("2006-01-02T15:04:05.999999999Z07:00"),
			delimiter,
			comment.URI)

	default:
		return "", fmt.Errorf("%w: %q", ErrUnknownCommentSort, sort)
	}

	return base64.URLEncoding.EncodeToString([]byte(cursorStr)), nil
}

// commentServedUnderDeclaredRootPredicate returns a predicate on comments alias c
// that is true when c may be served under its declared root_uri to the viewer
// bound at viewerParam. The root is chosen by the commenter; community-ban
// classification resolves the community through the parent chain instead (the
// same resolution as CommunityBanRepository.ContentCommunity). A comment whose
// chain reaches an indexed post in a different community than its declared
// root was classified against that other community, so for everyone but its
// author it is not served under the root. A chain that does not resolve is
// left to the comment's recorded pending hide reason.
//
// The chain is walked once per comment: OFFSET 0 keeps the resolved subquery
// from being pulled up, which would inline the walk at each of its two
// references to chain_community and run it twice.
func commentServedUnderDeclaredRootPredicate(viewerParam int) string {
	return fmt.Sprintf(`($%d = c.commenter_did OR (
				SELECT resolved.chain_community IS NULL
					OR resolved.chain_community IS NOT DISTINCT FROM (
						SELECT root_post.community_did FROM posts root_post WHERE root_post.uri = c.root_uri
					)
				FROM (SELECT %s AS chain_community OFFSET 0) resolved
			))`, viewerParam, commentChainCommunitySQL("c"))
}

// commentChainCommunitySQL returns a scalar SQL subquery on comments alias
// commentAlias giving the community_did of the indexed post the comment's
// parent chain reaches; the commenter-chosen root_uri is not used. It is NULL
// while any link of the chain is not indexed, or the chain cycles. Same
// resolution as CommunityBanRepository.ContentCommunity and the comment
// consumer's ban classification. Each step is one probe of the comments.uri
// unique index, then one probe of the posts.uri unique index, so a row costs
// O(thread depth) index lookups. commentAlias must be a fixed SQL alias,
// never a caller-supplied value.
func commentChainCommunitySQL(commentAlias string) string {
	return commentChainPostSQL(commentAlias, "community_did")
}

// commentChainPostSQL is commentChainCommunitySQL for any column of the
// indexed post the parent chain reaches. column must be a fixed column name.
func commentChainPostSQL(commentAlias, column string) string {
	return `(` + commentChainSQL(commentAlias) + `
				SELECT chain_post.` + column + `
				FROM chain
				JOIN posts chain_post ON chain_post.uri = chain.parent_uri
				WHERE NOT EXISTS (SELECT 1 FROM comments chain_parent WHERE chain_parent.uri = chain.parent_uri))`
}

// commentChainSQL is the recursive CTE head of the comment's parent chain: a
// relation chain(uri, parent_uri) holding the comment and each indexed
// ancestor comment. The statement that follows it selects from chain.
func commentChainSQL(commentAlias string) string {
	return `WITH RECURSIVE chain (uri, parent_uri) AS (
					SELECT ` + commentAlias + `.uri, ` + commentAlias + `.parent_uri
					UNION
					SELECT chain_comment.uri, chain_comment.parent_uri
					FROM comments chain_comment JOIN chain ON chain_comment.uri = chain.parent_uri
				)`
}

// GetByRootAndRkey retrieves a comment within a thread (root post) by its record key
// Used to resolve the parentRkey parameter of getComments (comment permalinks)
// Includes deleted comments so a deleted parent still renders as a "[deleted]" placeholder
// with its children preserved.
//
// viewerDID is optional — when non-empty, a comment whose author the viewer has blocked
// is filtered out and reported as ErrCommentNotFound, matching the block filtering
// applied by the comment generators and HydrateComments.
//
// rkeys are TIDs, so a collision between two commenters within one post is astronomically
// unlikely. To stay deterministic if it happens, the earliest indexed comment wins
// (indexed_at ASC, id ASC) and a warning is logged.
func (r *postgresCommentRepo) GetByRootAndRkey(ctx context.Context, rootURI, rkey, viewerDID string) (*comments.Comment, error) {
	// Build optional viewer block filter (only when authenticated viewer is present)
	// $3 is the viewer DID, "" for an anonymous read, who is never the author;
	// $4 is the account-ban authority DID.
	var viewerFilter string
	args := []interface{}{rootURI, rkey, viewerDID, r.authorityDID}
	if viewerDID != "" {
		viewerFilter = "AND NOT EXISTS (SELECT 1 FROM user_blocks WHERE blocker_did = $3 AND blocked_did = c.commenter_did)"
	}

	// LEFT JOIN prevents data loss when user record hasn't been indexed yet
	// COALESCE falls back to DID when handle is NULL (user not yet in users table)
	// LIMIT 2 lets us detect (and log) rkey collisions without fetching everything
	query := fmt.Sprintf(`
		SELECT
			c.id, c.uri, c.cid, c.rkey, c.commenter_did,
			c.root_uri, c.root_cid, c.parent_uri, c.parent_cid,
			c.content, c.content_facets, c.embed, c.content_labels, c.langs,
			c.created_at, c.indexed_at, c.deleted_at, c.deletion_reason, c.deleted_by, c.hide_reason,
			c.upvote_count + c.bridged_upvote_count AS upvote_count, c.downvote_count + c.bridged_downvote_count AS downvote_count, c.score, c.reply_count,
			COALESCE(u.handle, c.commenter_did) as author_handle,
			%s AS commenter_restricted,
			COALESCE(%s, '') AS chain_community
		FROM comments c
		LEFT JOIN users u ON c.commenter_did = u.did
		WHERE c.root_uri = $1 AND c.rkey = $2
			AND %s
			%s
		ORDER BY c.indexed_at ASC, c.id ASC
		LIMIT 2
	`, accountRestrictedSQL("c.commenter_did", "$4"), commentChainCommunitySQL("c"), commentServedUnderDeclaredRootPredicate(3), viewerFilter)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get comment by root and rkey: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("Failed to close rows: %v", err)
		}
	}()

	var result []*comments.Comment
	for rows.Next() {
		var comment comments.Comment
		var langs pq.StringArray
		var authorHandle string

		err := rows.Scan(
			&comment.ID, &comment.URI, &comment.CID, &comment.RKey, &comment.CommenterDID,
			&comment.RootURI, &comment.RootCID, &comment.ParentURI, &comment.ParentCID,
			&comment.Content, &comment.ContentFacets, &comment.Embed, &comment.ContentLabels, &langs,
			&comment.CreatedAt, &comment.IndexedAt, &comment.DeletedAt, &comment.DeletionReason, &comment.DeletedBy, &comment.HideReason,
			&comment.UpvoteCount, &comment.DownvoteCount, &comment.Score, &comment.ReplyCount,
			&authorHandle, &comment.CommenterRestricted, &comment.CommunityDID,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan comment: %w", err)
		}

		comment.Langs = langs
		comment.CommenterHandle = authorHandle
		result = append(result, &comment)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating comments: %w", err)
	}

	if len(result) == 0 {
		return nil, comments.ErrCommentNotFound
	}

	if len(result) > 1 {
		log.Printf("WARN: rkey collision within thread %s: rkey %s matches %s and %s; using earliest indexed",
			rootURI, rkey, result[0].URI, result[1].URI)
	}

	if err := r.loadExcludedReplies(ctx, result[:1]); err != nil {
		return nil, err
	}
	return result[0], nil
}

// GetByURIsBatch retrieves multiple comments by their AT-URIs in a single query
// Returns map[uri]*Comment for efficient lookups without N+1 queries
// Includes deleted comments to preserve thread structure
func (r *postgresCommentRepo) GetByURIsBatch(ctx context.Context, uris []string) (map[string]*comments.Comment, error) {
	if len(uris) == 0 {
		return make(map[string]*comments.Comment), nil
	}

	// LEFT JOIN prevents data loss when user record hasn't been indexed yet (out-of-order Jetstream events)
	// COALESCE falls back to DID when handle is NULL (user not yet in users table)
	// Includes deleted comments to preserve thread structure (shown as "[deleted]" placeholders)
	// $2 is the account-ban authority DID; commenter_restricted lets callers
	// build the restricted-account placeholder a thread shows.
	query := `
		SELECT
			c.id, c.uri, c.cid, c.rkey, c.commenter_did,
			c.root_uri, c.root_cid, c.parent_uri, c.parent_cid,
			c.content, c.content_facets, c.embed, c.content_labels, c.langs,
			c.created_at, c.indexed_at, c.deleted_at, c.deletion_reason, c.deleted_by, c.hide_reason,
			c.upvote_count + c.bridged_upvote_count AS upvote_count, c.downvote_count + c.bridged_downvote_count AS downvote_count, c.score, c.reply_count,
			COALESCE(u.handle, c.commenter_did) as author_handle,
			` + accountRestrictedSQL("c.commenter_did", "$2") + ` AS commenter_restricted
		FROM comments c
		LEFT JOIN users u ON c.commenter_did = u.did
		WHERE c.uri = ANY($1)
	`

	rows, err := r.db.QueryContext(ctx, query, pq.Array(uris), r.authorityDID)
	if err != nil {
		return nil, fmt.Errorf("failed to batch get comments by URIs: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("Failed to close rows: %v", err)
		}
	}()

	result := make(map[string]*comments.Comment)
	for rows.Next() {
		var comment comments.Comment
		var langs pq.StringArray
		var authorHandle string

		err := rows.Scan(
			&comment.ID, &comment.URI, &comment.CID, &comment.RKey, &comment.CommenterDID,
			&comment.RootURI, &comment.RootCID, &comment.ParentURI, &comment.ParentCID,
			&comment.Content, &comment.ContentFacets, &comment.Embed, &comment.ContentLabels, &langs,
			&comment.CreatedAt, &comment.IndexedAt, &comment.DeletedAt, &comment.DeletionReason, &comment.DeletedBy, &comment.HideReason,
			&comment.UpvoteCount, &comment.DownvoteCount, &comment.Score, &comment.ReplyCount,
			&authorHandle, &comment.CommenterRestricted,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan comment: %w", err)
		}

		comment.Langs = langs
		// KNOWN DEFECT: author_handle is scanned and then dropped —
		// GetByRootAndRkey and HydrateComments both assign it to
		// comment.CommenterHandle. Callers of this method get an empty string
		// (see TestCommentRepo_GetByURIsBatchDropsTheAuthorHandle).
		result[comment.URI] = &comment
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating comments: %w", err)
	}

	return result, nil
}

// HydrateComments returns the comments at uris in input order, dropping
// missing rows and rows by authors the viewer blocks. A URI listed twice is
// returned once, at its first position. Deleted comments are included (they
// keep thread structure) and carry the author handle and CommenterRestricted,
// as the list reads do.
func (r *postgresCommentRepo) HydrateComments(ctx context.Context, uris []string, viewerDID string) ([]*comments.Comment, error) {
	if len(uris) == 0 {
		return []*comments.Comment{}, nil
	}
	query, args := r.hydrateQuery(uris, viewerDID)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to hydrate comments: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("Failed to close rows: %v", err)
		}
	}()

	byURI := make(map[string]*comments.Comment, len(uris))
	for rows.Next() {
		var comment comments.Comment
		var langs pq.StringArray
		var authorHandle string

		err := rows.Scan(
			&comment.ID, &comment.URI, &comment.CID, &comment.RKey, &comment.CommenterDID,
			&comment.RootURI, &comment.RootCID, &comment.ParentURI, &comment.ParentCID,
			&comment.Content, &comment.ContentFacets, &comment.Embed, &comment.ContentLabels, &langs,
			&comment.CreatedAt, &comment.IndexedAt, &comment.DeletedAt, &comment.DeletionReason, &comment.DeletedBy, &comment.HideReason,
			&comment.UpvoteCount, &comment.DownvoteCount, &comment.Score, &comment.ReplyCount,
			&authorHandle, &comment.CommenterRestricted, &comment.CommunityDID,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan comment: %w", err)
		}

		comment.Langs = langs
		comment.CommenterHandle = authorHandle
		byURI[comment.URI] = &comment
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating comments: %w", err)
	}

	result := make([]*comments.Comment, 0, len(byURI))
	for _, uri := range uris {
		if comment, found := byURI[uri]; found {
			result = append(result, comment)
			delete(byURI, uri)
		}
	}
	if err := r.loadExcludedReplies(ctx, result); err != nil {
		return nil, err
	}
	return result, nil
}

// A server-refused reply can still have eligible children. Only parents
// whose public count fits on one nested page need a check for placeholders:
// larger counts already guarantee traversal and HasMore.
func (r *postgresCommentRepo) loadExcludedReplies(ctx context.Context, parents []*comments.Comment) error {
	var uris []string
	for _, parent := range parents {
		if parent.ReplyCount <= comments.DefaultRepliesPerParent {
			uris = append(uris, parent.URI)
		}
	}
	if len(uris) == 0 {
		return nil
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT parent_uri, count(*) FROM comments
		WHERE parent_uri = ANY($1) AND count_exclusion IS NOT NULL
		GROUP BY parent_uri`, pq.Array(uris))
	if err != nil {
		return fmt.Errorf("load excluded replies: %w", err)
	}
	defer rows.Close()
	counts := make(map[string]int)
	for rows.Next() {
		var uri string
		var count int
		if err := rows.Scan(&uri, &count); err != nil {
			return fmt.Errorf("scan excluded replies: %w", err)
		}
		counts[uri] = count
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate excluded replies: %w", err)
	}
	for _, parent := range parents {
		parent.ExcludedReplies = counts[parent.URI]
	}
	return nil
}

// BlockedCommentURIs returns the URIs among uris whose commenter viewerDID
// has blocked.
func (r *postgresCommentRepo) BlockedCommentURIs(ctx context.Context, viewerDID string, uris []string) (map[string]bool, error) {
	blocked := make(map[string]bool)
	if viewerDID == "" || len(uris) == 0 {
		return blocked, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT c.uri
		FROM comments c
		WHERE c.uri = ANY($1)
		  AND EXISTS (SELECT 1 FROM user_blocks WHERE blocker_did = $2 AND blocked_did = c.commenter_did)
	`, pq.Array(uris), viewerDID)
	if err != nil {
		return nil, fmt.Errorf("fetch blocked comment URIs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			return nil, fmt.Errorf("scan blocked comment URI: %w", err)
		}
		blocked[uri] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate blocked comment URIs: %w", err)
	}
	return blocked, nil
}

// hydrateQuery builds the SQL and arguments HydrateComments runs for uris. It
// reads comments through the unique uri index only. The cost test EXPLAINs it.
func (r *postgresCommentRepo) hydrateQuery(uris []string, viewerDID string) (string, []any) {
	args := []any{pq.Array(uris), r.authorityDID}
	var viewerFilter string
	if viewerDID != "" {
		args = append(args, viewerDID)
		viewerFilter = "AND NOT EXISTS (SELECT 1 FROM user_blocks WHERE blocker_did = $3 AND blocked_did = c.commenter_did)"
	}

	// LEFT JOIN prevents data loss when the user record hasn't been indexed yet
	// (out-of-order Jetstream events); COALESCE falls back to the DID.
	query := fmt.Sprintf(`
		SELECT
			c.id, c.uri, c.cid, c.rkey, c.commenter_did,
			c.root_uri, c.root_cid, c.parent_uri, c.parent_cid,
			c.content, c.content_facets, c.embed, c.content_labels, c.langs,
			c.created_at, c.indexed_at, c.deleted_at, c.deletion_reason, c.deleted_by, c.hide_reason,
			c.upvote_count + c.bridged_upvote_count AS upvote_count, c.downvote_count + c.bridged_downvote_count AS downvote_count, c.score, c.reply_count,
			COALESCE(u.handle, c.commenter_did) AS author_handle,
			%s AS commenter_restricted,
			COALESCE(%s, '') AS chain_community
		FROM comments c
		LEFT JOIN users u ON c.commenter_did = u.did
		WHERE c.uri = ANY($1::text[])
			%s
	`, accountRestrictedSQL("c.commenter_did", "$2"), commentChainCommunitySQL("c"), viewerFilter)
	return query, args
}

// ActiveRemovalsByURIs returns the active removal sources of each URI.
func (r *postgresCommentRepo) ActiveRemovalsByURIs(ctx context.Context, uris []string) (map[string][]comments.RemovalSource, error) {
	removals := make(map[string][]comments.RemovalSource)
	if len(uris) == 0 {
		return removals, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT subject_uri, authority_did, scope_kind, COALESCE(scope_community_did, '')
		FROM moderation_decisions
		WHERE subject_uri = ANY($1) AND kind = 'removal' AND active
		ORDER BY subject_uri, authority_did, scope_kind, scope_community_did
	`, pq.Array(uris))
	if err != nil {
		return nil, fmt.Errorf("fetch active comment removals: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var uri string
		var source comments.RemovalSource
		if err := rows.Scan(&uri, &source.AuthorityDID, &source.ScopeKind, &source.CommunityDID); err != nil {
			return nil, fmt.Errorf("scan active comment removal: %w", err)
		}
		removals[uri] = append(removals[uri], source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active comment removals: %w", err)
	}
	return removals, nil
}

// ActiveLabelsByURIs returns the active label decisions of each URI, ordered
// by value, each value's sources ordered by authority and scope, the order
// post views serve active_content_labels in.
func (r *postgresCommentRepo) ActiveLabelsByURIs(ctx context.Context, uris []string) (map[string][]comments.ContentLabelView, error) {
	labels := make(map[string][]comments.ContentLabelView)
	if len(uris) == 0 {
		return labels, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT subject_uri, value, authority_did, scope_kind, COALESCE(scope_community_did, '')
		FROM moderation_decisions
		WHERE subject_uri = ANY($1) AND kind = 'label' AND active
		ORDER BY subject_uri, value, authority_did, scope_kind, scope_community_did
	`, pq.Array(uris))
	if err != nil {
		return nil, fmt.Errorf("fetch active comment labels: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var uri, value string
		var source comments.ModerationSourceView
		if err := rows.Scan(&uri, &value, &source.AuthorityDID, &source.Scope.Kind, &source.Scope.CommunityDID); err != nil {
			return nil, fmt.Errorf("scan active comment label: %w", err)
		}
		subjectLabels := labels[uri]
		if last := len(subjectLabels) - 1; last >= 0 && subjectLabels[last].Value == value {
			subjectLabels[last].Sources = append(subjectLabels[last].Sources, source)
		} else {
			subjectLabels = append(subjectLabels, comments.ContentLabelView{Value: value, Sources: []comments.ModerationSourceView{source}})
		}
		labels[uri] = subjectLabels
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active comment labels: %w", err)
	}
	return labels, nil
}

// GetLikedSubjectRefs returns one page of the subjects req.ActorDID upvoted:
// the actor's active up votes on posts and comments visible to req.ViewerDID,
// narrowed to one kind by req.Filter, ordered by vote created_at then vote URI,
// newest first. A liked post is visible under authorVisiblePostsJoin and not
// deleted. A liked comment is not deleted, under no active removal, hidden
// (hide_reason) or account-restricted only for viewers other than its author,
// served under its declared root (commentServedUnderDeclaredRootPredicate), and
// its root post is visible as a liked post is; one whose parent chain reaches a
// community under an active instance removal is listed only to its commenter,
// as actor.getComments lists it. A liked comment's ref carries the community
// its parent chain reaches (commentChainCommunitySQL), resolved here so other
// comment reads do not pay for the chain walk. Visibility is applied in the
// page query, so hidden subjects never shorten a page here. The query walks
// the actor's votes once, newest first, and probes each vote's subject per
// wanted kind, so a kind the actor rarely liked does not make the page scan
// the actor's whole vote history. The cursor is
// base64url(vote created_at|vote uri) and is returned only when another row
// follows; a malformed one is comments.ErrInvalidCursor. req.Limit is used as
// given (the service clamps it); an unknown req.Filter is an error.
func (r *postgresCommentRepo) GetLikedSubjectRefs(ctx context.Context, req comments.GetActorLikesRequest) ([]comments.LikedSubjectRef, *string, error) {
	var wantPosts, wantComments bool
	switch req.Filter {
	case comments.LikesFilterAll:
		wantPosts, wantComments = true, true
	case comments.LikesFilterPosts:
		wantPosts = true
	case comments.LikesFilterComments:
		wantComments = true
	default:
		return nil, nil, fmt.Errorf("unknown likes filter %q", req.Filter)
	}

	// $1 actor, $2 viewer, $3 authority, then the cursor and the limit.
	args := []any{req.ActorDID, req.ViewerDID, r.authorityDID}
	voteConditions := []string{
		"v.voter_did = $1",
		"v.direction = 'up'",
		"v.deleted_at IS NULL",
	}
	if req.Cursor != nil && *req.Cursor != "" {
		createdAt, uri, err := decodeTimeURICursor(*req.Cursor)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", comments.ErrInvalidCursor, err)
		}
		// The leading v.created_at <= bound is implied by the keyset
		// comparison; it is spelled out so idx_votes_voter (voter_did,
		// created_at DESC) seeks to the cursor instead of walking every newer
		// vote of the actor.
		voteConditions = append(voteConditions,
			"v.created_at <= $4 AND (v.created_at < $4 OR (v.created_at = $4 AND v.uri < $5))")
		args = append(args, createdAt, uri)
	}

	limit := req.Limit
	args = append(args, limit+1) // +1 to check for next page
	limitParam := len(args)
	voteWhere := strings.Join(voteConditions, " AND ")

	// Each wanted kind is a LEFT JOIN LATERAL probe of the vote's subject, so
	// the page is one walk of the actor's votes in idx_votes_voter order that
	// stops at the limit, whichever kind fills it. Each lateral is its own
	// scope, so both may use the aliases authorVisiblePostsJoin refers to.
	visibleJoin, visibleWhere := authorVisiblePostsJoin(2, 3)
	var laterals, matched []string
	kindSQL, subjectSQL, rootSQL, communitySQL := fmt.Sprintf("'%s'", comments.LikedSubjectComment),
		"liked_comment.uri", "liked_comment.root_uri", "liked_comment.community_did"
	if wantPosts {
		laterals = append(laterals, fmt.Sprintf(`
		LEFT JOIN LATERAL (
			SELECT p.uri
			FROM posts p
			INNER JOIN communities post_community ON p.community_did = post_community.did%[1]s
			WHERE p.uri = v.subject_uri
				AND p.deleted_at IS NULL
				AND %[2]s
		) liked_post ON true`, visibleJoin, visibleWhere))
		matched = append(matched, "liked_post.uri IS NOT NULL")
		kindSQL, subjectSQL, rootSQL, communitySQL = fmt.Sprintf("'%s'", comments.LikedSubjectPost), "liked_post.uri", "''", "''"
	}
	if wantComments {
		// chain_community walks the comment's parent chain once, for both the
		// instance-removed-community term and the ref's CommunityDID.
		laterals = append(laterals, fmt.Sprintf(`
		LEFT JOIN LATERAL (
			SELECT c.uri, c.root_uri, COALESCE(chain_community.did, '') AS community_did
			FROM comments c
			INNER JOIN posts p ON p.uri = c.root_uri
			INNER JOIN communities post_community ON p.community_did = post_community.did%[1]s
			CROSS JOIN LATERAL (SELECT %[5]s AS did) chain_community
			WHERE c.uri = v.subject_uri
				AND c.deleted_at IS NULL
				AND NOT EXISTS (
					SELECT 1 FROM moderation_decisions d
					WHERE d.subject_uri = c.uri AND d.kind = 'removal' AND d.active
				)
				AND (c.hide_reason IS NULL OR c.commenter_did = $2)
				AND %[3]s
				AND %[4]s
				AND (c.commenter_did = $2 OR NOT %[6]s)
				AND p.deleted_at IS NULL
				AND %[2]s
		) liked_comment ON true`, visibleJoin, visibleWhere,
			visibleToViewerUnlessRestrictedSQL("c.commenter_did", "$2", "$3"),
			commentServedUnderDeclaredRootPredicate(2),
			commentChainCommunitySQL("c"),
			communityRemovedSQL("chain_community.did", "$3")))
		matched = append(matched, "liked_comment.uri IS NOT NULL")
	}
	if len(laterals) == 2 {
		// A subject URI names a post or a comment, never both, so at most one
		// lateral matches a vote.
		kindSQL = fmt.Sprintf("CASE WHEN liked_post.uri IS NOT NULL THEN '%s' ELSE '%s' END",
			comments.LikedSubjectPost, comments.LikedSubjectComment)
		subjectSQL = "COALESCE(liked_post.uri, liked_comment.uri)"
		rootSQL = "COALESCE(liked_comment.root_uri, '')"
		communitySQL = "COALESCE(liked_comment.community_did, '')"
	}

	query := fmt.Sprintf(`
		SELECT v.created_at, v.uri, %s, %s, %s, %s
		FROM votes v%s
		WHERE %s
			AND (%s)
		ORDER BY v.created_at DESC, v.uri DESC
		LIMIT $%d
	`, kindSQL, subjectSQL, rootSQL, communitySQL, strings.Join(laterals, ""), voteWhere,
		strings.Join(matched, " OR "), limitParam)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to query liked subjects: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("Failed to close rows: %v", err)
		}
	}()

	type likedRow struct {
		ref           comments.LikedSubjectRef
		voteURI       string
		voteCreatedAt time.Time
	}
	var page []likedRow
	for rows.Next() {
		var row likedRow
		var kind string
		if err := rows.Scan(&row.voteCreatedAt, &row.voteURI, &kind, &row.ref.URI, &row.ref.RootURI, &row.ref.CommunityDID); err != nil {
			return nil, nil, fmt.Errorf("failed to scan liked subject: %w", err)
		}
		row.ref.Kind = comments.LikedSubjectKind(kind)
		page = append(page, row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("error iterating liked subjects: %w", err)
	}

	var cursor *string
	if len(page) > limit {
		page = page[:limit]
		last := page[len(page)-1]
		cursorString := base64.URLEncoding.EncodeToString(
			[]byte(last.voteCreatedAt.Format(time.RFC3339Nano) + "|" + last.voteURI))
		cursor = &cursorString
	}

	refs := make([]comments.LikedSubjectRef, len(page))
	for i, row := range page {
		refs[i] = row.ref
	}
	return refs, cursor, nil
}
