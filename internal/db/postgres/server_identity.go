package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"Coves/internal/core/accountbans"
)

// ServerIdentityLookup asks the account owner to resolve the DID. Only
// persisted evidence can decide a ban, including a route accepted without
// a verified handle or an identity move that won a concurrent lookup.
type ServerIdentityLookup func(context.Context, string) error

func ServerBanWithIdentity(ctx context.Context, db *sql.DB, authority, did string, lookup ServerIdentityLookup) (bool, error) {
	banned, err := ServerBan(ctx, db, authority, did)
	if !errors.Is(err, accountbans.ErrServerUnresolved) {
		return banned, err
	}
	reason, err := resolveServerBan(ctx, db, authority, did, lookup)
	return reason != "", err
}

func resolveServerBan(ctx context.Context, db *sql.DB, authority, did string, lookup ServerIdentityLookup) (string, error) {
	if lookup == nil {
		return "", accountbans.ErrServerUnresolved
	}
	var paired bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM account_identities WHERE did=$1 AND paired)", did).Scan(&paired); err != nil {
		return "", fmt.Errorf("read account pairing: %w", err)
	}
	// A paired actor on a trusted bridge can only be waiting for a profile.
	// Repeating the network lookup cannot supply that origin.
	if paired {
		return "", accountbans.ErrServerUnresolved
	}
	lookupErr := lookup(ctx, did)
	var reason sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT server_ban_reason($1,$2)", authority, did).Scan(&reason); err != nil {
		return "", fmt.Errorf("check resolved server: %w", err)
	}
	if reason.Valid {
		return reason.String, nil
	}
	if lookupErr != nil {
		return "", fmt.Errorf("%w: %w: %w", accountbans.ErrServerUnresolved, accountbans.ErrServerLookupRequired, lookupErr)
	}
	return "", accountbans.ErrServerUnresolved
}

func WithSubscriptionIdentity(lookup ServerIdentityLookup) AccountRestrictionOption {
	return func(r *accountRestriction) { r.subscriptionIdentity = lookup }
}

func WithAdmissionIdentity(lookup ServerIdentityLookup) AdmissionRepositoryOption {
	return func(r *postgresAdmissionRepo) { r.admissionIdentity = lookup }
}
