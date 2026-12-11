package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"Coves/internal/core/communities"
)

var _ communities.HostingRecordRepository = (*communityHostingRecordRepository)(nil)

type communityHostingRecordRepository struct {
	db *sql.DB
}

// NewCommunityHostingRecordRepository returns the store for indexed
// social.coves.community.hosting records (table community_hosting_records).
func NewCommunityHostingRecordRepository(db *sql.DB) communities.HostingRecordRepository {
	return &communityHostingRecordRepository{db: db}
}

// UpsertHostingRecord inserts the record, or refreshes the URI and CID of the
// row already stored for its (host, community) pair.
func (r *communityHostingRecordRepository) UpsertHostingRecord(ctx context.Context, record communities.HostingRecord) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO community_hosting_records (host_did, community_did, record_uri, record_cid)
		VALUES ($1, $2, $3, NULLIF($4, ''))
		ON CONFLICT (host_did, community_did) DO UPDATE
		SET record_uri = EXCLUDED.record_uri,
		    record_cid = EXCLUDED.record_cid,
		    indexed_at = now()`,
		record.HostDID, record.CommunityDID, record.RecordURI, record.RecordCID)
	if err != nil {
		return fmt.Errorf("upsert hosting record (%s, %s): %w", record.HostDID, record.CommunityDID, err)
	}
	return nil
}

// DeleteHostingRecord removes the row for (hostDID, communityDID). A missing
// row is not an error.
func (r *communityHostingRecordRepository) DeleteHostingRecord(ctx context.Context, hostDID, communityDID string) error {
	_, err := r.db.ExecContext(ctx,
		`DELETE FROM community_hosting_records WHERE host_did = $1 AND community_did = $2`,
		hostDID, communityDID)
	if err != nil {
		return fmt.Errorf("delete hosting record (%s, %s): %w", hostDID, communityDID, err)
	}
	return nil
}

// HostingRecordExists reports whether a row is stored for (hostDID, communityDID).
func (r *communityHostingRecordRepository) HostingRecordExists(ctx context.Context, hostDID, communityDID string) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM community_hosting_records WHERE host_did = $1 AND community_did = $2)`,
		hostDID, communityDID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check hosting record (%s, %s): %w", hostDID, communityDID, err)
	}
	return exists, nil
}

// MarkCommunityUnhosted sets unhosted_at on the community communityDID hosted by
// hostDID, unless exempt reports true for its stored handle and PDS URL. The
// row is locked while exempt decides, so a concurrent handle change cannot slip
// between the check and the write.
func (r *communityHostingRecordRepository) MarkCommunityUnhosted(ctx context.Context, hostDID, communityDID string, exempt func(handle, pdsURL string) bool) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin unhosting %s: %w", communityDID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var handle, pdsURL string
	err = tx.QueryRowContext(ctx, `
		SELECT handle, COALESCE(pds_url, '') FROM communities
		WHERE did = $1 AND hosted_by_did = $2
		FOR UPDATE`, communityDID, hostDID).Scan(&handle, &pdsURL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read community %s hosted by %s: %w", communityDID, hostDID, err)
	}
	if exempt(handle, pdsURL) {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE communities SET unhosted_at = COALESCE(unhosted_at, now()) WHERE did = $1`,
		communityDID); err != nil {
		return fmt.Errorf("mark community %s unhosted: %w", communityDID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit unhosting %s: %w", communityDID, err)
	}
	return nil
}

// ClearCommunityUnhosted clears unhosted_at on the community communityDID
// hosted by hostDID.
func (r *communityHostingRecordRepository) ClearCommunityUnhosted(ctx context.Context, hostDID, communityDID string) error {
	if _, err := r.db.ExecContext(ctx, `
		UPDATE communities SET unhosted_at = NULL
		WHERE did = $1 AND hosted_by_did = $2 AND unhosted_at IS NOT NULL`,
		communityDID, hostDID); err != nil {
		return fmt.Errorf("clear unhosted mark of %s hosted by %s: %w", communityDID, hostDID, err)
	}
	return nil
}
