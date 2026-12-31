package oauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

type withdrawalTarget struct {
	incarnation string
	generation  int64
}

// DisconnectSavesEnrollment applies confirmed loss of all access only to
// the incarnation and generation observed before obtaining that evidence.
func (s *PostgresSavesAuthorizationStore) DisconnectSavesEnrollment(ctx context.Context, owner syntax.DID, origin, incarnation string, generation int64) error {
	_, err := s.disconnect(ctx, owner, origin, nil, withdrawalTarget{incarnation, generation})
	return err
}

// PostgreSQL LEAST ignores NULL. A failed check must preserve the earlier
// verification expiry before overwriting checked_at for retry scheduling.
// Pre-verification rows have only the last authorization update as evidence.
const savesGrantExpiry = `LEAST(lost_at, COALESCE(checked_at + interval '1 hour', updated_at))`

// Retired sessions still count. A caller may limit the sweep to an earlier
// instant, never advance the database clock.
const lapsedSaves = `SELECT owner_did, origin, generation FROM saves_authorizations
	WHERE phase='active' OR (phase='retired' AND lost_at IS NOT NULL) GROUP BY owner_did, origin, generation
	HAVING max(expires_at) <= LEAST($1::timestamptz, statement_timestamp())`

// Call only after locking the generation. Neither a replacement nor an
// overdue check may erase evidence that the whole enrollment has lapsed.
func checkSavesLapse(ctx context.Context, tx *sql.Tx, owner, origin string, generation int64) error {
	var expired bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM (`+lapsedSaves+`) l WHERE owner_did=$2 AND origin=$3 AND generation=$4)`, nil, owner, origin, generation).Scan(&expired)
	if err != nil {
		return fmt.Errorf("check saves lapse: %w", err)
	}
	if expired {
		return ErrSavesAuthorizationConflict
	}
	return nil
}

func (s *PostgresSavesAuthorizationStore) disconnect(ctx context.Context, owner syntax.DID, origin string, sweep *sql.NullTime, expected withdrawalTarget) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin saves disconnect: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSavesOwner(ctx, tx, owner.String()); err != nil {
		return false, err
	}
	var current withdrawalTarget
	err = tx.QueryRowContext(ctx, `SELECT incarnation,generation FROM saves_enrollment_fences
		WHERE owner_did=$1 AND origin=$2 FOR UPDATE`, owner.String(), origin).Scan(&current.incarnation, &current.generation)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock disconnect fence: %w", err)
	}
	if expected != current {
		return false, nil
	}
	generation := current.generation
	if sweep != nil {
		// Recheck under the enrollment lock after any concurrent activation or recovery.
		var due bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM (`+lapsedSaves+`) l
			WHERE owner_did=$2 AND origin=$3 AND generation=$4)`, *sweep, owner.String(), origin, generation).Scan(&due); err != nil || !due {
			return false, err
		}
	}
	if err := withdrawLocked(ctx, tx, owner, origin, generation); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit saves disconnect: %w", err)
	}
	return true, nil
}

// The owner and current enrollment are locked before advancing the fence.
func withdrawLocked(ctx context.Context, tx *sql.Tx, owner syntax.DID, origin string, generation int64) error {
	if _, err := retireSavesRows(ctx, tx, `owner_did=$1 AND origin=$2 AND generation=$3`, owner.String(), origin, generation); err != nil {
		return err
	}
	// Advancing the fence also starts broker cooldown for catalogued Spaces.
	if _, err := tx.ExecContext(ctx, `WITH advanced AS (
		UPDATE saves_enrollment_fences SET generation=generation+1 WHERE owner_did=$1 AND origin=$2
		RETURNING owner_did,origin,incarnation,generation-1 AS generation)
		INSERT INTO saves_erasures(owner_did,origin,incarnation,generation)
		SELECT * FROM advanced WHERE EXISTS (SELECT FROM saves_authorizations
		WHERE owner_did=$1 AND origin=$2 AND generation=$3)`, owner.String(), origin, generation); err != nil {
		return fmt.Errorf("queue saves erasure: %w", err)
	}
	return nil
}

