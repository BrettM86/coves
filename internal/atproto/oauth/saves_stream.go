package oauth

import (
	"context"
	"database/sql"
	"errors"

	"Coves/internal/atproto/spaces"
	"Coves/internal/core/saves"
	"Coves/internal/db/postgres/savesindex"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// A private stream requires durable membership and progress in the same DB.
func (h *OAuthHandler) streamStore() *PostgresSavesAuthorizationStore {
	if h.saves == nil {
		return nil
	}
	s, _ := h.saves.store.(*PostgresSavesAuthorizationStore)
	return s
}

func (h *OAuthHandler) ApplySavesChange(ctx context.Context, archive string, w SavesGrantWork, c saves.Change) (string, error) {
	s := h.streamStore()
	if s == nil || archive == "" || c.Cursor == 0 || w.Origin != h.instanceOrigin() || c.Space != saves.SpaceURI(w.OwnerDID) || c.Writer != w.OwnerDID.String() {
		return "", ErrSavesNotAuthorized
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", ErrSavesNotAuthorized
	}
	defer func() { _ = tx.Rollback() }()
	deletion := c.Operation == "spaceDeleted" || c.Operation == "accountDeleted"
	var granted bool
	if deletion || c.Operation == "identity" || c.Operation == "inactive" || c.Operation == "active" || c.Operation == "verify" || c.Operation == "repoRemoved" || c.Operation == "recover" {
		if c.Operation == "recover" && (w.Incarnation == "" || w.Generation < 1 || c != c.RecoveryMarker()) {
			return "", ErrSavesNotAuthorized
		}
		ownerErr := lockSavesOwner(ctx, tx, w.OwnerDID.String())
		if ownerErr != nil && !errors.Is(ownerErr, ErrSavesAuthorizationConflict) {
			return "", ErrSavesNotAuthorized
		}
		var incarnation string
		var generation int64
		// The catalogue key never changes here. Allow first scheduling's FK
		// KEY SHARE while it holds the checkpoint ahead of this transaction.
		err = tx.QueryRowContext(ctx, `SELECT incarnation,generation FROM saves_catalogue JOIN saves_enrollment_fences USING(owner_did,origin,incarnation,generation) WHERE owner_did=$1 AND origin=$2 FOR NO KEY UPDATE OF saves_catalogue FOR UPDATE OF saves_enrollment_fences`, w.OwnerDID.String(), w.Origin).Scan(&incarnation, &generation)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", spaces.ErrUnavailable
		}
		fenced, lookupErr := savesindex.Fenced(ctx, tx, w)
		if lookupErr != nil {
			return "", spaces.ErrUnavailable
		}
		if fenced && (err != nil || incarnation != w.Incarnation || generation != w.Generation) {
			c = saves.Change{Cursor: c.Cursor, Space: c.Space, Writer: c.Writer, Issue: "fenced"}
			deletion = false
		} else if ownerErr != nil {
			return "", ErrSavesNotAuthorized
		} else if errors.Is(err, sql.ErrNoRows) && w.Incarnation == "" && c.Operation != "repoRemoved" && c.Operation != "spaceDeleted" {
			c.Operation = "unmanaged"
			deletion = false
		} else if err != nil || incarnation != w.Incarnation || generation != w.Generation {
			return "", ErrSavesNotAuthorized
		}
	} else if c.Issue != "fenced" {
		err = h.lockStreamGrant(ctx, tx, w)
		granted = err == nil
		if errors.Is(err, spaces.ErrUnmanaged) {
			// A disconnect may win while getSpace is in flight. Apply checks
			// the durable fence under the checkpoint lock before advancing.
			c = saves.Change{Cursor: c.Cursor, Space: c.Space, Writer: c.Writer, Issue: "fenced", Reset: c.Operation == "sync"}
		} else if errors.Is(err, saves.ErrScopeRetry) || errors.Is(err, spaces.ErrNoGrant) {
			// withLockedMember already holds this exact catalogue and enrollment.
			c = c.RecoveryMarker()
		} else if err != nil {
			return "", ErrSavesNotAuthorized
		}
	}
	if deletion || granted {
		var cursor uint64
		if err := tx.QueryRowContext(ctx, `SELECT cursor FROM saves_stream_checkpoints WHERE origin=$1 AND archive_id=$2 FOR UPDATE`, w.Origin, archive).Scan(&cursor); err != nil {
			return "", ErrSavesNotAuthorized
		}
		if cursor >= c.Cursor {
			return "", nil
		}
		if granted {
			// Recovery can still be publishing under its row lock. Wait before
			// checking cutoff. The checkpoint blocks first scheduling if absent.
			if _, err := tx.ExecContext(ctx, `SELECT FROM saves_stream_recovery WHERE `+recoveryScope+` AND archive_id=$5 FOR NO KEY UPDATE`, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation, archive); err != nil {
				return "", ErrSavesNotAuthorized
			}
			if h.saves.mode() == savesOff {
				c = c.RecoveryMarker()
			}
		}
	}
	issue, err := savesindex.Apply(ctx, tx, archive, w, c)
	if err == nil && deletion {
		err = withdrawLocked(ctx, tx, w.OwnerDID, w.Origin, w.Generation)
	}
	if err != nil || tx.Commit() != nil {
		return "", ErrSavesNotAuthorized
	}
	return issue, nil
}

