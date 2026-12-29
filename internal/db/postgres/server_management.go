package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"Coves/internal/core/moderation"
)

// ChangeServerBan records only real transitions. Retrying an already applied
// request leaves the original reason and history intact.
func (r *ModerationRepository) ChangeServerBan(ctx context.Context, actor string, target moderation.ServerTarget, action, reason string) (string, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin server moderation: %w", err)
	}
	defer tx.Rollback()
	authority := r.gates.AuthorityDID()
	var result sql.Result
	switch action {
	case moderation.ActionBanServer:
		result, err = tx.ExecContext(ctx, `
            INSERT INTO instance_server_bans (authority_did, kind, hostname, reason)
            VALUES ($1,$2,$3,$4) ON CONFLICT (authority_did, kind, hostname) DO NOTHING`,
			authority, target.Kind, target.Hostname, reason)
	case moderation.ActionUnbanServer:
		result, err = tx.ExecContext(ctx, `
            DELETE FROM instance_server_bans WHERE authority_did=$1 AND kind=$2 AND hostname=$3`,
			authority, target.Kind, target.Hostname)
	default:
		return "", moderation.ErrInvalidRequest
	}
	if err != nil {
		return "", fmt.Errorf("change server ban: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("check server ban change: %w", err)
	}
	if changed == 0 {
		return moderation.OutcomeUnchanged, nil
	}
	_, err = r.transaction(tx).InsertAction(ctx, moderation.Action{
		ActorDID: actor, AuthorityDID: authority, ScopeKind: moderation.ScopeInstance,
		SubjectKind: moderation.SubjectKindServer, SubjectURI: target.Kind + ":" + target.Hostname,
		Action: action, Reason: reason, Origin: moderation.OriginLocal, CreatedAt: time.Now(),
	})
	if err != nil {
		return "", fmt.Errorf("record server moderation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit server moderation: %w", err)
	}
	return moderation.OutcomeApplied, nil
}

// ListServerBans lists the local instance's active server decisions.
func (r *ModerationRepository) ListServerBans(ctx context.Context) ([]moderation.ServerTarget, error) {
	rows, err := r.db.QueryContext(ctx, `
        SELECT kind, hostname FROM instance_server_bans
        WHERE authority_did=$1 ORDER BY kind, hostname`, r.gates.AuthorityDID())
	if err != nil {
		return nil, fmt.Errorf("list server bans: %w", err)
	}
	defer rows.Close()
	bans := []moderation.ServerTarget{}
	for rows.Next() {
		var target moderation.ServerTarget
		if err := rows.Scan(&target.Kind, &target.Hostname); err != nil {
			return nil, fmt.Errorf("scan server ban: %w", err)
		}
		bans = append(bans, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read server bans: %w", err)
	}
	return bans, nil
}