// DisconnectLapsedSavesEnrollments withdraws enrollments at the last scoped session deadline.
// A zero time uses PostgreSQL time; a nonzero value sets an upper bound.
func (s *PostgresSavesAuthorizationStore) DisconnectLapsedSavesEnrollments(ctx context.Context, now time.Time) (int, error) {
	sweep := sql.NullTime{Time: now, Valid: !now.IsZero()}
	rows, err := s.db.QueryContext(ctx, `SELECT owner_did,origin,incarnation,generation FROM (`+lapsedSaves+`) l
		JOIN saves_enrollment_fences USING(owner_did,origin,generation)`, sweep)
	if err != nil {
		return 0, fmt.Errorf("list lapsed enrollments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type candidate struct {
		owner, origin string
		withdrawalTarget
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.owner, &c.origin, &c.incarnation, &c.generation); err != nil {
			return 0, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var count int
	var failures error
	for _, c := range candidates {
		ok, err := s.disconnect(ctx, syntax.DID(c.owner), c.origin, &sweep, c.withdrawalTarget)
		if ok {
			count++
		}
		failures = errors.Join(failures, err)
	}
	return count, failures
}

// PendingSavesErasures lists unfinished erasures.
func (s *PostgresSavesAuthorizationStore) PendingSavesErasures(ctx context.Context) ([]saves.Erasure, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,owner_did,origin,generation,requested_at,attempts,retry_at
		FROM saves_erasures ORDER BY requested_at,id`)
	if err != nil {
		return nil, fmt.Errorf("list saves erasures: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var pending []saves.Erasure
	for rows.Next() {
		var e saves.Erasure
		if err := rows.Scan(&e.ID, &e.OwnerDID, &e.Origin, &e.Generation, &e.RequestedAt, &e.Attempts, &e.RetryAt); err != nil {
			return nil, fmt.Errorf("scan saves erasure: %w", err)
		}
		pending = append(pending, e)
	}
	return pending, rows.Err()
}

// EraseSaves erases one retired generation's local private data.
func (s *PostgresSavesAuthorizationStore) EraseSaves(ctx context.Context, e saves.Erasure) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saves erasure: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Match the account deletion cascade: catalogue before authorizations.
	// Use only the persisted job's identity, including its incarnation.
	if _, err := tx.ExecContext(ctx, `DELETE FROM saves_catalogue c USING saves_erasures j
		WHERE j.id=$1 AND c.owner_did=j.owner_did AND c.origin=j.origin
		AND c.incarnation=j.incarnation AND c.generation=j.generation`, e.ID); err != nil {
		return fmt.Errorf("erase retired saves membership: %w", err)
	}
	// Account deletion already erased the authorizations if the fence is gone.
	if _, err := tx.ExecContext(ctx, `WITH job AS (DELETE FROM saves_erasures WHERE id=$1 RETURNING *)
		DELETE FROM saves_authorizations a USING job j, saves_enrollment_fences f
		WHERE f.owner_did=j.owner_did AND f.origin=j.origin AND f.incarnation=j.incarnation
		AND a.owner_did=j.owner_did AND a.origin=j.origin AND a.generation=j.generation AND a.phase='retired'`, e.ID); err != nil {
		return fmt.Errorf("erase retired saves generation: %w", err)
	}
	return tx.Commit()
}

func (s *PostgresSavesAuthorizationStore) RetrySavesErasureAt(ctx context.Context, e saves.Erasure, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE saves_erasures SET retry_at=$2,attempts=attempts+1
		WHERE id=$1 AND attempts=$3`, e.ID, at, e.Attempts); err != nil {
		return fmt.Errorf("schedule saves retry: %w", err)
	}
	return nil
}
