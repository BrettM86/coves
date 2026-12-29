package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"Coves/internal/core/moderation"
)

// ServerBanBridgeTrust supplies the indexer's current provenance checks.
type ServerBanBridgeTrust interface {
	moderation.BridgeCommunityTrust
	TrustsActor(handle, pdsURL string) bool
	HasBridgeHostname(hostname string) bool
}

// Account activity excludes orphaned hydration rows. A DID with both roles
// remains bannable unless its community identity belongs to a trusted bridge.
var serverAccounts = ` FROM account_identities u LEFT JOIN users profile ON profile.did = u.did
 LEFT JOIN communities c ON c.did = u.did
 WHERE NOT EXISTS (SELECT 1 FROM deleted_accounts d WHERE d.did = u.did)
 AND ` + accountActivitySQL("u.did")

const communityIdentity = `COALESCE(c.handle, ''), COALESCE(c.pds_url, '')`

func exemptBridgeCommunity(trust ServerBanBridgeTrust, handle, endpoint string) bool {
	return handle != "" && trust != nil && trust.TrustsCommunity(handle, endpoint)
}

// PreviewServerBan uses the same snapshot for actor resolution and counting,
// so a concurrent identity change cannot move the reported account between reads.
func PreviewServerBan(ctx context.Context, db *sql.DB, trust ServerBanBridgeTrust, kind, hostname, actor string) (moderation.ServerBanPreview, error) {
	var result moderation.ServerBanPreview
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, fmt.Errorf("begin server preview: %w", err)
	}
	defer tx.Rollback()
	if actor != "" {
		hostname, err = actorServerHostname(ctx, tx, trust, kind, actor)
		if err != nil {
			return result, err
		}
	}

	result = moderation.ServerBanPreview{Kind: kind, Hostname: hostname, Scope: moderation.ScopeInstance}
	switch kind {
	case moderation.ServerKindPDS:
		result.SharedBridge = trust != nil && trust.HasBridgeHostname(hostname)
		err = countPDSAccounts(ctx, tx, trust, &result)
	case moderation.ServerKindActivityPub:
		err = countOriginAccounts(ctx, tx, trust, &result)
	default:
		return result, moderation.ErrInvalidRequest
	}
	if err != nil {
		return result, fmt.Errorf("count server accounts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("finish server preview: %w", err)
	}
	return result, nil
}

func actorServerHostname(ctx context.Context, tx *sql.Tx, trust ServerBanBridgeTrust, kind, actor string) (string, error) {
	var endpoint, handle, origin, communityHandle, communityPDS string
	err := tx.QueryRowContext(ctx, `SELECT u.pds_url, CASE WHEN u.paired THEN u.handle ELSE '' END, COALESCE(profile.origin, ''), `+communityIdentity+serverAccounts+` AND u.did=$1`, actor).
		Scan(&endpoint, &handle, &origin, &communityHandle, &communityPDS)
	if errors.Is(err, sql.ErrNoRows) {
		return "", moderation.ErrInvalidSubject
	}
	if err != nil {
		return "", fmt.Errorf("read account server: %w", err)
	}
	if exemptBridgeCommunity(trust, communityHandle, communityPDS) {
		return "", moderation.ErrInvalidSubject
	}
	if kind == moderation.ServerKindPDS {
		if host := moderation.ServerPDSHostname(endpoint); host != "" {
			return host, nil
		}
	}
	if kind == moderation.ServerKindActivityPub && trust != nil && trust.TrustsActor(handle, endpoint) {
		if host, err := moderation.NormalizeServerHostname(kind, origin); err == nil {
			return host, nil
		}
	}
	return "", moderation.ErrInvalidSubject
}

func countPDSAccounts(ctx context.Context, tx *sql.Tx, trust ServerBanBridgeTrust, result *moderation.ServerBanPreview) error {
	// Group common endpoints while retaining community identities for the exemption.
	rows, err := tx.QueryContext(ctx, `SELECT u.pds_url, COUNT(*), `+communityIdentity+serverAccounts+` GROUP BY u.pds_url, c.handle, c.pds_url`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var endpoint, communityHandle, communityPDS string
		var n int
		if err := rows.Scan(&endpoint, &n, &communityHandle, &communityPDS); err != nil {
			return err
		}
		if moderation.ServerPDSHostname(endpoint) == result.Hostname && !exemptBridgeCommunity(trust, communityHandle, communityPDS) {
			result.KnownAccountCount += n
		}
	}
	return rows.Err()
}

func countOriginAccounts(ctx context.Context, tx *sql.Tx, trust ServerBanBridgeTrust, result *moderation.ServerBanPreview) error {
	// Origin was admitted on profile ingestion. Recheck the current handle and
	// endpoint even when an identity-only move left the old profile intact.
	rows, err := tx.QueryContext(ctx, `SELECT u.handle, u.pds_url, `+communityIdentity+serverAccounts+` AND u.paired AND lower(profile.origin) IN ($1, $1 || '.')`, result.Hostname)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var handle, endpoint, communityHandle, communityPDS string
		if err := rows.Scan(&handle, &endpoint, &communityHandle, &communityPDS); err != nil {
			return err
		}
		if !exemptBridgeCommunity(trust, communityHandle, communityPDS) && trust != nil && trust.TrustsActor(handle, endpoint) {
			result.KnownAccountCount++
		}
	}
	return rows.Err()
}
