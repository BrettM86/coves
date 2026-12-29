package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"Coves/internal/core/accountbans"
	"Coves/internal/core/moderation"
)

// AccountBanReader reads an account's active instance ban decision made by
// this instance.
type AccountBanReader struct {
	db             *sql.DB
	instanceDID    string
	visibilityOnly bool
	resolve        ServerIdentityLookup
}

// NewAccountBanReader returns the account-ban read over db for bans whose
// authority is instanceDID.
func NewAccountBanReader(db *sql.DB, instanceDID string) *AccountBanReader {
	return &AccountBanReader{db: db, instanceDID: instanceDID}
}

// WithServerIdentity allows a participation check to resolve a missing account.
func (r *AccountBanReader) WithServerIdentity(lookup ServerIdentityLookup) *AccountBanReader {
	r.resolve = lookup
	return r
}

// NewAccountBanVisibilityReader leaves unverified actors visible on profile
// reads. Participation and authority checks use NewAccountBanReader instead.
func NewAccountBanVisibilityReader(db *sql.DB, instanceDID string) *AccountBanReader {
	return &AccountBanReader{db: db, instanceDID: instanceDID, visibilityOnly: true}
}

// ActiveBan returns the account's active ban decision, or nil when there is
// none. An active decision whose expiry has passed is still returned: whether
// it is in force is Ban.InForce's call on the server's clock. Only a decision
// whose action records the account subject kind is a ban: a community removal
// records the community kind.
func (r *AccountBanReader) ActiveBan(ctx context.Context, accountDID string) (*accountbans.Ban, error) {
	var ban accountbans.Ban
	var actionID, reason, server sql.NullString
	var expiresAt sql.NullTime
	err := r.db.QueryRowContext(ctx, `
        SELECT a.id, a.reason, a.expires_at, server_ban_reason($2, $3)
        FROM (SELECT 1) actor
        LEFT JOIN moderation_decisions d ON d.subject_uri = $1 AND d.authority_did = $2
            AND d.scope_kind = 'instance' AND d.kind = 'removal' AND d.active
        LEFT JOIN moderation_actions a ON a.id = d.active_action_id AND a.subject_kind = 'account'
    `, moderation.AccountSubjectURI(accountDID), r.instanceDID, accountDID).Scan(&actionID, &reason, &expiresAt, &server)
	if err != nil {
		return nil, fmt.Errorf("reading account ban: %w", err)
	}
	if !server.Valid && !r.visibilityOnly && (!actionID.Valid || (expiresAt.Valid && !expiresAt.Time.After(time.Now()))) {
		server.String, err = resolveServerBan(ctx, r.db, r.instanceDID, accountDID, r.resolve)
		if err != nil {
			return nil, err
		}
	}
	if server.String != "" {
		return &accountbans.Ban{Reason: server.String}, nil
	}
	if !actionID.Valid {
		return nil, nil
	}
	ban.ActionID = actionID.String
	ban.Reason = reason.String
	if expiresAt.Valid {
		expiry := expiresAt.Time.UTC()
		ban.ExpiresAt = &expiry
	}
	return &ban, nil
}
