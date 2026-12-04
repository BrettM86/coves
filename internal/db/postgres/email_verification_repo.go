package postgres

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/emailverification"
)

type postgresEmailVerificationRepo struct {
	db *sql.DB
}

// NewEmailVerificationRepository returns the Postgres email verification repository.
func NewEmailVerificationRepository(db *sql.DB) emailverification.Repository {
	return &postgresEmailVerificationRepo{db: db}
}

// VerifiedMethods returns the methods recorded in user_verifications for did,
// or an empty, non-nil slice when there are none.
func (r *postgresEmailVerificationRepo) VerifiedMethods(ctx context.Context, did string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT method FROM user_verifications WHERE did = $1 ORDER BY method`, did)
	if err != nil {
		return nil, fmt.Errorf("query verified methods: %w", err)
	}
	defer func() { _ = rows.Close() }()

	methods := []string{}
	for rows.Next() {
		var method string
		if err := rows.Scan(&method); err != nil {
			return nil, fmt.Errorf("scan verified method: %w", err)
		}
		methods = append(methods, method)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate verified methods: %w", err)
	}
	return methods, nil
}

// SavePendingCode replaces did's pending code and resets its wrong-attempt
// count. It writes nothing for an erased DID: the shared erasure gate makes it
// either finish before an erasure starts or see the erasure marker.
func (r *postgresEmailVerificationRepo) SavePendingCode(ctx context.Context, did, codeHash string, expiresAt time.Time) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin save pending code transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	erased, err := erasureGateTx(ctx, tx, did)
	if err != nil {
		return fmt.Errorf("save pending verification code: %w", err)
	}
	if erased {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO email_verification_codes (did, code_hash, wrong_attempts, expires_at, created_at)
		VALUES ($1, $2, 0, $3, NOW())
		ON CONFLICT (did) DO UPDATE SET
			code_hash = EXCLUDED.code_hash,
			wrong_attempts = 0,
			expires_at = EXCLUDED.expires_at,
			created_at = EXCLUDED.created_at
	`, did, codeHash, expiresAt); err != nil {
		return fmt.Errorf("save pending verification code: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit pending verification code: %w", err)
	}
	return nil
}

// ConfirmCode checks codeHash against did's pending code. The pending row is
// locked for the whole check so concurrent submissions are serialized: a
// correct code verifies at most once, and exactly MaxWrongAttempts wrong
// submissions answer ErrInvalidCode before the code is void. The shared
// erasure gate is taken before the row lock, so an erasure waits for an
// in-flight confirmation and then deletes what it wrote; an erased DID writes
// nothing and gets ErrExpiredCode.
func (r *postgresEmailVerificationRepo) ConfirmCode(ctx context.Context, did, codeHash string, now time.Time) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin confirm transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	erased, err := erasureGateTx(ctx, tx, did)
	if err != nil {
		return fmt.Errorf("confirm verification code: %w", err)
	}
	if erased {
		return emailverification.ErrExpiredCode
	}

	var storedHash string
	var wrongAttempts int
	var expiresAt time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT code_hash, wrong_attempts, expires_at
		FROM email_verification_codes
		WHERE did = $1
		FOR UPDATE
	`, did).Scan(&storedHash, &wrongAttempts, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return emailverification.ErrExpiredCode
	}
	if err != nil {
		return fmt.Errorf("lock pending verification code: %w", err)
	}

	if !expiresAt.After(now) || wrongAttempts >= emailverification.MaxWrongAttempts {
		return emailverification.ErrExpiredCode
	}

	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(codeHash)) != 1 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE email_verification_codes SET wrong_attempts = wrong_attempts + 1 WHERE did = $1`, did); err != nil {
			return fmt.Errorf("record wrong verification attempt: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit wrong verification attempt: %w", err)
		}
		return emailverification.ErrInvalidCode
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_verifications (did, method, verified_at)
		VALUES ($1, $2, $3)
		ON CONFLICT (did, method) DO NOTHING
	`, did, emailverification.MethodEmail, now); err != nil {
		return fmt.Errorf("record email verification: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM email_verification_codes WHERE did = $1`, did); err != nil {
		return fmt.Errorf("remove pending verification code: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit email verification: %w", err)
	}
	return nil
}