func (h *OAuthHandler) pausedStreamGrant(a SavesAuthorization) bool {
	started := h.saves.started.Load()
	return started > 0 && a.verification > started && a.ConsentVersion == h.saves.consentVersion && a.Purpose == SavesPurpose && !h.usableSavesGrant(a)
}

func (h *OAuthHandler) lockStreamGrant(ctx context.Context, tx *sql.Tx, w SavesGrantWork) error {
	return h.streamStore().withLockedMember(ctx, tx, w, func(a SavesAuthorization, data *oauth.ClientSessionData) error {
		if grantWork(a) != w || !hasSavesCredentials(data) || data.AccountDID != w.OwnerDID || data.SessionID != w.GrantSessionID || !h.grantScopeSatisfied(data) {
			return ErrSavesNotAuthorized
		}
		if h.pausedStreamGrant(a) {
			return errors.Join(ErrSavesReconnect, saves.ErrScopeRetry)
		}
		if !h.usableSavesGrant(a) {
			return ErrSavesNotAuthorized
		}
		if h.saves.mode() == savesOff {
			return ErrSavesPilotOff
		}
		return nil
	})
}

func (h *OAuthHandler) SavesLifecycleWork(ctx context.Context, space string) (SavesGrantWork, error) {
	ref, err := syntax.ParseSpaceRef(space)
	s := h.streamStore()
	if err != nil || s == nil || space != saves.SpaceURI(ref.SpaceAuthority()) {
		return SavesGrantWork{}, ErrSavesNotAuthorized
	}
	w := SavesGrantWork{OwnerDID: ref.SpaceAuthority(), Origin: h.instanceOrigin()}
	// Cooldown blocks delegation, not lifecycle notifications. ApplySavesChange
	// rechecks this generation under the enrollment lock before withdrawal.
	err = s.db.QueryRowContext(ctx, `SELECT incarnation,generation FROM saves_catalogue
 JOIN saves_enrollment_fences USING(owner_did,origin,incarnation,generation)
 WHERE origin=$1 AND owner_did=$2`, w.Origin, w.OwnerDID.String()).Scan(&w.Incarnation, &w.Generation)
	if err == nil {
		return w, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return w, ErrSavesNotAuthorized
	}
	fenced, err := savesindex.Fenced(ctx, s.db, w)
	if err != nil {
		return w, ErrSavesNotAuthorized
	}
	if fenced {
		return w, saves.ErrFenced
	}
	return w, nil
}

func (h *OAuthHandler) SavesStreamCursor(ctx context.Context, archive string) (uint64, error) {
	s := h.streamStore()
	if s == nil || archive == "" {
		return 0, ErrSavesNotAuthorized
	}
	return savesindex.Cursor(ctx, s.db, h.instanceOrigin(), archive)
}

func (h *OAuthHandler) SavesStreamWork(ctx context.Context, space string) (SavesGrantWork, error) {
	return h.savesStreamWork(ctx, space, nil)
}

func (h *OAuthHandler) savesStreamWork(ctx context.Context, space string, freshImport *bool) (SavesGrantWork, error) {
	s := h.streamStore()
	ref, err := syntax.ParseSpaceRef(space)
	if s == nil || err != nil || space != saves.SpaceURI(ref.SpaceAuthority()) {
		return SavesGrantWork{}, ErrSavesNotAuthorized
	}
	w := SavesGrantWork{OwnerDID: ref.SpaceAuthority(), Origin: h.instanceOrigin()}
	members, err := s.brokerMembers(ctx, w.Origin, w.OwnerDID)
	if err != nil {
		return w, spaces.ErrUnavailable
	}
	grants, err := s.ListSavesAuthorizations(ctx, w.OwnerDID)
	if err != nil {
		return w, spaces.ErrUnavailable
	}
	// Read the durable withdrawal proof last: a disconnect may have
	// removed either membership or the grant during selection.
	fenced, err := savesindex.Fenced(ctx, s.db, w)
	if err != nil {
		return w, spaces.ErrUnavailable
	}
	if freshImport != nil {
		*freshImport = fenced
	} else if fenced {
		return w, saves.ErrFenced
	}
	if len(members) != 1 {
		return w, ErrSavesNotAuthorized
	}
	if h.saves.mode() == savesOff {
		return members[0], saves.ErrScopeRetry
	}
	for _, a := range grants {
		if a.Generation == members[0].Generation && h.usableSavesGrant(a) {
			w = members[0]
			w.GrantSessionID = a.GrantSessionID
			return w, nil
		}
	}
	// Membership authorizes a content-free delay only. Never dispatch using it.
	return members[0], errors.Join(ErrSavesReconnect, saves.ErrScopeRetry)
}
