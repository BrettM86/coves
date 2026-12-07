package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/communities"

	"github.com/lib/pq"
)

// pqUniqueViolation is the SQLSTATE Postgres reports for a unique-constraint
// violation.
const pqUniqueViolation = "23505"

// communityCreationLimitLockKeySQL is the transaction-scoped advisory lock
// every creation-limit reservation takes, namespaced away from other advisory
// lock users. One key for all creators, because the instance limit counts them
// all.
const communityCreationLimitLockKeySQL = "hashtext('community-creation-limits')"

// recentCommunityCreatesSQL is the WITH clause both the creation-limit
// reservation and the creation allowance count from, so the two count the
// same creates. recent holds every community create on this instance in the
// 168 hours before $3 (hours, not days, so a daylight-saving change in the
// session time zone cannot stretch the window); communities.creationLimitWindow
// must match it, since the allowance computes nextAvailableAt from it: hosted communities ($2) and provisioning rows whose community has not
// finished. Only communities with stored credentials count: hosted_by_did and
// created_at come from records anyone can publish. Provisioning rows are
// always this instance's own, so they carry no host filter.
const recentCommunityCreatesSQL = `
		WITH recent AS (
			SELECT created_by_did, created_at
			FROM communities
			WHERE hosted_by_did = $2
			  AND pds_refresh_token_encrypted IS NOT NULL
			  AND created_at > $3::timestamptz - interval '168 hours'
			UNION ALL
			SELECT p.created_by_did, p.created_at
			FROM community_provisioning_accounts p
			WHERE p.created_at > $3::timestamptz - interval '168 hours'
			  AND NOT EXISTS (
				SELECT 1 FROM communities c
				WHERE c.handle = p.handle AND c.pds_refresh_token_encrypted IS NOT NULL
			  )
		)`

