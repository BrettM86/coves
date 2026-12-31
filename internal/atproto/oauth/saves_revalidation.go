package oauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
)

func (s *PostgresSavesAuthorizationStore) verificationMarker(ctx context.Context) (int64, error) {
	if s.db == nil {
		return 0, errors.New("saves database unavailable")
	}
	var marker int64
	if err := s.db.QueryRowContext(ctx, `SELECT nextval('saves_verification_order')`).Scan(&marker); err != nil {
		return 0, fmt.Errorf("order saves startup: %w", err)
	}
	return marker, nil
}

// A database outage at startup must not change OAuth metadata. Until the
// job obtains a marker, no retained or newly activated grant is usable.
func (s *savesAuthorization) markStartup(ctx context.Context) error {
	if s.started.Load() != 0 {
		return nil
	}
	marker, err := s.store.verificationMarker(ctx)
	if err != nil {
		return err
	}
	s.started.CompareAndSwap(0, marker)
	return nil
}

func (a SavesAuthorization) checkAge() time.Duration {
	if a.observedAt.IsZero() {
		return time.Since(a.CheckedAt)
	}
	return a.observedAt.Sub(a.CheckedAt)
}

func (h *OAuthHandler) currentSavesGrant(a SavesAuthorization) bool {
	return a.Phase == SavesPhaseActive && !a.sessionExpired &&
		a.Origin == h.instanceOrigin() && a.Purpose == SavesPurpose &&
		a.ConsentVersion == h.saves.consentVersion && a.GrantSessionID != ""
}

func (h *OAuthHandler) usableSavesGrant(a SavesAuthorization) bool {
	age := a.checkAge()
	started := h.saves.started.Load()
	return h.currentSavesGrant(a) && a.FailedChecks == 0 &&
		started > 0 && a.verification > started && age >= 0 && age < time.Hour
}

const savesCheckTimeout = 10 * time.Second

func (h *OAuthHandler) checkDue(a SavesAuthorization) bool {
	// Refresh cannot supply consent to a different disclosure. Leave the
	// grant outside the cycle budget.
	if a.ConsentVersion != h.saves.consentVersion || a.Purpose != SavesPurpose {
		return false
	}
	age := a.checkAge()
	if a.FailedChecks > 0 {
		return age < 0 || age >= saves.Backoff(a.FailedChecks)
	}
	return !h.usableSavesGrant(a) || age >= 30*time.Minute
}

// RevalidateSavesGrants explicitly checks retained grants with the provider.
func (h *OAuthHandler) RevalidateSavesGrants(ctx context.Context) error {
	_, err := h.checkSavesGrants(ctx, false)
	return err
}

// CheckDueSavesGrants runs at startup and periodically. Serialize the network
// calls so a slow PDS occupies at most one coordination connection.
func (h *OAuthHandler) CheckDueSavesGrants(ctx context.Context) error {
	_, err := h.CheckSavesGrantCoverage(ctx)
	return err
}

// CheckSavesGrantCoverage reports a complete pass separately from individual
// provider failures. Failed grants remain unusable and respect their backoff.
func (h *OAuthHandler) CheckSavesGrantCoverage(ctx context.Context) (bool, error) {
	return h.checkSavesGrants(ctx, true)
}

var errCheckBudget = errors.New("private grant check cycle incomplete")

