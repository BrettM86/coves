package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"Coves/internal/validation"

	"github.com/lib/pq"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/communities"
	"Coves/internal/core/users"
)

type accountState struct {
	users.AccountSnapshot
	endpoint        string
	stale, observed bool
}

func readAccount(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, did string,
) (accountState, error) {
	var a accountState
	a.DID = did
	err := q.QueryRowContext(ctx, `SELECT COALESCE(i.version,0), COALESCE(r.lifetime,0), COALESCE(i.handle,''), COALESCE(i.pds_url,''), d.did IS NOT NULL,
 COALESCE(i.paired,false), EXISTS(SELECT FROM users WHERE did=$1),
 CASE WHEN i.did IS NULL THEN COALESCE((SELECT claim FROM account_discoveries WHERE did=$1 AND expires_at>statement_timestamp() ORDER BY expires_at DESC LIMIT 1),0) ELSE 0 END
 FROM (SELECT $1::text AS did) subject LEFT JOIN account_identities i USING(did)
 LEFT JOIN account_reinstatements r USING(did) LEFT JOIN deleted_accounts d USING(did)`, did).Scan(&a.Version, &a.Lifetime, &a.Handle, &a.endpoint, &a.Erased, &a.Paired, &a.HasUser, &a.Claim)
	if err != nil {
		return a, fmt.Errorf("read account version: %w", err)
	}
	return a, nil
}

func (r *postgresUserRepo) AccountSnapshot(ctx context.Context, did string) (users.AccountSnapshot, error) {
	a, err := readAccount(ctx, r.db, did)
	return a.AccountSnapshot, err
}

// The subject lock serializes the absent row too. Read in a new statement
// after waiting, so READ COMMITTED sees the winner. Never call a resolver here.
func lockAccount(ctx context.Context, tx *sql.Tx, did string, exclusive bool) (accountState, error) {
	var a accountState
	lock := "pg_advisory_xact_lock_shared"
	if exclusive {
		lock = "pg_advisory_xact_lock"
	}
	if _, err := tx.ExecContext(ctx, "SELECT "+lock+"("+ErasureLockKeySQL+")", did); err != nil {
		return a, fmt.Errorf("lock account erasure: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(`+communities.BanSubjectLockKeySQL+`)`, did); err != nil {
		return a, fmt.Errorf("lock account subject: %w", err)
	}
	a, err := readAccount(ctx, tx, did)
	if err != nil {
		return a, err
	}
	if before, ok := users.LookupSnapshot(ctx); ok {
		commit, ordered := users.PendingProfile(ctx)
		markedDelete := ordered && commit.Delete && before.Erased
		if before.DID != did || before.Lifetime != a.Lifetime || (a.Erased && !markedDelete) {
			return a, users.ErrLifetimeChanged
		}
		a.observed = true
		a.stale = before.Version != a.Version
		if before.Claim != 0 {
			var live bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM account_discoveries WHERE claim=$1 AND did=$2 AND expires_at>clock_timestamp() FOR UPDATE)`, before.Claim, did).Scan(&live); err != nil {
				return a, fmt.Errorf("check discovery lease: %w", err)
			}
			if !live {
				return a, users.ErrIdentityChanged
			}
		}
	}
	return a, nil
}

func (r *postgresUserRepo) ClaimDiscovery(ctx context.Context, did string) (users.AccountSnapshot, error) {
	var empty users.AccountSnapshot
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, fmt.Errorf("begin discovery: %w", err)
	}
	defer tx.Rollback()
	a, err := lockAccount(ctx, tx, did, false)
	if err != nil {
		return empty, err
	}
	if a.Erased {
		return empty, users.ErrLifetimeChanged
	}
	if a.stale {
		return empty, users.ErrIdentityChanged
	}
	if a.Version == 0 {
		// Reap a bounded batch on every new claim, including abandoned
		// claims for DIDs that are never seen again.
		if _, err := tx.ExecContext(ctx, `DELETE FROM account_discoveries WHERE claim IN
		 (SELECT claim FROM account_discoveries WHERE expires_at<=statement_timestamp() ORDER BY expires_at LIMIT 32 FOR UPDATE SKIP LOCKED)`); err != nil {
			return empty, fmt.Errorf("reap account discoveries: %w", err)
		}
		if err := tx.QueryRowContext(ctx, `INSERT INTO account_discoveries(did) VALUES($1) RETURNING claim`, did).Scan(&a.Claim); err != nil {
			return empty, fmt.Errorf("publish discovery: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return empty, fmt.Errorf("commit discovery: %w", err)
	}
	return a.AccountSnapshot, nil
}

func (r *postgresUserRepo) ReleaseDiscovery(ctx context.Context, claim int64) error {
	if _, err := r.db.ExecContext(ctx, `DELETE FROM account_discoveries WHERE claim=$1`, claim); err != nil {
		return fmt.Errorf("release discovery: %w", err)
	}
	return nil
}

func (r *postgresUserRepo) RecordEndpoint(ctx context.Context, doc *identity.DeclaredIdentity, transient bool) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin endpoint observation: %w", err)
	}
	defer tx.Rollback()
	a, err := lockAccount(ctx, tx, doc.DID, false)
	if err != nil {
		return err
	}
	if !a.observed {
		return users.ErrIdentityChanged
	}
	if err := a.recordEndpoint(ctx, tx, doc, transient); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit account endpoint: %w", err)
	}
	return nil
}

func (a accountState) recordEndpoint(ctx context.Context, tx *sql.Tx, doc *identity.DeclaredIdentity, transient bool) error {
	endpoint, paired := users.UnverifiedEndpoint(a.DID, a.Handle, a.endpoint, a.Paired, transient, doc)
	if endpoint == "" {
		return users.ErrAccountIdentity
	}
	if err := a.accept(ctx, tx, a.Handle, endpoint, paired, a.HasUser); err != nil {
		return err
	}
	if a.HasUser {
		var projected string
		if err := tx.QueryRowContext(ctx, `UPDATE users SET pds_url=$2 WHERE did=$1 RETURNING did`, a.DID, endpoint).Scan(&projected); err != nil {
			return fmt.Errorf("project account endpoint: %w", err)
		}
	}
	return nil
}

// accept is the only writer of live identity evidence. A fresh observation
// advances the fence even when the display projection needs no change. Claim
// the handle here before projecting it, including for an unpaired user.
func (a accountState) accept(ctx context.Context, tx *sql.Tx, handle, endpoint string, paired, projected bool) error {
	if a.stale {
		return users.ErrIdentityChanged
	}
	if a.Erased {
		return users.ErrLifetimeChanged
	}
	var version int64
	err := tx.QueryRowContext(ctx, `INSERT INTO account_identities(did,handle,pds_url,paired,handle_reserved,handle_domain) VALUES($1,$2,$3,$4,$5,$6)
 ON CONFLICT(did) DO UPDATE SET handle=excluded.handle,pds_url=excluded.pds_url,paired=excluded.paired,
 handle_domain=excluded.handle_domain,handle_reserved=excluded.handle_reserved,version=excluded.version
 RETURNING version`, a.DID, handle, endpoint, paired, projected, validation.HandleDomain(strings.ToLower(handle))).Scan(&version)
	if err != nil {
		var violation *pq.Error
		if errors.As(err, &violation) && violation.Code == "23505" && violation.Constraint == "account_identity_handle" {
			return users.ErrHandleAlreadyTaken
		}
		return fmt.Errorf("accept account identity: %w", err)
	}
	return nil
}
