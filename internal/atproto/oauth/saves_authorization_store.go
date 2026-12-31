package oauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"Coves/internal/crypto/credentialcipher"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/lib/pq"
)

// PostgresSavesAuthorizationStore keeps saves authorizations, pending auth
// requests and grant sessions in private tables, encrypting credentials with
// the dedicated saves cipher. It checks the bound ordinary session during
// transitions and removes it only as part of explicit logout.
//
// A store without a cipher still withdraws and cleans up, which needs only
// metadata; anything that seals or opens a credential fails.
//
// After erasure and start/logout advisory locks, take the owner's enrollment
// fence, the session fence, authorization rows, grant sessions, then the
// ordinary session.
type PostgresSavesAuthorizationStore struct {
	db     *sql.DB
	cipher *credentialcipher.Cipher
}

func NewPostgresSavesAuthorizationStore(db *sql.DB, cipher *credentialcipher.Cipher) *PostgresSavesAuthorizationStore {
	return &PostgresSavesAuthorizationStore{db: db, cipher: cipher}
}

var errSavesCipherUnavailable = errors.New("saves credential key not configured")

// savesTransitions lists the phase changes UpdateSavesAuthorization accepts.
// A claimed callback becomes a candidate only through StageSavesCandidate.
var savesTransitions = map[SavesPhase][]SavesPhase{
	SavesPhasePending:    {SavesPhaseExchanging, SavesPhaseRetired},
	SavesPhaseExchanging: {SavesPhaseRetired},
	SavesPhaseCandidate:  {SavesPhaseActive, SavesPhaseRetired},
	SavesPhaseActive:     {SavesPhaseRetired},
}

// Each sealed value is bound to its row, so a ciphertext copied to another
// row does not open.
func savesRequestContext(state string) string { return "saves_auth_requests.sealed_request:" + state }

func savesSessionContext(did syntax.DID, sessionID string) string {
	return "saves_grant_sessions.sealed_session:" + did.String() + ":" + sessionID
}

func savesSubjectContext(state string) string { return "saves_authorizations.sealed_subject:" + state }

func (s *PostgresSavesAuthorizationStore) seal(value any, context string) ([]byte, error) {
	if s.cipher == nil {
		return nil, errSavesCipherUnavailable
	}
	plaintext, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return s.cipher.Encrypt(string(plaintext), context)
}

func (s *PostgresSavesAuthorizationStore) open(sealed []byte, context string, value any) error {
	if s.cipher == nil {
		return errSavesCipherUnavailable
	}
	plaintext, err := s.cipher.Decrypt(sealed, context)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(plaintext), value)
}

func (s *PostgresSavesAuthorizationStore) GetSession(ctx context.Context, did syntax.DID, sessionID string) (*oauth.ClientSessionData, error) {
	var sealed []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT sealed_session FROM saves_grant_sessions WHERE did = $1 AND session_id = $2`,
		did.String(), sessionID).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("saves grant session: %w", ErrSessionNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get saves grant session: %w", err)
	}
	if id, shared := strings.CutPrefix(sessionID, loginGrantPrefix); shared {
		data, err := s.readLogin(ctx, s.db, did, id, false)
		if err != nil {
			return nil, err
		}
		data.SessionID = sessionID
		return data, nil
	}
	var session oauth.ClientSessionData
	if err := s.open(sealed, savesSessionContext(did, sessionID), &session); err != nil {
		return nil, fmt.Errorf("open saves grant session: %w", err)
	}
	if session.AccountDID != did || session.SessionID != sessionID {
		return nil, fmt.Errorf("open saves grant session: %w", credentialcipher.ErrInvalidCiphertext)
	}
	return &session, nil
}

// SaveSession replaces a stored grant session, as on token refresh. It only
// updates: the grant must still be stored and held by a candidate or active
// authorization. Otherwise, as after logout, disconnect or account erasure,
// it returns ErrSavesNotAuthorized and writes nothing, so a late refresh
// cannot bring the grant back. A callback's grant is stored by
// StageSavesCandidate instead.
func (s *PostgresSavesAuthorizationStore) SaveSession(ctx context.Context, session oauth.ClientSessionData) error {
	if !hasSavesCredentials(&session) {
		return ErrSavesNotAuthorized
	}
	sealed, err := s.seal(session, savesSessionContext(session.AccountDID, session.SessionID))
	if err != nil {
		return fmt.Errorf("seal saves grant session: %w", err)
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE saves_grant_sessions SET sealed_session = $3, updated_at = NOW()
		WHERE did = $1 AND session_id = $2 AND EXISTS (
			SELECT 1 FROM saves_authorizations
			WHERE owner_did = $1 AND grant_session_id = $2 AND phase IN ('candidate', 'active'))`,
		session.AccountDID.String(), session.SessionID, sealed)
	if err != nil {
		return fmt.Errorf("save saves grant session: %w", err)
	}
	written, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("save saves grant session: %w", err)
	}
	if written == 0 {
		return errSavesGrantGone
	}
	return nil
}

