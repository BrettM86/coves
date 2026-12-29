package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"Coves/internal/core/accountbans"
	"Coves/internal/validation"

	"github.com/lib/pq"
)

// ConfigureServerBanBridges makes the current bridge configuration available
// to the SQL predicates shared by the feed readers and Jetstream consumers.
func ConfigureServerBanBridges(ctx context.Context, db *sql.DB, authority string, bridges map[string]string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin bridge configuration: %w", err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM server_ban_bridges WHERE authority_did = $1", authority); err != nil {
		return fmt.Errorf("clear previous bridge configuration: %w", err)
	}
	var nested []string
	for endpoint, domain := range bridges {
		if strings.Contains(domain, ".") {
			nested = append(nested, "%.%."+domain)
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO server_ban_bridges (authority_did, endpoint, registrable_domain) VALUES ($1,$2,$3)", authority, endpoint, domain); err != nil {
			return fmt.Errorf("store bridge configuration: %w", err)
		}
	}
	if len(nested) > 0 {
		if err = fillBridgeHandleDomains(ctx, tx, nested); err != nil {
			return fmt.Errorf("index existing bridge handle domains: %w", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit bridge configuration: %w", err)
	}
	return nil
}

// ServerBan checks an incoming write before any indexing effects. A missing
// identity is retryable only when a rule requires that evidence.
func ServerBan(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, authority, actor string,
) (bool, error) {
	if authority == "" {
		return false, nil
	}
	var reason sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT server_ban_reason($1,$2)", authority, actor).Scan(&reason); err != nil {
		return false, fmt.Errorf("check instance server ban: %w", err)
	}
	if !reason.Valid {
		return false, accountbans.ErrServerUnresolved
	}
	return reason.String != "", nil
}

// SubscriberServerBan checks the local authority before a subscription write.
func (r *postgresCommunityRepo) SubscriberServerBan(ctx context.Context, authority, actor string) (bool, error) {
	return ServerBanWithIdentity(ctx, r.db, authority, actor, r.subscriptionIdentity)
}

// Handles with multiple labels under a configured domain can belong to a
// different registrant. Derive their domains in bounded batches before the
// bridge configuration goes live. Normal handle writes keep the value current.
func fillBridgeHandleDomains(ctx context.Context, tx *sql.Tx, nested []string) error {
	after := ""
	for {
		var handles []string
		err := tx.QueryRowContext(ctx, `
            SELECT array_agg(handle ORDER BY handle) FROM (
                SELECT handle FROM account_identities WHERE handle_domain IS NULL AND handle > $1 AND lower(handle) LIKE ANY($2)
                UNION ALL
                SELECT handle FROM communities WHERE handle_domain IS NULL AND handle > $1 AND lower(handle) LIKE ANY($2)
                ORDER BY handle LIMIT $3
            ) candidates`, after, pq.Array(nested), MaxBatchSize).Scan(pq.Array(&handles))
		if err != nil {
			return fmt.Errorf("read bridge handles: %w", err)
		}
		if len(handles) == 0 {
			return nil
		}
		domains := make([]string, len(handles))
		for i, handle := range handles {
			domains[i] = validation.HandleDomain(strings.ToLower(handle))
		}
		_, err = tx.ExecContext(ctx, `
            WITH zones AS (SELECT * FROM unnest($1::text[], $2::text[]) AS z(handle, domain)),
            filled AS (
                UPDATE account_identities u SET handle_domain = z.domain FROM zones z
                WHERE u.handle = z.handle AND u.handle_domain IS NULL
            )
            UPDATE communities c SET handle_domain = z.domain FROM zones z
            WHERE c.handle = z.handle AND c.handle_domain IS NULL`, pq.Array(handles), pq.Array(domains))
		if err != nil {
			return fmt.Errorf("store bridge handle domains: %w", err)
		}
		after = handles[len(handles)-1]
	}
}
