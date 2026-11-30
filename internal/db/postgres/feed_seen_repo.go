package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// SeenPostsRetentionWindow is how long a feed_seen_posts row lives after its
// first_seen_at.
const SeenPostsRetentionWindow = 7 * 24 * time.Hour

// SeenPostsRetentionBatchSize is the most rows one sweep call deletes.
const SeenPostsRetentionBatchSize = 10000

// FeedSeenRepository stores and expires the posts each viewer has seen.
type FeedSeenRepository struct {
	db *sql.DB
}

// NewFeedSeenRepository returns a FeedSeenRepository over db.
func NewFeedSeenRepository(db *sql.DB) *FeedSeenRepository {
	return &FeedSeenRepository{db: db}
}

// SweepExpiredSeenPosts deletes at most SeenPostsRetentionBatchSize rows whose
// first_seen_at is older than now() - SeenPostsRetentionWindow, in its own
// transaction, and returns how many it removed.
func (r *FeedSeenRepository) SweepExpiredSeenPosts(ctx context.Context) (int64, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("begin seen posts retention sweep: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM feed_seen_posts WHERE (viewer_did, post_uri) IN (
		SELECT viewer_did, post_uri FROM feed_seen_posts
		WHERE first_seen_at < now() - ($1::bigint * INTERVAL '1 second')
		LIMIT $2 FOR UPDATE SKIP LOCKED
	)`, int64(SeenPostsRetentionWindow/time.Second), SeenPostsRetentionBatchSize)
	if err != nil {
		return 0, fmt.Errorf("delete seen posts retention batch: %w", err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count seen posts retention batch: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit seen posts retention sweep: %w", err)
	}
	return removed, nil
}

// StoreSeenPosts records that viewerDID has seen each indexed post in postURIs.
// URIs the posts table does not hold are dropped, and a post already stored
// keeps its first_seen_at. It takes the shared erasure lock first and writes
// nothing for an erased viewer.
func (r *FeedSeenRepository) StoreSeenPosts(ctx context.Context, viewerDID string, postURIs []string) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin store seen posts: %w", err)
	}
	defer tx.Rollback()
	erased, err := erasureGateTx(ctx, tx, viewerDID)
	if err != nil {
		return fmt.Errorf("store seen posts: %w", err)
	}
	if erased {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO feed_seen_posts (viewer_did, post_uri)
		SELECT $1, uri FROM posts WHERE uri = ANY($2)
		ON CONFLICT DO NOTHING`, viewerDID, pq.Array(postURIs)); err != nil {
		return fmt.Errorf("insert seen posts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit store seen posts: %w", err)
	}
	return nil
}
