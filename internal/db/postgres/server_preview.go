package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"Coves/internal/core/moderation"
	"Coves/internal/validation"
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
func PreviewServerBan(ctx context.Context, db *sql.DB, trust ServerBanBridgeTrust, hostname, actor string) (moderation.ServerBanPreview, error) {
	var result moderation.ServerBanPreview
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, fmt.Errorf("begin server preview: %w", err)
	}
	defer tx.Rollback()
	if actor != "" {
		hostname, err = actorServerHostname(ctx, tx, trust, actor)
		if err != nil {
			return result, err
		}
	}

	result = moderation.ServerBanPreview{
		Hostname: hostname, Scope: moderation.ScopeInstance,
		SharedBridge: trust != nil && trust.HasBridgeHostname(hostname),
	}
	if err = countPDSAccounts(ctx, tx, trust, &result); err == nil && trust != nil {
		err = countOriginAccounts(ctx, tx, trust, &result)
	}
	if err != nil {
		return result, fmt.Errorf("count server accounts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("finish server preview: %w", err)
	}
	return result, nil
}

func actorServerHostname(ctx context.Context, tx *sql.Tx, trust ServerBanBridgeTrust, actor string) (string, error) {
	var endpoint, handle, origin, communityHandle, communityPDS string
	err := tx.QueryRowContext(ctx, `SELECT u.pds_url, CASE WHEN u.paired THEN u.handle ELSE '' END,
        CASE WHEN server_ban_origin_pending(u.did) THEN '' ELSE COALESCE(profile.origin, '') END,
        `+communityIdentity+serverAccounts+` AND u.did=$1`, actor).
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
	// Never turn missing origin evidence into a recommendation to ban the bridge.
	if trust != nil && trust.TrustsActor(handle, endpoint) {
		host, err := validation.NormalizeDomain(strings.TrimSuffix(origin, "."))
		if err != nil {
			return "", moderation.ErrInvalidSubject
		}
		return host, nil
	}
	host := moderation.ServerPDSHostname(endpoint)
	if host == "" || (trust != nil && trust.HasBridgeHostname(host)) {
		return "", moderation.ErrInvalidSubject
	}
	return host, nil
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
			result.PDSAccountCount += n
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
		if !exemptBridgeCommunity(trust, communityHandle, communityPDS) && trust.TrustsActor(handle, endpoint) {
			result.ActivityPubAccountCount++
			if moderation.ServerPDSHostname(endpoint) != result.Hostname {
				result.KnownAccountCount++
			}
		}
	}
	return rows.Err()
}