func (h *OAuthHandler) checkSavesGrants(ctx context.Context, scheduled bool) (bool, error) {
	if h.saves == nil {
		return true, nil
	}
	if h.saves.mode() == savesOff {
		return false, nil
	}
	if err := h.saves.markStartup(ctx); err != nil {
		return false, err
	}
	records, err := h.saves.store.SavesGrantChecks(ctx, h.instanceOrigin())
	if err != nil {
		return false, err
	}
	// Drain first checks before routine rechecks, even when a full startup
	// pass spans many cycles. Already paused grants retry on their backoff.
	started := h.saves.started.Load()
	var failures error
	complete := true
	for _, first := range []bool{true, false} {
		for _, a := range records {
			if first != (a.verification <= started && a.FailedChecks == 0) {
				continue
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if scheduled && !h.checkDue(a) {
				continue
			}
			if h.saves.mode() == savesOff {
				return false, failures
			}
			if deadline, ok := ctx.Deadline(); scheduled && ok && time.Until(deadline) < savesCheckTimeout+sessionPersistenceTimeout {
				return complete && !first, failures
			}
			checked, err := h.revalidateGrant(ctx, a, scheduled)
			if errors.Is(err, errCheckBudget) {
				return complete && !first, failures
			}
			if first && !checked {
				complete = false
			}
			if err != nil {
				failures = errors.Join(failures, err)
			}
		}
	}
	return complete && ctx.Err() == nil, errors.Join(failures, ctx.Err())
}

func (h *OAuthHandler) revalidateGrant(cycle context.Context, a SavesAuthorization, scheduled bool) (bool, error) {
	app := h.savesClientApp(h.saves.store)
	store := savesGrantStore{ClientAuthStore: h.saves.store, handler: h}
	checked := false
	err := store.coordinate(cycle, a.OwnerDID, a.GrantSessionID, func(ctx context.Context) error {
		current, err := h.saves.store.GetSavesAuthorization(ctx, a.State)
		if err != nil {
			checked = errors.Is(err, ErrSavesAuthorizationNotFound)
			return err
		}
		if current.Phase != SavesPhaseActive || current.Generation != a.Generation || current.Origin != h.instanceOrigin() ||
			current.GrantSessionID != a.GrantSessionID || current.OwnerDID != a.OwnerDID {
			checked = true
			return ErrSavesNotAuthorized
		}
		if scheduled {
			deadline, bounded := ctx.Deadline()
			if !h.checkDue(*current) {
				checked = true
				return nil
			}
			if bounded && time.Until(deadline) < savesCheckTimeout+sessionPersistenceTimeout {
				return errCheckBudget
			}
		}
		ctx, stop := context.WithTimeout(ctx, savesCheckTimeout)
		defer stop()
		marker, err := h.saves.store.beginSavesCheck(ctx, *current)
		if err != nil {
			return err
		}
		// Only the validation path may resume unchecked credentials. Use the
		// normal guarded persistence callback, never a resource operation.
		err = runSessionOperation(ctx, app, a.OwnerDID, a.GrantSessionID, func(session *oauth.ClientSession) error {
			if current.ConsentVersion != h.saves.consentVersion || current.Purpose != SavesPurpose || !hasSavesCredentials(session.Data) ||
				!h.grantScopeSatisfied(session.Data) {
				// A successful read established ineligibility. Record loss, never
				// verification, just as for a definitive provider refusal.
				checked = true
				return ErrSavesNotAuthorized
			}
			_, err := session.RefreshTokens(ctx)
			// Signing or the persistence reserve can refuse a refresh locally.
			// Only the coordinated transport knows if we sent it.
			transport, ok := session.Client.Transport.(*sessionOperationTransport)
			checked = ok && transport.refreshDispatched
			return err
		})
		if err != nil && cycle.Err() != nil {
			return cycle.Err()
		}
		// Retry uncertain local failures at startup without provider backoff.
		if !checked {
			return err
		}
		persist, cancel := persistenceContext(ctx)
		defer cancel()
		if err != nil {
			marker = 0
		}
		recorded := h.saves.store.RecordSavesCheck(persist, a.State, marker)
		checked = checked && recorded == nil
		return errors.Join(err, recorded)
	})
	return checked, err
}

func (s *PostgresSavesAuthorizationStore) SavesGrantChecks(ctx context.Context, origin string) ([]SavesAuthorization, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM saves_grant_sessions g WHERE NOT EXISTS (
		SELECT FROM saves_authorizations a WHERE a.owner_did=g.did AND a.grant_session_id=g.session_id
		AND a.phase IN ('active','candidate'))`); err != nil {
		return nil, fmt.Errorf("remove orphaned saves grants: %w", err)
	}
	return s.activeSavesGrants(ctx, origin, false)
}

func (s *PostgresSavesAuthorizationStore) discoveryCandidates(ctx context.Context, origin string) ([]SavesAuthorization, error) {
	return s.activeSavesGrants(ctx, origin, true)
}

func (s *PostgresSavesAuthorizationStore) activeSavesGrants(ctx context.Context, origin string, undiscovered bool) ([]SavesAuthorization, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+currentGrantRows+`
		WHERE origin=$1 AND phase='active' AND `+liveSavesSession+`
		AND (NOT $2 OR NOT EXISTS (SELECT FROM saves_catalogue c WHERE c.owner_did=f.owner_did
		AND c.origin=f.origin AND c.incarnation=f.incarnation AND c.generation=f.generation))
		AND ((NOT $2 AND a.lost_at IS NULL) OR EXISTS (
			SELECT FROM saves_grant_sessions g WHERE g.did=a.owner_did AND g.session_id=a.grant_session_id))
		ORDER BY checked_at NULLS FIRST, state`, origin, undiscovered)
	if err != nil {
		return nil, fmt.Errorf("list saves checks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var records []SavesAuthorization
	for rows.Next() {
		a, err := s.scanAuthorization(rows, false)
		if err != nil {
			return nil, fmt.Errorf("read saves check: %w", err)
		}
		records = append(records, a)
	}
	return records, rows.Err()
}

// Don't rotate credentials after lapse, even if the sweep has stalled. The
// success path checks again under lock because the call may cross the deadline.
func (s *PostgresSavesAuthorizationStore) beginSavesCheck(ctx context.Context, a SavesAuthorization) (int64, error) {
	var marker int64
	err := s.db.QueryRowContext(ctx, `SELECT nextval('saves_verification_order') FROM saves_authorizations a
		WHERE state=$1 AND phase='active' AND `+liveSavesSession, a.State).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrSavesAuthorizationConflict
	}
	if err != nil {
		return 0, fmt.Errorf("begin saves verification: %w", err)
	}
	return marker, nil
}

// A zero marker records a failed check, never a new verification.
func (s *PostgresSavesAuthorizationStore) RecordSavesCheck(ctx context.Context, state string, marker int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saves check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Background grants outlive ordinary session cleanup. Lock the enrollment
	// before the authorization, without requiring a browser session fence.
	var generation int64
	err = tx.QueryRowContext(ctx, `SELECT f.generation FROM saves_enrollment_fences f
		JOIN saves_authorizations a USING (owner_did,origin,generation)
		WHERE a.state=$1 FOR SHARE OF f`, state).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSavesNotAuthorized
	}
	if err != nil {
		return fmt.Errorf("lock saves check enrollment: %w", err)
	}
	locked, err := lockSavesAuthorization(ctx, tx, state, false, false)
	if err != nil {
		return err
	}
	if locked.generation != generation || locked.phase != SavesPhaseActive {
		return ErrSavesNotAuthorized
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE saves_authorizations a SET checked_at=clock_timestamp(),
		verification=CASE WHEN $2 THEN $3 ELSE verification END,
		failed_checks=CASE WHEN $2 THEN 0 ELSE failed_checks+1 END,
		lost_at=CASE WHEN $2 THEN NULL ELSE LEAST(`+savesGrantExpiry+`,clock_timestamp()) END
		WHERE a.state=$1 AND a.phase='active' AND `+liveSavesSession+` AND (NOT $2 OR EXISTS (
		SELECT FROM saves_grant_sessions g WHERE g.did=a.owner_did AND g.session_id=a.grant_session_id))`, state, marker > 0, marker)
	if err != nil {
		return fmt.Errorf("record saves check: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return errors.Join(ErrSavesNotAuthorized, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit saves check: %w", err)
	}
	return nil
}