// DeleteSession removes a grant session; removing an absent one succeeds.
func (s *PostgresSavesAuthorizationStore) DeleteSession(ctx context.Context, did syntax.DID, sessionID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saves grant loss: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Match retirement's authorization-before-credential lock order.
	if _, err := tx.ExecContext(ctx,
		`UPDATE saves_authorizations SET lost_at=LEAST(`+savesGrantExpiry+`,clock_timestamp()),
			failed_checks=failed_checks+1, checked_at=clock_timestamp()
			WHERE phase='active' AND owner_did=$1 AND grant_session_id=$2`, did.String(), sessionID); err != nil {
		return fmt.Errorf("record saves grant loss: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM saves_grant_sessions WHERE did = $1 AND session_id = $2`, did.String(), sessionID); err != nil {
		return fmt.Errorf("delete saves grant session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit saves grant loss: %w", err)
	}
	return nil
}

func (s *PostgresSavesAuthorizationStore) GetAuthRequestInfo(ctx context.Context, state string) (*oauth.AuthRequestData, error) {
	var sealed []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT sealed_request FROM saves_auth_requests WHERE state = $1`, state).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("saves auth request: %w", ErrAuthRequestNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get saves auth request: %w", err)
	}
	var info oauth.AuthRequestData
	if err := s.open(sealed, savesRequestContext(state), &info); err != nil {
		return nil, fmt.Errorf("open saves auth request: %w", err)
	}
	if info.State != state {
		return nil, fmt.Errorf("open saves auth request: %w", credentialcipher.ErrInvalidCiphertext)
	}
	return &info, nil
}

// SaveAuthRequestInfo implements Indigo's standalone request write.
func (s *PostgresSavesAuthorizationStore) SaveAuthRequestInfo(ctx context.Context, info oauth.AuthRequestData) error {
	if info.AccountDID == nil {
		return ErrSavesAuthorizationConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saves request: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSavesOwner(ctx, tx, info.AccountDID.String()); err != nil {
		return err
	}
	if err := s.insertRequest(ctx, tx, info); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit saves request: %w", err)
	}
	return nil
}

func (s *PostgresSavesAuthorizationStore) insertRequest(ctx context.Context, tx *sql.Tx, info oauth.AuthRequestData) error {
	sealed, err := s.seal(info, savesRequestContext(info.State))
	if err != nil {
		return fmt.Errorf("seal saves auth request: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO saves_auth_requests (state, did, sealed_request) VALUES ($1, $2, $3)`, info.State, info.AccountDID.String(), sealed); err != nil {
		return fmt.Errorf("save saves auth request: %w", err)
	}
	return nil
}

// DeleteAuthRequestInfo removes a pending request; removing an absent one
// succeeds, since the callback consumes it before retirement cleans up.
func (s *PostgresSavesAuthorizationStore) DeleteAuthRequestInfo(ctx context.Context, state string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM saves_auth_requests WHERE state = $1`, state); err != nil {
		return fmt.Errorf("delete saves auth request: %w", err)
	}
	return nil
}

// Match postgres.ErasureLockKeySQL. Take this before inserting metadata so
// DeleteUser either sweeps the insertion or removes the session first.
const savesErasureLock = `SELECT pg_advisory_xact_lock_shared(hashtext('erasure:' || $1))`

func lockSavesOwner(ctx context.Context, tx *sql.Tx, owner string) error {
	if _, err := tx.ExecContext(ctx, savesErasureLock, owner); err != nil {
		return fmt.Errorf("lock saves owner against erasure: %w", err)
	}
	// A separate READ COMMITTED statement sees erasure that finished while waiting.
	var erased bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM deleted_accounts WHERE did=$1)`, owner).Scan(&erased); err != nil {
		return fmt.Errorf("check saves owner erasure: %w", err)
	}
	if erased {
		return ErrSavesAuthorizationConflict
	}
	return nil
}

