package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"

	"Coves/internal/core/communities"
)

// Subscribe creates a new subscription record
func (r *postgresCommunityRepo) Subscribe(ctx context.Context, subscription *communities.Subscription) (*communities.Subscription, error) {
	query := `
		INSERT INTO community_subscriptions (user_did, community_did, subscribed_at, record_uri, record_cid, content_visibility, favorite)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, subscribed_at`

	err := r.db.QueryRowContext(ctx, query,
		subscription.UserDID,
		subscription.CommunityDID,
		subscription.SubscribedAt,
		nullString(subscription.RecordURI),
		nullString(subscription.RecordCID),
		subscription.ContentVisibility,
		subscription.Favorite,
	).Scan(&subscription.ID, &subscription.SubscribedAt)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			return nil, communities.ErrSubscriptionAlreadyExists
		}
		if strings.Contains(err.Error(), "foreign key") {
			return nil, communities.ErrCommunityNotFound
		}
		return nil, fmt.Errorf("failed to create subscription: %w", err)
	}

	return subscription, nil
}

// SubscribeWithCount idempotently creates a subscription. The database trigger
// maintains subscriber_count in the same transaction as the row mutation.
// An erased subscriber returns no row and no error so replay settles the revision.
func (r *postgresCommunityRepo) SubscribeWithCount(ctx context.Context, subscription *communities.Subscription) (*communities.Subscription, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
			log.Printf("Failed to rollback transaction: %v", rollbackErr)
		}
	}()

	// A deferred event can arrive after erasure. Hold the shared lock
	// through the upsert so concurrent erasure also removes this row.
	erased, err := erasureGateTx(ctx, tx, subscription.UserDID)
	if err != nil || erased {
		return nil, err
	}

	// Insert subscription; idempotent for Jetstream replays. On conflict (the
	// user already has an active subscription row for this community) the
	// stored record_uri/record_cid are updated to the INCOMING record
	// (last-write-wins). This matters when the user re-subscribed under a NEW
	// rkey while the old rkey's unsubscribe was dead-lettered: pinning the row
	// to the newest record means the redriven delete of the OLD record URI no
	// longer matches the row (the consumer looks it up by record_uri) and is
	// skipped, instead of tearing down a valid newer subscription.
	// content_visibility and favorite also take the incoming values, so a
	// subscription record rewritten in place (an update event) stores its new
	// settings. The conflict path is an UPDATE, so the subscriber_count trigger
	// does not count it again.
	query := `
		INSERT INTO community_subscriptions (user_did, community_did, subscribed_at, record_uri, record_cid, content_visibility, favorite)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (user_did, community_did) DO UPDATE
		SET record_uri = EXCLUDED.record_uri, record_cid = EXCLUDED.record_cid,
		    content_visibility = EXCLUDED.content_visibility, favorite = EXCLUDED.favorite
		RETURNING id, subscribed_at, content_visibility, favorite`

	err = tx.QueryRowContext(ctx, query,
		subscription.UserDID,
		subscription.CommunityDID,
		subscription.SubscribedAt,
		nullString(subscription.RecordURI),
		nullString(subscription.RecordCID),
		subscription.ContentVisibility,
		subscription.Favorite,
	).Scan(&subscription.ID, &subscription.SubscribedAt, &subscription.ContentVisibility, &subscription.Favorite)
	if err != nil {
		if strings.Contains(err.Error(), "foreign key") {
			return nil, communities.ErrCommunityNotFound
		}
		return nil, fmt.Errorf("failed to create subscription: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return subscription, nil
}

// Unsubscribe removes a subscription record
func (r *postgresCommunityRepo) Unsubscribe(ctx context.Context, userDID, communityDID string) error {
	query := `DELETE FROM community_subscriptions WHERE user_did = $1 AND community_did = $2`

	result, err := r.db.ExecContext(ctx, query, userDID, communityDID)
	if err != nil {
		return fmt.Errorf("failed to unsubscribe: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to check unsubscribe result: %w", err)
	}

	if rowsAffected == 0 {
		return communities.ErrSubscriptionNotFound
	}

	return nil
}

// UnsubscribeWithCount idempotently removes a subscription. The database
// trigger maintains subscriber_count in the same transaction as the row
// mutation.
func (r *postgresCommunityRepo) UnsubscribeWithCount(ctx context.Context, userDID, communityDID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
			log.Printf("Failed to rollback transaction: %v", rollbackErr)
		}
	}()

	// Delete subscription
	deleteQuery := `DELETE FROM community_subscriptions WHERE user_did = $1 AND community_did = $2`
	result, err := tx.ExecContext(ctx, deleteQuery, userDID, communityDID)
	if err != nil {
		return fmt.Errorf("failed to unsubscribe: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to check unsubscribe result: %w", err)
	}

	// If no rows deleted, subscription didn't exist (idempotent - not an error)
	if rowsAffected == 0 {
		if commitErr := tx.Commit(); commitErr != nil {
			return fmt.Errorf("failed to commit transaction: %w", commitErr)
		}
		return nil
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

// GetSubscription retrieves a specific subscription
func (r *postgresCommunityRepo) GetSubscription(ctx context.Context, userDID, communityDID string) (*communities.Subscription, error) {
	subscription := &communities.Subscription{}
	query := `
		SELECT id, user_did, community_did, subscribed_at, record_uri, record_cid, content_visibility, favorite
		FROM community_subscriptions
		WHERE user_did = $1 AND community_did = $2`

	var recordURI, recordCID sql.NullString

	err := r.db.QueryRowContext(ctx, query, userDID, communityDID).Scan(
		&subscription.ID,
		&subscription.UserDID,
		&subscription.CommunityDID,
		&subscription.SubscribedAt,
		&recordURI,
		&recordCID,
		&subscription.ContentVisibility,
		&subscription.Favorite,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, communities.ErrSubscriptionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get subscription: %w", err)
	}

	subscription.RecordURI = recordURI.String
	subscription.RecordCID = recordCID.String

	return subscription, nil
}

// GetSubscriptionByURI retrieves a subscription by its AT-URI
// This is used by Jetstream consumer for DELETE operations (which don't include record data)
func (r *postgresCommunityRepo) GetSubscriptionByURI(ctx context.Context, recordURI string) (*communities.Subscription, error) {
	subscription := &communities.Subscription{}
	query := `
		SELECT id, user_did, community_did, subscribed_at, record_uri, record_cid, content_visibility, favorite
		FROM community_subscriptions
		WHERE record_uri = $1`

	var uri, cid sql.NullString

	err := r.db.QueryRowContext(ctx, query, recordURI).Scan(
		&subscription.ID,
		&subscription.UserDID,
		&subscription.CommunityDID,
		&subscription.SubscribedAt,
		&uri,
		&cid,
		&subscription.ContentVisibility,
		&subscription.Favorite,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, communities.ErrSubscriptionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get subscription by URI: %w", err)
	}

	subscription.RecordURI = uri.String
	subscription.RecordCID = cid.String

	return subscription, nil
}

// ListSubscriptions retrieves all subscriptions for a user
func (r *postgresCommunityRepo) ListSubscriptions(ctx context.Context, userDID string, limit, offset int) ([]*communities.Subscription, error) {
	query := `
		SELECT id, user_did, community_did, subscribed_at, record_uri, record_cid, content_visibility, favorite
		FROM community_subscriptions
		WHERE user_did = $1
		ORDER BY subscribed_at DESC
		LIMIT $2 OFFSET $3`

	rows, err := r.db.QueryContext(ctx, query, userDID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list subscriptions: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			log.Printf("Failed to close rows: %v", closeErr)
		}
	}()

	result := []*communities.Subscription{}
	for rows.Next() {
		subscription := &communities.Subscription{}
		var recordURI, recordCID sql.NullString

		scanErr := rows.Scan(
			&subscription.ID,
			&subscription.UserDID,
			&subscription.CommunityDID,
			&subscription.SubscribedAt,
			&recordURI,
			&recordCID,
			&subscription.ContentVisibility,
			&subscription.Favorite,
		)
		if scanErr != nil {
			return nil, fmt.Errorf("failed to scan subscription: %w", scanErr)
		}

		subscription.RecordURI = recordURI.String
		subscription.RecordCID = recordCID.String

		result = append(result, subscription)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating subscriptions: %w", err)
	}

	return result, nil
}

