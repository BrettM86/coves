package oauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

var errSavesGrantGone = fmt.Errorf("%w: private grant no longer current", ErrSavesNotAuthorized)

// withSessionOperation serializes operations on one saves grant across
// connections and instances, as RunSessionOperation does for ordinary
// sessions, so two refreshes never spend one rotating refresh token. It
// uses the login lock for a shared family and a separate namespace for
// historical independent grants.
func (s savesGrantStore) withSessionOperation(ctx context.Context, did syntax.DID, sessionID string, operation func(context.Context) error) error {
	return s.coordinate(ctx, did, sessionID, func(ctx context.Context) error {
		grants, err := s.handler.saves.store.ListSavesAuthorizations(ctx, did)
		if err != nil {
			return err
		}
		for _, grant := range grants {
			if grant.GrantSessionID != sessionID || !s.handler.usableSavesGrant(grant) {
				continue
			}
			if err := operation(ctx); err != nil {
				if errors.Is(err, errSavesRefreshUnavailable) || errors.Is(err, ErrSavesResourceDenied) {
					persist, cancel := persistenceContext(ctx)
					defer cancel()
					if writeErr := s.handler.saves.store.RecordSavesCheck(persist, grant.State, 0); writeErr != nil {
						return errors.Join(err, writeErr)
					}
					if errors.Is(err, ErrSavesResourceDenied) {
						return errors.Join(err, saves.ErrScopeRetry)
					}
				}
				return err
			}
			current, err := s.handler.saves.store.GetSavesAuthorization(ctx, grant.State)
			if err != nil && !errors.Is(err, ErrSavesAuthorizationNotFound) {
				return ErrSavesNotAuthorized
			}
			if err != nil || current.Generation != grant.Generation || !s.handler.usableSavesGrant(*current) {
				return errSavesGrantGone
			}
			return nil
		}
		return errSavesGrantGone
	})
}

func (s savesGrantStore) coordinate(ctx context.Context, did syntax.DID, sessionID string, operation func(context.Context) error) error {
	if coordinator, ok := s.handler.store.(sessionOperationCoordinator); ok {
		if id, shared := strings.CutPrefix(sessionID, loginGrantPrefix); shared {
			return coordinator.withSessionOperation(ctx, did, id, operation)
		}
		return coordinator.withSessionOperation(ctx, did, "saves:"+hashSavesSecret(sessionID), operation)
	}
	return operation(ctx)
}

// Hold the authorization through one resource RoundTrip, not the caller's
// callback or a token refresh. Retirement must update this same row before
// committing. Every HTTP retry reacquires it and checks the current generation.
func (s *PostgresSavesAuthorizationStore) lockDispatch(ctx context.Context, did syntax.DID, session string) (SavesAuthorization, func(), error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SavesAuthorization{}, nil, fmt.Errorf("begin saves dispatch: %w", err)
	}
	release := func() { _ = tx.Rollback() }
	a, err := s.lockActiveGrant(ctx, tx, did, session)
	if err != nil {
		release()
		if errors.Is(err, sql.ErrNoRows) {
			return SavesAuthorization{}, nil, errSavesGrantGone
		}
		return SavesAuthorization{}, nil, fmt.Errorf("lock saves dispatch: %w", err)
	}
	return a, release, nil
}

func (s *PostgresSavesAuthorizationStore) lockActiveGrant(ctx context.Context, tx *sql.Tx, did syntax.DID, session string) (SavesAuthorization, error) {
	return s.scanAuthorization(tx.QueryRowContext(ctx, `SELECT `+currentGrantRows+`
	WHERE owner_did=$1 AND grant_session_id=$2 AND phase='active'
	AND EXISTS (SELECT FROM saves_grant_sessions g WHERE g.did=a.owner_did AND g.session_id=a.grant_session_id)
	FOR SHARE OF a`, did.String(), session), false)
}