// ReserveProvisioningAccount saves a provisioning account like
// SaveProvisioningAccount, unless the creator has created limits.PerAccountPerWeek
// communities in the last 7 days or the instance limits.InstancePerHour in the
// last hour; then it saves nothing and returns *communities.CreationLimitError,
// the per-account limit checked first. A limit of zero or less is not enforced.
// A create counts once whether it is a community this instance hosts or a
// pending provisioning account. Reservations hold one advisory lock while they
// count and insert, so concurrent reservations cannot overshoot either limit.
func (r *postgresCommunityRepo) ReserveProvisioningAccount(ctx context.Context, account *communities.ProvisioningAccount, limits communities.CreationLimits) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin community creation reservation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(`+communityCreationLimitLockKeySQL+`)`); err != nil {
		return fmt.Errorf("failed to lock community creation limits: %w", err)
	}
	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return fmt.Errorf("failed to read the database clock: %w", err)
	}

	var createdByAccount, createdOnInstance int
	err = tx.QueryRowContext(ctx, recentCommunityCreatesSQL+`
		SELECT
			count(*) FILTER (WHERE created_by_did = $1),
			count(*) FILTER (WHERE created_at > $3::timestamptz - interval '1 hour')
		FROM recent`,
		account.CreatedByDID, account.HostedByDID, now,
	).Scan(&createdByAccount, &createdOnInstance)
	if err != nil {
		return fmt.Errorf("failed to count recent community creates: %w", err)
	}
	switch {
	case limits.PerAccountPerWeek > 0 && createdByAccount >= limits.PerAccountPerWeek:
		return &communities.CreationLimitError{Code: communities.CreationLimitAccountWeekly, Limit: limits.PerAccountPerWeek}
	case limits.InstancePerHour > 0 && createdOnInstance >= limits.InstancePerHour:
		return &communities.CreationLimitError{Code: communities.CreationLimitInstanceHourly, Limit: limits.InstancePerHour}
	}

	if err := r.insertProvisioningAccount(ctx, tx, account); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit community creation reservation: %w", err)
	}
	return nil
}

// SaveProvisioningAccount stores a community PDS account's generated
// credentials before createAccount is called. A second account for one handle
// is refused with ErrProvisioningAccountExists.
func (r *postgresCommunityRepo) SaveProvisioningAccount(ctx context.Context, account *communities.ProvisioningAccount) error {
	return r.insertProvisioningAccount(ctx, r.db, account)
}

// provisioningAccountWriter is a *sql.DB or a *sql.Tx.
type provisioningAccountWriter interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertProvisioningAccount seals the account's password and inserts it
// through db, mapping a held handle to ErrProvisioningAccountExists. created_at
// is the clock time of the insert, which a reservation's window counts compare
// against.
func (r *postgresCommunityRepo) insertProvisioningAccount(ctx context.Context, db provisioningAccountWriter, account *communities.ProvisioningAccount) error {
	passwordCiphertext, err := r.cipher.Encrypt(account.PDSPassword, communityProvisioningPasswordCredentialContext(account.Handle))
	if err != nil {
		return fmt.Errorf("failed to encrypt community provisioning password: %w", err)
	}

	_, err = db.ExecContext(ctx, `
		INSERT INTO community_provisioning_accounts (
			handle, name, created_by_did, hosted_by_did, pds_url, pds_email, pds_password_encrypted, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, clock_timestamp())`,
		account.Handle, account.Name, account.CreatedByDID, account.HostedByDID,
		account.PDSURL, account.PDSEmail, passwordCiphertext)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == pqUniqueViolation {
			return communities.ErrProvisioningAccountExists
		}
		return fmt.Errorf("failed to save community provisioning account: %w", err)
	}
	return nil
}

// GetProvisioningAccountByHandle returns the provisioning account holding the
// handle, or ErrProvisioningAccountNotFound.
func (r *postgresCommunityRepo) GetProvisioningAccountByHandle(ctx context.Context, handle string) (*communities.ProvisioningAccount, error) {
	account := &communities.ProvisioningAccount{}
	var passwordCiphertext []byte
	err := r.db.QueryRowContext(ctx, `
		SELECT handle, name, created_by_did, hosted_by_did, pds_url, pds_email, pds_password_encrypted, created_at
		FROM community_provisioning_accounts
		WHERE handle = $1`, handle,
	).Scan(&account.Handle, &account.Name, &account.CreatedByDID, &account.HostedByDID,
		&account.PDSURL, &account.PDSEmail, &passwordCiphertext, &account.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, communities.ErrProvisioningAccountNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get community provisioning account: %w", err)
	}

	account.PDSPassword, err = r.cipher.Decrypt(passwordCiphertext, communityProvisioningPasswordCredentialContext(account.Handle))
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt community provisioning password: %w", err)
	}
	return account, nil
}

// DeleteProvisioningAccount removes the provisioning account holding the
// handle. Deleting one that does not exist is not an error.
func (r *postgresCommunityRepo) DeleteProvisioningAccount(ctx context.Context, handle string) error {
	if _, err := r.db.ExecContext(ctx,
		`DELETE FROM community_provisioning_accounts WHERE handle = $1`, handle); err != nil {
		return fmt.Errorf("failed to delete community provisioning account: %w", err)
	}
	return nil
}

// AttachHostedCredentials stores credentials on a community row that has none
// and is hosted by community.HostedByDID: the row the firehose consumer indexes
// when it sees the profile record before CreateCommunity stores the account.
// It never overwrites existing credentials or touches another host's row
// (ErrCommunityCredentialsConflict); with no row at all it returns
// ErrCommunityNotFound.
func (r *postgresCommunityRepo) AttachHostedCredentials(ctx context.Context, community *communities.Community) error {
	passwordCiphertext, err := encryptOptionalCredential(
		r.cipher, community.PDSPassword, communityPDSPasswordCredentialContext(community.DID))
	if err != nil {
		return fmt.Errorf("failed to encrypt community PDS password: %w", err)
	}
	accessTokenCiphertext, err := encryptOptionalCredential(
		r.cipher, community.PDSAccessToken, communityPDSAccessTokenCredentialContext(community.DID))
	if err != nil {
		return fmt.Errorf("failed to encrypt community PDS access token: %w", err)
	}
	refreshTokenCiphertext, err := encryptOptionalCredential(
		r.cipher, community.PDSRefreshToken, communityPDSRefreshTokenCredentialContext(community.DID))
	if err != nil {
		return fmt.Errorf("failed to encrypt community PDS refresh token: %w", err)
	}

	result, err := r.db.ExecContext(ctx, `
		UPDATE communities
		SET
			pds_email = $3,
			pds_password_encrypted = $4,
			pds_access_token_encrypted = $5,
			pds_refresh_token_encrypted = $6,
			pds_url = $7,
			updated_at = NOW()
		WHERE did = $1
		  AND hosted_by_did = $2
		  AND pds_refresh_token_encrypted IS NULL`,
		community.DID, community.HostedByDID, nullString(community.PDSEmail),
		passwordCiphertext, accessTokenCiphertext, refreshTokenCiphertext, nullString(community.PDSURL))
	if err != nil {
		return fmt.Errorf("failed to attach community credentials: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to read attached community credentials row count: %w", err)
	}
	if updated == 1 {
		return nil
	}

	var exists bool
	if err := r.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM communities WHERE did = $1)`, community.DID,
	).Scan(&exists); err != nil {
		return fmt.Errorf("failed to check community row after credential attach: %w", err)
	}
	if !exists {
		return communities.ErrCommunityNotFound
	}
	return communities.ErrCommunityCredentialsConflict
}

// ListRecentCommunityCreateTimes returns, ascending, the created_at of every
// create ReserveProvisioningAccount counts against creatorDID on the instance
// hostedByDID, over the 7 days before the database clock. It takes no lock, so
// it is a snapshot a concurrent reservation may change.
func (r *postgresCommunityRepo) ListRecentCommunityCreateTimes(ctx context.Context, creatorDID, hostedByDID string) ([]time.Time, error) {
	var now time.Time
	if err := r.db.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return nil, fmt.Errorf("failed to read the database clock: %w", err)
	}
	rows, err := r.db.QueryContext(ctx, recentCommunityCreatesSQL+`
		SELECT created_at FROM recent
		WHERE created_by_did = $1
		ORDER BY created_at`,
		creatorDID, hostedByDID, now)
	if err != nil {
		return nil, fmt.Errorf("failed to list recent community creates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	createTimes := []time.Time{}
	for rows.Next() {
		var createdAt time.Time
		if err := rows.Scan(&createdAt); err != nil {
			return nil, fmt.Errorf("failed to scan recent community create: %w", err)
		}
		createTimes = append(createTimes, createdAt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to list recent community creates: %w", err)
	}
	return createTimes, nil
}
