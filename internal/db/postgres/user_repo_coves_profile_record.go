package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/users"
)

var _ users.CovesProfileRecordRepository = (*postgresUserRepo)(nil)

// covesProfileRecordExclusionSQL classifies a users row u. The first matching
// reason wins. The aggregator exclusion is added only by the listing.
const covesProfileRecordExclusionSQL = `CASE
		WHEN u.coves_profile_record_seen_at IS NOT NULL THEN 'already_seen'
		WHEN u.index_source = 'author_hydration' THEN 'author_hydration'
		WHEN COALESCE(u.origin, '') <> '' THEN 'bridged'
		%s
		ELSE ''
	END`

const covesProfileRecordAggregatorSQL = `WHEN EXISTS (SELECT 1 FROM aggregators a WHERE a.did = u.did) THEN 'aggregator'`

// GetCovesProfileRecordCandidate reads one user's profile record eligibility.
// It does not apply the aggregator exclusion: that targets aggregators'
// API-key sessions, which never reach sign-in. SessionID is left empty.
func (r *postgresUserRepo) GetCovesProfileRecordCandidate(ctx context.Context, did string) (*users.CovesProfileRecordCandidate, error) {
	query := `SELECT u.did, u.created_at, ` + fmt.Sprintf(covesProfileRecordExclusionSQL, "") + `
		FROM users u WHERE u.did = $1`
	var candidate users.CovesProfileRecordCandidate
	var exclusion string
	err := r.db.QueryRowContext(ctx, query, did).Scan(&candidate.DID, &candidate.CreatedAt, &exclusion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, users.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get profile record candidate: %w", err)
	}
	candidate.Exclusion = users.CovesProfileRecordExclusion(exclusion)
	return &candidate, nil
}

// ListCovesProfileRecordCandidates pages the signed-in users the profile
// record backfill considers, ordered by DID: users with at least one
// unexpired OAuth session other than an API-key session. SessionID is the
// most recently updated such session. Excluded users are included with their
// Exclusion set.
func (r *postgresUserRepo) ListCovesProfileRecordCandidates(ctx context.Context, afterDID string, limit int) ([]users.CovesProfileRecordCandidate, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("list profile record candidates: limit must be positive, got %d", limit)
	}
	query := `SELECT u.did, s.session_id, u.created_at, ` + fmt.Sprintf(covesProfileRecordExclusionSQL, covesProfileRecordAggregatorSQL) + `
		FROM users u
		JOIN LATERAL (
			SELECT o.session_id FROM oauth_sessions o
			WHERE o.did = u.did AND o.session_id <> 'apikey' AND o.expires_at > NOW()
			ORDER BY o.updated_at DESC, o.session_id
			LIMIT 1
		) s ON TRUE
		WHERE u.did > $1
		ORDER BY u.did
		LIMIT $2`
	rows, err := r.db.QueryContext(ctx, query, afterDID, limit)
	if err != nil {
		return nil, fmt.Errorf("list profile record candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var candidates []users.CovesProfileRecordCandidate
	for rows.Next() {
		var candidate users.CovesProfileRecordCandidate
		var exclusion string
		if err := rows.Scan(&candidate.DID, &candidate.SessionID, &candidate.CreatedAt, &exclusion); err != nil {
			return nil, fmt.Errorf("scan profile record candidate: %w", err)
		}
		candidate.Exclusion = users.CovesProfileRecordExclusion(exclusion)
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list profile record candidates: %w", err)
	}
	return candidates, nil
}

// MarkCovesProfileRecordSeen records that the user's profile record exists.
// The first value is kept. An unknown DID is ErrUserNotFound.
func (r *postgresUserRepo) MarkCovesProfileRecordSeen(ctx context.Context, did string, at time.Time) error {
	result, err := r.db.ExecContext(ctx,
		`UPDATE users SET coves_profile_record_seen_at = COALESCE(coves_profile_record_seen_at, $2) WHERE did = $1`,
		did, at)
	if err != nil {
		return fmt.Errorf("mark profile record seen: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark profile record seen: %w", err)
	}
	if affected == 0 {
		return users.ErrUserNotFound
	}
	return nil
}

// ClearCovesProfileRecordSeen forgets that the user's profile record exists,
// after the record was removed. An unknown DID is ErrUserNotFound.
func (r *postgresUserRepo) ClearCovesProfileRecordSeen(ctx context.Context, did string) error {
	result, err := r.db.ExecContext(ctx,
		`UPDATE users SET coves_profile_record_seen_at = NULL WHERE did = $1`, did)
	if err != nil {
		return fmt.Errorf("clear profile record seen: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("clear profile record seen: %w", err)
	}
	if affected == 0 {
		return users.ErrUserNotFound
	}
	return nil
}