// Logout spans origins and must serialize with first starts even before a
// session fence exists. Use a separate key space from OAuth coordination.
func lockSavesStart(ctx context.Context, tx *sql.Tx, owner, sessionID string) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('saves-start:' || $1), hashtext($2))`, owner, sessionID); err != nil {
		return fmt.Errorf("lock saves start against logout: %w", err)
	}
	return nil
}

// lockSavesFence locks the owner's enrollment fence and the session fence,
// the session fence exclusively when exclusive is set, and returns them.
func lockSavesFence(ctx context.Context, tx *sql.Tx, owner, origin, sessionID string, exclusive bool) (SavesFence, error) {
	var fence SavesFence
	err := tx.QueryRowContext(ctx, `
		SELECT generation FROM saves_enrollment_fences WHERE owner_did = $1 AND origin = $2 FOR SHARE`,
		owner, origin).Scan(&fence.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return SavesFence{}, fmt.Errorf("%w: no enrollment fence", ErrSavesAuthorizationConflict)
	}
	if err != nil {
		return SavesFence{}, fmt.Errorf("lock saves enrollment fence: %w", err)
	}
	query := `SELECT epoch FROM saves_session_fences WHERE owner_did = $1 AND origin = $2 AND session_id = $3 FOR SHARE`
	if exclusive {
		query = `SELECT epoch FROM saves_session_fences WHERE owner_did = $1 AND origin = $2 AND session_id = $3 FOR UPDATE`
	}
	err = tx.QueryRowContext(ctx, query, owner, origin, sessionID).Scan(&fence.SessionEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return SavesFence{}, fmt.Errorf("%w: no session fence", ErrSavesAuthorizationConflict)
	}
	if err != nil {
		return SavesFence{}, fmt.Errorf("lock saves session fence: %w", err)
	}
	return fence, nil
}

func checkSavesFence(generation, epoch int64, fence SavesFence) error {
	if generation != fence.Generation {
		return fmt.Errorf("%w: owner disconnected since the start", ErrSavesAuthorizationConflict)
	}
	if epoch != fence.SessionEpoch {
		return fmt.Errorf("%w: session canceled or ended since the start", ErrSavesAuthorizationConflict)
	}
	return nil
}

func (s *PostgresSavesAuthorizationStore) SaveSavesStart(ctx context.Context, authorization SavesAuthorization, request oauth.AuthRequestData) error {
	if authorization.Phase != SavesPhasePending || request.State != authorization.State || request.AccountDID == nil || *request.AccountDID != authorization.OwnerDID {
		return ErrSavesAuthorizationConflict
	}
	return s.saveAuthorization(ctx, authorization, &request)
}

// SaveSavesAuthorization records a new pending or candidate authorization.
// A record becomes active only through UpdateSavesAuthorization. The record's
// generation and session epoch must still be the fence's and its ordinary
// session still signed in; otherwise, or for a repeated state, it returns
// ErrSavesAuthorizationConflict, writing nothing.
func (s *PostgresSavesAuthorizationStore) SaveSavesAuthorization(ctx context.Context, authorization SavesAuthorization) error {
	return s.saveAuthorization(ctx, authorization, nil)
}

func (s *PostgresSavesAuthorizationStore) saveAuthorization(ctx context.Context, authorization SavesAuthorization, request *oauth.AuthRequestData) error {
	if authorization.Phase != SavesPhasePending && authorization.Phase != SavesPhaseCandidate {
		return fmt.Errorf("save saves authorization: cannot create in phase %q", authorization.Phase)
	}
	subject, err := s.sealSubject(authorization)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saves authorization save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	owner := authorization.OwnerDID.String()
	if err := lockSavesOwner(ctx, tx, owner); err != nil {
		return err
	}
	if err := lockSavesStart(ctx, tx, owner, authorization.SessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO saves_enrollment_fences (owner_did, origin) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		owner, authorization.Origin); err != nil {
		return fmt.Errorf("create saves enrollment fence: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO saves_session_fences (owner_did, origin, session_id) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		owner, authorization.Origin, authorization.SessionID); err != nil {
		return fmt.Errorf("create saves session fence: %w", err)
	}
	fence, err := lockSavesFence(ctx, tx, owner, authorization.Origin, authorization.SessionID, false)
	if err != nil {
		return err
	}
	if err := checkSavesFence(authorization.Generation, authorization.SessionEpoch, fence); err != nil {
		return err
	}
	if authorization.incarnation != "" {
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT incarnation FROM saves_enrollment_fences WHERE owner_did=$1 AND origin=$2`, owner, authorization.Origin).Scan(&current); err != nil {
			return fmt.Errorf("check saves incarnation: %w", err)
		}
		if current != authorization.incarnation {
			return ErrSavesAuthorizationConflict
		}
	}
	if err := lockOrdinarySession(ctx, tx, owner, authorization.SessionID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO saves_authorizations (
			state, phase, owner_did, session_id, origin, purpose, consent_version, generation, session_epoch,
			action, sealed_subject, client_binding, redemption_hash, grant_session_id, consented_at, expires_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
		authorization.State, authorization.Phase, owner, authorization.SessionID,
		authorization.Origin, authorization.Purpose, authorization.ConsentVersion, authorization.Generation,
		authorization.SessionEpoch, authorization.Action, subject, authorization.ClientBinding,
		authorization.RedemptionHash, authorization.GrantSessionID, authorization.ConsentedAt, authorization.ExpiresAt)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		return ErrSavesAuthorizationConflict
	}
	if err != nil {
		return fmt.Errorf("save saves authorization: %w", err)
	}
	if authorization.GrantSessionID == loginGrantPrefix+authorization.SessionID {
		// The grant references the ordinary login's single sealed family.
		// Withdrawal deletes this reference, never the login itself.
		var consumed string
		if err := tx.QueryRowContext(ctx, `UPDATE saves_login_sessions SET sealed_offer=NULL
			WHERE did=$1 AND session_id=$2 AND sealed_offer IS NOT NULL RETURNING session_id`, owner, authorization.SessionID).Scan(&consumed); err != nil {
			return fmt.Errorf("consume login offer: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO saves_grant_sessions(did,session_id,sealed_session) VALUES($1,$2,$3)`, owner, authorization.GrantSessionID, []byte(loginReference)); err != nil {
			return fmt.Errorf("link login grant: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE saves_authorizations SET checked_at=clock_timestamp(),verification=$2 WHERE state=$1`, authorization.State, authorization.verification); err != nil {
			return fmt.Errorf("verify login grant: %w", err)
		}
	}
	if request != nil {
		if err := s.insertRequest(ctx, tx, *request); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit saves authorization save: %w", err)
	}
	return nil
}

func (s *PostgresSavesAuthorizationStore) sealSubject(authorization SavesAuthorization) ([]byte, error) {
	if authorization.Subject == "" {
		return nil, nil
	}
	if s.cipher == nil {
		return nil, fmt.Errorf("seal saves subject: %w", errSavesCipherUnavailable)
	}
	sealed, err := s.cipher.Encrypt(authorization.Subject, savesSubjectContext(authorization.State))
	if err != nil {
		return nil, fmt.Errorf("seal saves subject: %w", err)
	}
	return sealed, nil
}

// Custody can outlast a shortened or terminated login. A shared grant needs
// both the recorded authorization and the live ordinary session for access.
const liveSavesSession = `a.expires_at>clock_timestamp() AND (a.grant_session_id NOT LIKE '` + loginGrantPrefix + `%' OR EXISTS (
	SELECT FROM oauth_sessions o WHERE o.did=a.owner_did AND o.session_id=a.session_id AND o.expires_at>clock_timestamp()))`

const savesAuthorizationColumns = `state, phase, owner_did, session_id, origin, purpose, consent_version, generation,
	session_epoch, action, sealed_subject, client_binding, redemption_hash, grant_session_id, consented_at, expires_at,
	COALESCE(checked_at, '0001-01-01 UTC'::timestamptz), failed_checks, verification,
	phase='active' AND (` + liveSavesSession + `) IS NOT TRUE,
	phase='retired' AND lost_at IS NOT NULL AND EXISTS (SELECT FROM saves_enrollment_fences f
		WHERE f.owner_did=a.owner_did AND f.origin=a.origin AND f.generation=a.generation),
	CASE WHEN checked_at IS NULL THEN '0001-01-01 UTC'::timestamptz ELSE clock_timestamp() END`

// Incarnation belongs to the current fence, not the stored authorization.
// Only grant operations that join the fence receive that evidence.
const currentGrantRows = savesAuthorizationColumns + `, f.incarnation FROM saves_authorizations a
	JOIN saves_enrollment_fences f USING (owner_did,origin,generation)`

const storedAuthorizationRows = savesAuthorizationColumns + `, '' FROM saves_authorizations a`

type savesRowScanner interface{ Scan(dest ...any) error }

// scanAuthorization reads one record, opening its subject only when
// openSubject is set.
func (s *PostgresSavesAuthorizationStore) scanAuthorization(row savesRowScanner, openSubject bool) (SavesAuthorization, error) {
	var a SavesAuthorization
	var owner string
	var subject []byte
	if err := row.Scan(&a.State, &a.Phase, &owner, &a.SessionID, &a.Origin, &a.Purpose, &a.ConsentVersion,
		&a.Generation, &a.SessionEpoch, &a.Action, &subject, &a.ClientBinding, &a.RedemptionHash, &a.GrantSessionID,
		&a.ConsentedAt, &a.ExpiresAt, &a.CheckedAt, &a.FailedChecks, &a.verification, &a.sessionExpired, &a.currentLoss, &a.observedAt, &a.incarnation); err != nil {
		return SavesAuthorization{}, err
	}
	did, err := syntax.ParseDID(owner)
	if err != nil {
		return SavesAuthorization{}, fmt.Errorf("parse saves owner: %w", err)
	}
	a.OwnerDID = did
	if subject != nil && openSubject {
		if s.cipher == nil {
			return SavesAuthorization{}, fmt.Errorf("open saves subject: %w", errSavesCipherUnavailable)
		}
		if a.Subject, err = s.cipher.Decrypt(subject, savesSubjectContext(a.State)); err != nil {
			return SavesAuthorization{}, fmt.Errorf("open saves subject: %w", err)
		}
	}
	return a, nil
}

func (s *PostgresSavesAuthorizationStore) GetSavesAuthorization(ctx context.Context, state string) (*SavesAuthorization, error) {
	a, err := s.scanAuthorization(s.db.QueryRowContext(ctx,
		`SELECT `+storedAuthorizationRows+` WHERE state = $1`, state), true)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSavesAuthorizationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get saves authorization: %w", err)
	}
	return &a, nil
}