// ListSubscribers retrieves all subscribers for a community
func (r *postgresCommunityRepo) ListSubscribers(ctx context.Context, communityDID string, limit, offset int) ([]*communities.Subscription, error) {
	query := `
		SELECT id, user_did, community_did, subscribed_at, record_uri, record_cid, content_visibility, favorite
		FROM community_subscriptions
		WHERE community_did = $1
		ORDER BY subscribed_at DESC
		LIMIT $2 OFFSET $3`

	rows, err := r.db.QueryContext(ctx, query, communityDID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list subscribers: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			log.Printf("Failed to close rows: %v", closeErr)
		}
	}()

	result := []*communities.Subscription{}
	for rows.Next() {
		subscription := &communities.Subscription{}
		var recordURI, recordCID sql.NullString

		scanErr := rows.Scan(
			&subscription.ID,
			&subscription.UserDID,
			&subscription.CommunityDID,
			&subscription.SubscribedAt,
			&recordURI,
			&recordCID,
			&subscription.ContentVisibility,
			&subscription.Favorite,
		)
		if scanErr != nil {
			return nil, fmt.Errorf("failed to scan subscriber: %w", scanErr)
		}

		subscription.RecordURI = recordURI.String
		subscription.RecordCID = recordCID.String

		result = append(result, subscription)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating subscribers: %w", err)
	}

	return result, nil
}

// GetSubscribedCommunityDIDs returns, for the given communities the user is
// subscribed to, each one's stored content_visibility and favorite; unsubscribed DIDs are
// absent. This is optimized for batch lookups when populating viewer state.
func (r *postgresCommunityRepo) GetSubscribedCommunityDIDs(ctx context.Context, userDID string, communityDIDs []string) (map[string]communities.SubscriptionViewerState, error) {
	if len(communityDIDs) == 0 {
		return map[string]communities.SubscriptionViewerState{}, nil
	}

	// Build query with placeholders for IN clause
	placeholders := make([]string, len(communityDIDs))
	args := make([]interface{}, len(communityDIDs)+1)
	args[0] = userDID
	for i, did := range communityDIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+2)
		args[i+1] = did
	}

	query := fmt.Sprintf(`
		SELECT community_did, content_visibility, favorite
		FROM community_subscriptions
		WHERE user_did = $1 AND community_did IN (%s)`,
		strings.Join(placeholders, ", "))

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get subscribed communities: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			log.Printf("Failed to close rows: %v", closeErr)
		}
	}()

	result := make(map[string]communities.SubscriptionViewerState)
	for rows.Next() {
		var communityDID string
		var state communities.SubscriptionViewerState
		if err := rows.Scan(&communityDID, &state.ContentVisibility, &state.Favorite); err != nil {
			return nil, fmt.Errorf("failed to scan subscribed community: %w", err)
		}
		result[communityDID] = state
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating subscribed communities: %w", err)
	}

	return result, nil
}
