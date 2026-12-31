package oauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/bluesky-social/indigo/atproto/syntax"

	"Coves/internal/core/saves"
)

// SavesReadGrant selects only the caller's grant. The general permission
// lookup includes historical records; dispatch joins the current fence.
func (h *OAuthHandler) SavesReadGrant(ctx context.Context, did syntax.DID, session string) (SavesGrantWork, error) {
	w, err := h.selectReadGrant(ctx, did, session)
	if !errors.Is(err, errSavesGrantGone) {
		return w, err
	}
	// A credential can disappear at lookup or dispatch. Reassess consent
	// once, without dispatching or continuing a read on a replacement.
	if err := h.savesPermission(ctx, did, session); err != nil {
		return SavesGrantWork{}, err
	}
	return SavesGrantWork{}, saves.ErrGrantReplaced
}

func (h *OAuthHandler) selectReadGrant(ctx context.Context, did syntax.DID, session string) (SavesGrantWork, error) {
	selected, lookupErr := h.lookupSavesGrant(ctx, did, session)
	paused := errors.Is(lookupErr, ErrSavesReconnect) && selected.GrantSessionID != ""
	if lookupErr != nil && !paused {
		return SavesGrantWork{}, lookupErr
	}
	a, release, err := h.saves.store.lockDispatch(ctx, did, selected.GrantSessionID)
	if err != nil {
		if errors.Is(err, ErrSavesNotAuthorized) {
			return SavesGrantWork{}, err
		}
		return SavesGrantWork{}, errors.Join(saves.ErrScopeRetry, err)
	}
	defer release()
	if a.State != selected.State || a.SessionID != session || a.OwnerDID != did || a.Origin != selected.Origin || a.incarnation == "" {
		return SavesGrantWork{}, ErrSavesNotAuthorized
	}
	// Only the dispatch lock proves that the paused credential still belongs
	// to the current enrollment. A reconnect alone can also mean grant loss.
	if paused || h.pausedStreamGrant(a) {
		return SavesGrantWork{}, &saves.GrantPause{Work: grantWork(a), Cause: ErrSavesReconnect}
	}
	if !h.usableSavesGrant(a) {
		return SavesGrantWork{}, ErrSavesReconnect
	}
	if h.saves.mode() == savesOff {
		return SavesGrantWork{}, ErrSavesPilotOff
	}
	return grantWork(a), nil
}

// Catalogue membership is independent of broker eligibility. In particular,
// cooldown must not turn an existing Space into an apparent absence.
func (h *OAuthHandler) SavesReadState(ctx context.Context, w SavesGrantWork) (bool, saves.Progress, error) {
	s := h.streamStore()
	if s == nil || w.Origin != h.instanceOrigin() {
		return false, saves.Progress{}, ErrSavesNotAuthorized
	}
	var member, cooldown bool
	err := s.db.QueryRowContext(ctx, `SELECT c.owner_did IS NOT NULL,
		EXISTS (SELECT FROM saves_broker_recovery WHERE owner_did=$1 AND origin=$2 AND retry_after>clock_timestamp())
		FROM saves_enrollment_fences f
		LEFT JOIN saves_catalogue c USING(owner_did,origin,incarnation,generation)
		WHERE owner_did=$1 AND origin=$2 AND incarnation=$3 AND generation=$4`,
		w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation).Scan(&member, &cooldown)
	if errors.Is(err, sql.ErrNoRows) {
		return false, saves.Progress{}, ErrSavesNotAuthorized
	}
	if err != nil {
		return false, saves.Progress{}, fmt.Errorf("read saves membership: %w", err)
	}
	// History denial governs the publication source, not visibility of an
	// independently verified snapshot for this exact enrollment.
	p := saves.Progress{Authorized: true, Hidden: cooldown}
	if member && !p.Hidden {
		p, err = h.SavesProgress(ctx, w)
	}
	switch h.saves.mode() {
	case savesOff:
		return false, saves.Progress{}, ErrSavesNotAuthorized
	case savesDelayed:
		p.Delayed = true
	}
	return member, p, err
}