// UpdateSavesAuthorization moves the record for authorization.State from one
// phase to the next in a single transaction, changing only the phase, the
// subject, the redemption hash and the grant session reference; the start
// binding (owner, session, origin, purpose, consent version, generation,
// epoch and consent time) is fixed at creation. The client binding and action
// are cleared once the record is active or retired.
//
// It returns ErrSavesAuthorizationNotFound for an unknown state and
// ErrSavesAuthorizationConflict when the stored phase is no longer from. A
// claim (to exchanging) or activation is also a conflict when the
// authorization has expired, its fence has moved or its ordinary session has
// ended; an activation also when its grant session is not stored. Nothing
// changes in that case. Activation holds the session fence exclusively and
// retires the session's earlier active grant on this origin in the same
// transaction, so one session never holds two. A move to retired clears the
// record's private action data and deletes its pending request and grant
// session in the same transaction.
func (s *PostgresSavesAuthorizationStore) UpdateSavesAuthorization(ctx context.Context, from SavesPhase, authorization SavesAuthorization, allowActivation func() bool) error {
	to := authorization.Phase
	if !slices.Contains(savesTransitions[from], to) {
		return fmt.Errorf("update saves authorization: transition %q to %q not allowed", from, to)
	}
	var subject []byte
	if to != SavesPhaseRetired {
		var err error
		if subject, err = s.sealSubject(authorization); err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saves authorization update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := lockSavesAuthorization(ctx, tx, authorization.State, to != SavesPhaseRetired, to == SavesPhaseActive)
	if err != nil {
		return err
	}
	if locked.phase != from {
		return ErrSavesAuthorizationConflict
	}
	switch to {
	case SavesPhaseRetired:
		if _, err := retireSavesRows(ctx, tx, `state = $1`, authorization.State); err != nil {
			return err
		}
	case SavesPhaseExchanging, SavesPhaseActive:
		if err := checkSavesFence(locked.generation, locked.epoch, locked.fence); err != nil {
			return err
		}
		if to == SavesPhaseActive {
			if err := lockSavesGrantSession(ctx, tx, locked.owner, authorization.GrantSessionID); err != nil {
				return err
			}
			if _, err := retireSavesRows(ctx, tx, `owner_did = $1 AND origin = $2 AND session_id = $3 AND phase = 'active' AND state <> $4`,
				locked.owner, locked.origin, locked.sessionID, authorization.State); err != nil {
				return err
			}
		}
		if err := lockOrdinarySession(ctx, tx, locked.owner, locked.sessionID, locked.expiresAt); err != nil {
			return err
		}
		if to == SavesPhaseActive {
			if err := checkSavesLapse(ctx, tx, locked.owner, locked.origin, locked.generation); err != nil {
				return err
			}
		}
		// A combined login trades its one-time redemption deadline for the
		// ordinary session's expiry. Independent grants retain their own expiry.
		// An exchange retained across restart is not a recovery. Inherit the
		// last loss until revalidated, or start the first interval at activation.
		if _, err := tx.ExecContext(ctx, `
			UPDATE saves_authorizations a
			SET phase = $2, sealed_subject = $3, redemption_hash = $4, grant_session_id = $5,
				expires_at = CASE WHEN $2 = 'active' AND $5 LIKE '`+loginGrantPrefix+`%' THEN (SELECT o.expires_at FROM oauth_sessions o
					WHERE o.did=a.owner_did AND o.session_id=a.session_id) ELSE a.expires_at END,
				verification = CASE WHEN $6 THEN 0 ELSE verification END,
				lost_at = CASE WHEN $6 THEN LEAST(clock_timestamp(), (
					SELECT max(`+savesGrantExpiry+`) FROM saves_authorizations p
					WHERE p.owner_did=a.owner_did AND p.origin=a.origin AND p.generation=a.generation
					AND (p.phase='active' OR p.lost_at IS NOT NULL))) END,
				action = CASE WHEN $2 = 'active' THEN '' ELSE action END,
				client_binding = CASE WHEN $2 = 'active' THEN '' ELSE client_binding END, updated_at = NOW()
			WHERE state = $1`,
			authorization.State, to, subject, authorization.RedemptionHash, authorization.GrantSessionID,
			to == SavesPhaseActive && authorization.verification == 0); err != nil {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && pqErr.Code == "23505" {
				return fmt.Errorf("%w: session already holds an active grant", ErrSavesAuthorizationConflict)
			}
			return fmt.Errorf("update saves authorization: %w", err)
		}
	}
	if to == SavesPhaseActive && (allowActivation == nil || !allowActivation()) {
		return ErrSavesAuthorizationConflict
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit saves authorization update: %w", err)
	}
	return nil
}

// StageSavesCandidate turns a claimed (exchanging) authorization into a
// candidate and stores the grant its callback obtained, in one transaction:
// either both are stored or neither is. It writes the candidate's phase,
// subject, redemption hash, grant session reference and its own redemption
// deadline. It returns ErrSavesAuthorizationNotFound for an unknown state and
// ErrSavesAuthorizationConflict, writing nothing, when the authorization is
// no longer exchanging, has expired, its fence has moved, its ordinary session
// has ended or the grant is already stored.
func (s *PostgresSavesAuthorizationStore) StageSavesCandidate(ctx context.Context, candidate SavesAuthorization, grant oauth.ClientSessionData) error {
	if !hasSavesCredentials(&grant) {
		return ErrSavesNotAuthorized
	}
	if candidate.Phase != SavesPhaseCandidate || grant.AccountDID != candidate.OwnerDID || grant.SessionID == "" ||
		grant.SessionID != candidate.GrantSessionID {
		return fmt.Errorf("stage saves candidate: grant does not belong to the candidate")
	}
	sealedGrant, err := s.seal(grant, savesSessionContext(grant.AccountDID, grant.SessionID))
	if err != nil {
		return fmt.Errorf("seal saves grant session: %w", err)
	}
	subject, err := s.sealSubject(candidate)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saves candidate stage: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	locked, err := lockSavesAuthorization(ctx, tx, candidate.State, true, false)
	if err != nil {
		return err
	}
	if locked.phase != SavesPhaseExchanging {
		return ErrSavesAuthorizationConflict
	}
	if err := checkSavesFence(locked.generation, locked.epoch, locked.fence); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO saves_grant_sessions (did, session_id, sealed_session) VALUES ($1, $2, $3)
		ON CONFLICT (did, session_id) DO NOTHING`, locked.owner, grant.SessionID, sealedGrant)
	if err != nil {
		return fmt.Errorf("store saves grant session: %w", err)
	}
	if written, err := result.RowsAffected(); err != nil || written == 0 {
		return errors.Join(fmt.Errorf("%w: grant session already stored", ErrSavesAuthorizationConflict), err)
	}
	if err := lockOrdinarySession(ctx, tx, locked.owner, locked.sessionID, locked.expiresAt, candidate.ExpiresAt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE saves_authorizations
		SET phase = 'candidate', sealed_subject = $2, redemption_hash = $3, grant_session_id = $4, expires_at = $5,
			checked_at = clock_timestamp(), verification = $6, updated_at = NOW()
		WHERE state = $1`,
		candidate.State, subject, candidate.RedemptionHash, candidate.GrantSessionID, candidate.ExpiresAt, candidate.verification); err != nil {
		return fmt.Errorf("stage saves candidate: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM saves_auth_requests WHERE state = $1`, candidate.State); err != nil {
		return fmt.Errorf("delete staged saves auth request: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit saves candidate stage: %w", err)
	}
	return nil
}

// lockedSavesAuthorization is an authorization row read under its lock.
type lockedSavesAuthorization struct {
	phase                    SavesPhase
	owner, origin, sessionID string
	generation, epoch        int64
	expiresAt                time.Time
	fence                    SavesFence
}

// lockSavesAuthorization locks one record, first locking its fences when
// fenced is set (the session fence exclusively when exclusive is set), so the
// lock order matches withdrawal's.
func lockSavesAuthorization(ctx context.Context, tx *sql.Tx, state string, fenced, exclusive bool) (lockedSavesAuthorization, error) {
	var locked lockedSavesAuthorization
	if fenced {
		// The owner, origin and session are fixed at creation, so they can be
		// read before the row is locked to find the fences to lock first.
		err := tx.QueryRowContext(ctx, `SELECT owner_did, origin, session_id FROM saves_authorizations WHERE state = $1`,
			state).Scan(&locked.owner, &locked.origin, &locked.sessionID)
		if errors.Is(err, sql.ErrNoRows) {
			return locked, ErrSavesAuthorizationNotFound
		}
		if err != nil {
			return locked, fmt.Errorf("read saves authorization: %w", err)
		}
		if locked.fence, err = lockSavesFence(ctx, tx, locked.owner, locked.origin, locked.sessionID, exclusive); err != nil {
			return locked, err
		}
	}
	err := tx.QueryRowContext(ctx, `
		SELECT phase, owner_did, origin, session_id, generation, session_epoch, expires_at
		FROM saves_authorizations WHERE state = $1 FOR UPDATE`, state).Scan(
		&locked.phase, &locked.owner, &locked.origin, &locked.sessionID, &locked.generation, &locked.epoch, &locked.expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return locked, ErrSavesAuthorizationNotFound
	}
	if err != nil {
		return locked, fmt.Errorf("lock saves authorization: %w", err)
	}
	return locked, nil
}

// lockSavesGrantSession confirms, under a share lock, that the grant session
// is stored.
func lockSavesGrantSession(ctx context.Context, tx *sql.Tx, owner, grantSessionID string) error {
	if grantSessionID == "" {
		return fmt.Errorf("%w: no grant session", ErrSavesAuthorizationConflict)
	}
	var found int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM saves_grant_sessions WHERE did = $1 AND session_id = $2 FOR SHARE`,
		owner, grantSessionID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: grant session not stored", ErrSavesAuthorizationConflict)
	}
	if err != nil {
		return fmt.Errorf("lock saves grant session: %w", err)
	}
	return nil
}

// lockOrdinarySession confirms, under a share lock, that the bound ordinary
// session is still signed in, so a concurrent logout waits for the
// transaction rather than slipping under it.
func lockOrdinarySession(ctx context.Context, tx *sql.Tx, owner, sessionID string, deadlines ...time.Time) error {
	var expiresAt, now time.Time
	err := tx.QueryRowContext(ctx, `
		SELECT expires_at FROM oauth_sessions WHERE did = $1 AND session_id = $2 FOR SHARE`,
		owner, sessionID).Scan(&expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: ordinary session ended", ErrSavesAuthorizationConflict)
	}
	if err != nil {
		return fmt.Errorf("lock ordinary session: %w", err)
	}
	// NOW() is transaction start; even a WHERE predicate can be evaluated
	// before a lock wait. Sample the database clock after the last lock.
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return fmt.Errorf("check saves deadlines: %w", err)
	}
	for _, deadline := range append(deadlines, expiresAt) {
		if !deadline.After(now) {
			return fmt.Errorf("%w: session or authorization expired", ErrSavesAuthorizationConflict)
		}
	}
	return nil
}

// retireSavesRows retires every unretired record matching condition by
// metadata alone, never opening a sealed value: it clears the subject,
// client binding and redemption, and deletes the records' pending requests
// and grant sessions, all in one statement. It returns how many it retired.
func retireSavesRows(ctx context.Context, tx *sql.Tx, condition string, args ...any) (int64, error) {
	var retired int64
	err := tx.QueryRowContext(ctx, `
		WITH retired AS (
			UPDATE saves_authorizations
			SET phase = 'retired', action = '', sealed_subject = NULL, client_binding = '', redemption_hash = '', updated_at = NOW(),
				lost_at = CASE WHEN phase='active' THEN LEAST(`+savesGrantExpiry+`,clock_timestamp()) END
			WHERE phase <> 'retired' AND (`+condition+`)
			RETURNING state, owner_did, grant_session_id
		), requests AS (
			DELETE FROM saves_auth_requests WHERE state IN (SELECT state FROM retired)
		), grants AS (
			DELETE FROM saves_grant_sessions g USING retired r
			WHERE g.did = r.owner_did AND (g.session_id = r.state OR g.session_id = r.grant_session_id)
		)
		SELECT count(*) FROM retired`, args...).Scan(&retired)
	if err != nil {
		return 0, fmt.Errorf("retire saves authorizations: %w", err)
	}
	return retired, nil
}

// LogoutSession retires every authorization for this session on every origin
// and removes the ordinary session in the same commit, even if corrupt.
func (s *PostgresSavesAuthorizationStore) LogoutSession(ctx context.Context, owner syntax.DID, sessionID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saves withdrawal: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Logout only removes data, including sessions awaiting reinstatement.
	if _, err := tx.ExecContext(ctx, savesErasureLock, owner.String()); err != nil {
		return fmt.Errorf("lock logout against erasure: %w", err)
	}
	if err := lockSavesStart(ctx, tx, owner.String(), sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE saves_session_fences SET epoch = epoch + 1 WHERE owner_did = $1 AND session_id = $2`, owner.String(), sessionID); err != nil {
		return fmt.Errorf("advance saves fence: %w", err)
	}
	if _, err := retireSavesRows(ctx, tx, `owner_did = $1 AND session_id = $2`, owner.String(), sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_sessions WHERE did = $1 AND session_id = $2`, owner.String(), sessionID); err != nil {
		return fmt.Errorf("delete ordinary session at logout: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit saves withdrawal: %w", err)
	}
	return nil
}

// CleanupExpiredSavesAuthorizations retires unfinished authorizations past
// their deadline, removing their pending requests and grants, deletes pending
// requests older than abandonAfter that no live start holds, and drops the
// session fences of ordinary sessions that no longer exist. Active grants and
// enrollment generations are untouched: ordinary expiry is not a withdrawal.
// It returns how many rows it removed or retired.
func (s *PostgresSavesAuthorizationStore) CleanupExpiredSavesAuthorizations(ctx context.Context, abandonAfter time.Duration) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin saves cleanup: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	retired, err := retireSavesRows(ctx, tx, `phase IN ('pending', 'exchanging', 'candidate') AND expires_at <= NOW()`)
	if err != nil {
		return 0, err
	}
	// A combined login interrupted before its first activation has no
	// custody deadline to trigger erasure. Lock its initial fence, then
	// recheck in a new snapshot in case another login just finished.
	var abandoned pq.StringArray
	if err := tx.QueryRowContext(ctx, `SELECT ARRAY(SELECT f.incarnation FROM saves_enrollment_fences f
		WHERE f.generation=1 AND EXISTS (SELECT FROM saves_authorizations a
		WHERE a.owner_did=f.owner_did AND a.origin=f.origin AND a.phase='retired' AND a.lost_at IS NULL
		AND a.grant_session_id=$1||a.session_id AND a.expires_at<=now()) FOR UPDATE SKIP LOCKED)`, loginGrantPrefix).Scan(&abandoned); err != nil {
		return 0, fmt.Errorf("lock abandoned saves enrollments: %w", err)
	}
	if len(abandoned) != 0 {
		if _, err := tx.ExecContext(ctx, `WITH removed AS (
			DELETE FROM saves_enrollment_fences f WHERE incarnation=ANY($1::uuid[]) AND generation=1
			AND NOT EXISTS (SELECT FROM saves_authorizations a WHERE a.owner_did=f.owner_did AND a.origin=f.origin
			AND (a.phase<>'retired' OR a.lost_at IS NOT NULL OR a.expires_at>now() OR a.grant_session_id<>$2||a.session_id))
			RETURNING owner_did,origin
		), discarded AS (
			DELETE FROM saves_authorizations a USING removed r WHERE a.owner_did=r.owner_did AND a.origin=r.origin
			RETURNING a.owner_did,a.origin,a.session_id
		) DELETE FROM saves_session_fences f USING discarded d
		WHERE (f.owner_did,f.origin,f.session_id)=(d.owner_did,d.origin,d.session_id)`, abandoned, loginGrantPrefix); err != nil {
			return 0, fmt.Errorf("clear abandoned saves enrollments: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit saves cleanup: %w", err)
	}
	// Keep recovery pending for a returning enrollment, even after retry.
	// Otherwise discard the owner marker after cooldown; a future enrollment
	// must always import from scratch, even without a marker.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM saves_broker_recovery r
		WHERE retry_after<=clock_timestamp() AND NOT EXISTS (
		SELECT FROM saves_enrollment_fences f JOIN saves_authorizations a USING(owner_did,origin,generation)
		WHERE f.owner_did=r.owner_did AND f.origin=r.origin AND (a.phase='active' OR a.lost_at IS NOT NULL))`); err != nil {
		return retired, fmt.Errorf("expire disconnected broker markers: %w", err)
	}
	requests, err := s.db.ExecContext(ctx, `
		DELETE FROM saves_auth_requests r
		WHERE r.created_at < NOW() - make_interval(secs => $1)
		AND NOT EXISTS (SELECT 1 FROM saves_authorizations a WHERE a.state = r.state AND a.phase IN ('pending', 'exchanging'))`,
		abandonAfter.Seconds())
	if err != nil {
		return retired, fmt.Errorf("delete abandoned saves auth requests: %w", err)
	}
	fences, err := s.db.ExecContext(ctx, `
		DELETE FROM saves_session_fences f
		WHERE NOT EXISTS (SELECT 1 FROM oauth_sessions o WHERE o.did = f.owner_did AND o.session_id = f.session_id)`)
	if err != nil {
		return retired, fmt.Errorf("delete ended saves session fences: %w", err)
	}
	removedRequests, err := requests.RowsAffected()
	if err != nil {
		return retired, fmt.Errorf("delete abandoned saves auth requests: %w", err)
	}
	removedFences, err := fences.RowsAffected()
	if err != nil {
		return retired + removedRequests, fmt.Errorf("delete ended saves session fences: %w", err)
	}
	return retired + removedRequests + removedFences, nil
}

// ListSavesAuthorizations returns every authorization the owner has started
// on this instance, in any phase, oldest first, without their subjects, so
// one unreadable subject cannot hide the others. GetSavesAuthorization opens
// a record's subject.
func (s *PostgresSavesAuthorizationStore) ListSavesAuthorizations(ctx context.Context, owner syntax.DID) ([]SavesAuthorization, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+storedAuthorizationRows+` WHERE owner_did = $1 ORDER BY created_at, state`,
		owner.String())
	if err != nil {
		return nil, fmt.Errorf("list saves authorizations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SavesAuthorization
	for rows.Next() {
		a, err := s.scanAuthorization(rows, false)
		if err != nil {
			return nil, fmt.Errorf("list saves authorizations: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list saves authorizations: %w", err)
	}
	return out, nil
}
