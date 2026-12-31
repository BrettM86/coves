package oauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/lib/pq"
)

var (
	ErrSessionNotFound     = errors.New("oauth session not found")
	ErrAuthRequestNotFound = errors.New("oauth auth request not found")
)

// PostgresOAuthStore implements oauth.ClientAuthStore interface using PostgreSQL
type PostgresOAuthStore struct {
	db                  *sql.DB
	login               *PostgresSavesAuthorizationStore
	loginScopes         []string
	loginOrigin         string
	loginConsentVersion string
	// coordination serves session operations: each holds one of its
	// connections, under a session advisory lock, for a whole PDS round trip.
	// Keeping that off db means lock waits and long PDS writes never consume
	// the request pool that session lookups and feed queries depend on.
	coordination *sql.DB
	sessionTTL   time.Duration
	lockTimeout  time.Duration
}

// NewPostgresOAuthStore creates a PostgreSQL-backed OAuth store that coordinates
// session operations on the same pool it queries. That is fine for
// single-threaded tools and tests; the server uses
// NewCoordinatedPostgresOAuthStore so session operations cannot starve requests.
func NewPostgresOAuthStore(db *sql.DB, sessionTTL time.Duration) oauth.ClientAuthStore {
	return NewCoordinatedPostgresOAuthStore(db, db, sessionTTL)
}

// NewCoordinatedPostgresOAuthStore creates a PostgreSQL-backed OAuth store whose
// session operations hold connections from coordination, a separate handle to
// the same database, instead of the request pool db.
func NewCoordinatedPostgresOAuthStore(db, coordination *sql.DB, sessionTTL time.Duration) oauth.ClientAuthStore {
	if sessionTTL == 0 {
		sessionTTL = DefaultSessionTTL
	}
	return &PostgresOAuthStore{
		db:           db,
		coordination: coordination,
		sessionTTL:   sessionTTL,
		lockTimeout:  sessionLockTimeout,
	}
}

// GetSession retrieves a session by DID and session ID
func (s *PostgresOAuthStore) GetSession(ctx context.Context, did syntax.DID, sessionID string) (*oauth.ClientSessionData, error) {
	database := s.sessionDatabase(ctx)
	data, err := getSession(ctx, database, did, sessionID)
	if err != nil || data.AccessToken != loginReference {
		return data, err
	}
	if s.login == nil {
		return nil, ErrSessionNotFound
	}
	return s.login.readLogin(ctx, database, did, sessionID, false)
}

func getSession(ctx context.Context, database sessionDatabase, did syntax.DID, sessionID string) (*oauth.ClientSessionData, error) {
	query := `
		SELECT
			did, session_id, host_url, auth_server_iss,
			auth_server_token_endpoint, auth_server_revocation_endpoint,
			scopes, access_token, refresh_token,
			dpop_authserver_nonce, dpop_pds_nonce, dpop_private_key_multibase
		FROM oauth_sessions
		WHERE did = $1 AND session_id = $2 AND expires_at > NOW()
	`

	var session oauth.ClientSessionData
	var authServerIss, authServerTokenEndpoint, authServerRevocationEndpoint sql.NullString
	var hostURL, dpopPrivateKeyMultibase sql.NullString
	var scopes pq.StringArray
	var dpopAuthServerNonce, dpopHostNonce sql.NullString

	err := database.QueryRowContext(ctx, query, did.String(), sessionID).Scan(
		&session.AccountDID,
		&session.SessionID,
		&hostURL,
		&authServerIss,
		&authServerTokenEndpoint,
		&authServerRevocationEndpoint,
		&scopes,
		&session.AccessToken,
		&session.RefreshToken,
		&dpopAuthServerNonce,
		&dpopHostNonce,
		&dpopPrivateKeyMultibase,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	// Convert nullable fields
	if hostURL.Valid {
		session.HostURL = hostURL.String
	}
	if authServerIss.Valid {
		session.AuthServerURL = authServerIss.String
	}
	if authServerTokenEndpoint.Valid {
		session.AuthServerTokenEndpoint = authServerTokenEndpoint.String
	}
	if authServerRevocationEndpoint.Valid {
		session.AuthServerRevocationEndpoint = authServerRevocationEndpoint.String
	}
	if dpopAuthServerNonce.Valid {
		session.DPoPAuthServerNonce = dpopAuthServerNonce.String
	}
	if dpopHostNonce.Valid {
		session.DPoPHostNonce = dpopHostNonce.String
	}
	if dpopPrivateKeyMultibase.Valid {
		session.DPoPPrivateKeyMultibase = dpopPrivateKeyMultibase.String
	}
	session.Scopes = scopes

	return &session, nil
}

// SaveSession saves or updates a session (upsert operation)
func (s *PostgresOAuthStore) SaveSession(ctx context.Context, sess oauth.ClientSessionData) error {
	if s.login != nil {
		if request, ok := ctx.Value(loginCallbackKey{}).(*loginRequest); ok && request.Info.State == sess.SessionID && request.Info.AccountDID != nil && *request.Info.AccountDID == sess.AccountDID && hasSpaceScope(sess.Scopes) {
			return s.createLogin(ctx, sess, request)
		}
		if renew, refreshing := ctx.Value(sessionRefreshKey{}).(bool); refreshing {
			if shared, err := s.rotateLogin(ctx, sess, renew); shared || err != nil {
				return err
			}
		}
	}
	return s.saveSession(ctx, s.sessionDatabase(ctx), sess)
}

func (s *PostgresOAuthStore) saveSession(ctx context.Context, database sessionDatabase, sess oauth.ClientSessionData) error {
	// Indigo persists the issuer's returned scopes before the callback returns.
	// Neither login nor refresh may put Space credentials in ordinary storage.
	if hasSpaceScope(sess.Scopes) {
		return errors.New("ordinary OAuth session cannot hold Space scopes")
	}

	// Validate DID format
	if _, err := syntax.ParseDID(sess.AccountDID.String()); err != nil {
		return fmt.Errorf("invalid DID format: %w", err)
	}

	// Validate token lengths (max 10000 chars to prevent memory issues)
	const maxTokenLength = 10000
	if len(sess.AccessToken) > maxTokenLength {
		return fmt.Errorf("access_token exceeds maximum length of %d characters", maxTokenLength)
	}
	if len(sess.RefreshToken) > maxTokenLength {
		return fmt.Errorf("refresh_token exceeds maximum length of %d characters", maxTokenLength)
	}

	// Validate session ID is not empty
	if sess.SessionID == "" {
		return fmt.Errorf("session_id cannot be empty")
	}

	// Validate URLs if provided
	if sess.HostURL != "" {
		if _, err := url.Parse(sess.HostURL); err != nil {
			return fmt.Errorf("invalid host_url: %w", err)
		}
	}
	if sess.AuthServerURL != "" {
		if _, err := url.Parse(sess.AuthServerURL); err != nil {
			return fmt.Errorf("invalid auth_server URL: %w", err)
		}
	}
	if sess.AuthServerTokenEndpoint != "" {
		if _, err := url.Parse(sess.AuthServerTokenEndpoint); err != nil {
			return fmt.Errorf("invalid auth_server_token_endpoint: %w", err)
		}
	}
	if sess.AuthServerRevocationEndpoint != "" {
		if _, err := url.Parse(sess.AuthServerRevocationEndpoint); err != nil {
			return fmt.Errorf("invalid auth_server_revocation_endpoint: %w", err)
		}
	}

	query := `
		INSERT INTO oauth_sessions (
			did, session_id, handle, pds_url, host_url,
			access_token, refresh_token,
			dpop_private_jwk, dpop_private_key_multibase,
			dpop_authserver_nonce, dpop_pds_nonce,
			auth_server_iss, auth_server_token_endpoint, auth_server_revocation_endpoint,
			scopes, expires_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7,
			NULL, $8,
			$9, $10,
			$11, $12, $13,
			$14, $15, NOW(), NOW()
		)
		ON CONFLICT (did, session_id) DO UPDATE SET
			handle = EXCLUDED.handle,
			pds_url = EXCLUDED.pds_url,
			host_url = EXCLUDED.host_url,
			access_token = EXCLUDED.access_token,
			refresh_token = EXCLUDED.refresh_token,
			dpop_private_key_multibase = EXCLUDED.dpop_private_key_multibase,
			dpop_authserver_nonce = EXCLUDED.dpop_authserver_nonce,
			dpop_pds_nonce = EXCLUDED.dpop_pds_nonce,
			auth_server_iss = EXCLUDED.auth_server_iss,
			auth_server_token_endpoint = EXCLUDED.auth_server_token_endpoint,
			auth_server_revocation_endpoint = EXCLUDED.auth_server_revocation_endpoint,
			scopes = EXCLUDED.scopes,
			expires_at = EXCLUDED.expires_at,
			updated_at = NOW()
	`
	expiresAt := sql.NullTime{Time: time.Now().Add(s.sessionTTL), Valid: true}
	if renew, refreshing := ctx.Value(sessionRefreshKey{}).(bool); refreshing {
		expiresAt.Valid = renew
		// A refresh may finish after account erasure. Never upsert a row
		// deleted while the provider was processing the request.
		query = `UPDATE oauth_sessions SET
			handle=$3, pds_url=$4, host_url=$5, access_token=$6, refresh_token=$7,
			dpop_private_key_multibase=$8, dpop_authserver_nonce=$9, dpop_pds_nonce=$10,
			auth_server_iss=$11, auth_server_token_endpoint=$12, auth_server_revocation_endpoint=$13,
			scopes=$14, expires_at=COALESCE($15,expires_at), updated_at=CASE WHEN $15 IS NULL THEN updated_at ELSE NOW() END
			WHERE did=$1 AND session_id=$2`
	}

	// Convert empty strings to NULL for optional fields
	var authServerRevocationEndpoint sql.NullString
	if sess.AuthServerRevocationEndpoint != "" {
		authServerRevocationEndpoint.String = sess.AuthServerRevocationEndpoint
		authServerRevocationEndpoint.Valid = true
	}

	// Extract handle from DID (placeholder - in real implementation, resolve from identity)
	// For now, use DID as handle since we don't have the handle in ClientSessionData
	handle := sess.AccountDID.String()

	// Use HostURL as PDS URL
	pdsURL := sess.HostURL
	if pdsURL == "" {
		pdsURL = sess.AuthServerURL // Fallback to auth server URL
	}

	result, err := database.ExecContext(
		ctx, query,
		sess.AccountDID.String(),
		sess.SessionID,
		handle,
		pdsURL,
		sess.HostURL,
		sess.AccessToken,
		sess.RefreshToken,
		sess.DPoPPrivateKeyMultibase,
		sess.DPoPAuthServerNonce,
		sess.DPoPHostNonce,
		sess.AuthServerURL,
		sess.AuthServerTokenEndpoint,
		authServerRevocationEndpoint,
		pq.Array(sess.Scopes),
		expiresAt,
	)
	if err != nil {
		return fmt.Errorf("failed to save session: %w", err)
	}
	written, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check saved session: %w", err)
	}
	if written == 0 {
		return ErrSessionNotFound
	}

	return nil
}

// beginSessionTransaction opens a transaction on the locked coordination
// connection while a session operation is in progress, otherwise on db.
func (s *PostgresOAuthStore) beginSessionTransaction(ctx context.Context) (*sql.Tx, error) {
	if owned, ok := ctx.Value(sessionConnectionKey{}).(sessionConnection); ok && owned.database == s.coordination {
		return owned.connection.BeginTx(ctx, nil)
	}
	return s.db.BeginTx(ctx, nil)
}

// renameSession implements sessionRenamer: in one transaction it removes the
// destination row (returning what it held, or nil if there was no live row)
// and renames the source row to the destination, so there is never a moment
// with two copies of the source's credentials.
func (s *PostgresOAuthStore) renameSession(ctx context.Context, did syntax.DID, fromSessionID, toSessionID string) (*oauth.ClientSessionData, error) {
	transaction, err := s.beginSessionTransaction(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin OAuth session rename: %w", err)
	}
	defer func() { _ = transaction.Rollback() }()

	previous, err := getSession(ctx, transaction, did, toSessionID)
	if errors.Is(err, ErrSessionNotFound) {
		previous = nil
	} else if err != nil {
		return nil, fmt.Errorf("read OAuth session rename destination: %w", err)
	}
	if _, err := transaction.ExecContext(ctx,
		`DELETE FROM oauth_sessions WHERE did = $1 AND session_id = $2`,
		did.String(), toSessionID,
	); err != nil {
		return nil, fmt.Errorf("remove OAuth session rename destination: %w", err)
	}
	result, err := transaction.ExecContext(ctx, `
		UPDATE oauth_sessions SET session_id = $3, expires_at = $4, updated_at = NOW()
		WHERE did = $1 AND session_id = $2 AND expires_at > NOW()`,
		did.String(), fromSessionID, toSessionID, time.Now().Add(s.sessionTTL),
	)
	if err != nil {
		return nil, fmt.Errorf("rename OAuth session: %w", err)
	}
	renamed, err := result.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("rename OAuth session: %w", err)
	}
	if renamed != 1 {
		return nil, ErrSessionNotFound
	}
	if err := transaction.Commit(); err != nil {
		return nil, fmt.Errorf("commit OAuth session rename: %w", err)
	}
	return previous, nil
}

// undoSessionRename implements sessionRenamer: in one transaction it renames
// the destination row back to the source and, if previousDestination is not
// nil, stores it again under the destination.
func (s *PostgresOAuthStore) undoSessionRename(ctx context.Context, did syntax.DID, fromSessionID, toSessionID string, previousDestination *oauth.ClientSessionData) error {
	transaction, err := s.beginSessionTransaction(ctx)
	if err != nil {
		return fmt.Errorf("begin OAuth session rename undo: %w", err)
	}
	defer func() { _ = transaction.Rollback() }()

	result, err := transaction.ExecContext(ctx, `
		UPDATE oauth_sessions SET session_id = $3, updated_at = NOW()
		WHERE did = $1 AND session_id = $2`,
		did.String(), toSessionID, fromSessionID,
	)
	if err != nil {
		return fmt.Errorf("rename OAuth session back: %w", err)
	}
	renamed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("rename OAuth session back: %w", err)
	}
	if renamed != 1 {
		return fmt.Errorf("rename OAuth session back: %w", ErrSessionNotFound)
	}
	if previousDestination != nil {
		if err := s.saveSession(ctx, transaction, *previousDestination); err != nil {
			return fmt.Errorf("restore OAuth session rename destination: %w", err)
		}
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("commit OAuth session rename undo: %w", err)
	}
	return nil
}

// DeleteSession deletes a session by DID and session ID
func (s *PostgresOAuthStore) DeleteSession(ctx context.Context, did syntax.DID, sessionID string) error {
	rows, err := s.deleteSessions(ctx, `did = $2 AND session_id = $3`, loginReference, did.String(), sessionID)
	if err != nil {
		return fmt.Errorf("failed to delete session: %w", err)
	}

	if rows == 0 {
		return ErrSessionNotFound
	}

	return nil
}

// GetAuthRequestInfo retrieves auth request information by state
func (s *PostgresOAuthStore) GetAuthRequestInfo(ctx context.Context, state string) (*oauth.AuthRequestData, error) {
	query := `
		SELECT
			state, did, handle, pds_url, pkce_verifier,
			dpop_private_key_multibase, dpop_authserver_nonce,
			auth_server_iss, request_uri,
			auth_server_token_endpoint, auth_server_revocation_endpoint,
			scopes, created_at
		FROM oauth_requests
		WHERE state = $1
	`

	var info oauth.AuthRequestData
	var did, handle, pdsURL sql.NullString
	var dpopPrivateKeyMultibase, dpopAuthServerNonce sql.NullString
	var requestURI, authServerTokenEndpoint, authServerRevocationEndpoint sql.NullString
	var scopes pq.StringArray
	var createdAt time.Time

	err := s.db.QueryRowContext(ctx, query, state).Scan(
		&info.State,
		&did,
		&handle,
		&pdsURL,
		&info.PKCEVerifier,
		&dpopPrivateKeyMultibase,
		&dpopAuthServerNonce,
		&info.AuthServerURL,
		&requestURI,
		&authServerTokenEndpoint,
		&authServerRevocationEndpoint,
		&scopes,
		&createdAt,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAuthRequestNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get auth request info: %w", err)
	}

	// Parse DID if present
	if did.Valid && did.String != "" {
		parsedDID, err := syntax.ParseDID(did.String)
		if err != nil {
			return nil, fmt.Errorf("failed to parse DID: %w", err)
		}
		info.AccountDID = &parsedDID
	}

	// Convert nullable fields
	if dpopPrivateKeyMultibase.Valid {
		info.DPoPPrivateKeyMultibase = dpopPrivateKeyMultibase.String
	}
	if dpopAuthServerNonce.Valid {
		info.DPoPAuthServerNonce = dpopAuthServerNonce.String
	}
	if requestURI.Valid {
		info.RequestURI = requestURI.String
	}
	if authServerTokenEndpoint.Valid {
		info.AuthServerTokenEndpoint = authServerTokenEndpoint.String
	}
	if authServerRevocationEndpoint.Valid {
		info.AuthServerRevocationEndpoint = authServerRevocationEndpoint.String
	}
	info.Scopes = scopes
	if info.PKCEVerifier == loginReference {
		request, ok := ctx.Value(loginCallbackKey{}).(*loginRequest)
		if !ok || s.login == nil {
			return nil, ErrAuthRequestNotFound
		}
		var sealed []byte
		if err := s.db.QueryRowContext(ctx, `SELECT sealed_request FROM saves_login_requests WHERE state=$1`, state).Scan(&sealed); err != nil {
			return nil, fmt.Errorf("read login request: %w", err)
		}
		if err := s.login.open(sealed, "login-request:"+state, request); err != nil {
			return nil, fmt.Errorf("open login request: %w", err)
		}
		// Order verification before the provider exchange, never at later
		// mobile redemption. A marker outage suppresses only enrollment.
		request.Offer.Verification, err = s.login.verificationMarker(ctx)
		if err != nil {
			slog.Warn("login verification unavailable")
		}
		return &request.Info, nil
	}

	return &info, nil
}

// SaveAuthRequestInfo saves auth request information (create only, not upsert)
func (s *PostgresOAuthStore) SaveAuthRequestInfo(ctx context.Context, info oauth.AuthRequestData) error {
	if offer, ok := ctx.Value(loginOfferKey{}).(loginOffer); ok {
		if s.login == nil || info.AccountDID == nil || *info.AccountDID != offer.Owner || !savesScopeSatisfied(s.loginScopes, info.Scopes, offer.Owner) {
			return ErrSavesNotAuthorized
		}
		sealed, err := s.login.seal(loginRequest{Info: info, Offer: offer}, "login-request:"+info.State)
		if err != nil {
			return fmt.Errorf("seal login request: %w", err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin login request: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		info.PKCEVerifier, info.DPoPPrivateKeyMultibase, info.Scopes = loginReference, "", []string{}
		if err := insertAuthRequest(ctx, tx, info); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO saves_login_requests(state,sealed_request) VALUES($1,$2)`, info.State, sealed); err != nil {
			return fmt.Errorf("store login request: %w", err)
		}
		return tx.Commit()
	}
	return insertAuthRequest(ctx, s.db, info)
}

func insertAuthRequest(ctx context.Context, db sessionDatabase, info oauth.AuthRequestData) error {
	query := `
		INSERT INTO oauth_requests (
			state, did, handle, pds_url, pkce_verifier,
			dpop_private_key_multibase, dpop_authserver_nonce,
			auth_server_iss, request_uri,
			auth_server_token_endpoint, auth_server_revocation_endpoint,
			scopes, return_url, created_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7,
			$8, $9,
			$10, $11,
			$12, NULL, NOW()
		)
	`

	// Extract DID string if present
	var didStr sql.NullString
	if info.AccountDID != nil {
		didStr.String = info.AccountDID.String()
		didStr.Valid = true
	}

	// Convert empty strings to NULL for optional fields
	var authServerRevocationEndpoint sql.NullString
	if info.AuthServerRevocationEndpoint != "" {
		authServerRevocationEndpoint.String = info.AuthServerRevocationEndpoint
		authServerRevocationEndpoint.Valid = true
	}

	// Placeholder values for handle and pds_url (not in AuthRequestData)
	// In production, these would be resolved during the auth flow
	handle := ""
	pdsURL := ""
	if info.AccountDID != nil {
		handle = info.AccountDID.String() // Temporary placeholder
		pdsURL = info.AuthServerURL       // Temporary placeholder
	}

	_, err := db.ExecContext(
		ctx, query,
		info.State,
		didStr,
		handle,
		pdsURL,
		info.PKCEVerifier,
		info.DPoPPrivateKeyMultibase,
		info.DPoPAuthServerNonce,
		info.AuthServerURL,
		info.RequestURI,
		info.AuthServerTokenEndpoint,
		authServerRevocationEndpoint,
		pq.Array(info.Scopes),
	)
	if err != nil {
		// Check for duplicate state
		if strings.Contains(err.Error(), "duplicate key") && strings.Contains(err.Error(), "oauth_requests_state_key") {
			return fmt.Errorf("auth request with state already exists: %s", info.State)
		}
		return fmt.Errorf("failed to save auth request info: %w", err)
	}

	return nil
}

// DeleteAuthRequestInfo deletes auth request information by state
func (s *PostgresOAuthStore) DeleteAuthRequestInfo(ctx context.Context, state string) error {
	query := `DELETE FROM oauth_requests WHERE state = $1`

	result, err := s.db.ExecContext(ctx, query, state)
	if err != nil {
		return fmt.Errorf("failed to delete auth request info: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rows == 0 {
		return ErrAuthRequestNotFound
	}

	return nil
}

// CleanupExpiredSessions removes sessions that have expired
// Should be called periodically (e.g., via cron job)
func (s *PostgresOAuthStore) CleanupExpiredSessions(ctx context.Context) (int64, error) {
	return s.deleteSessions(ctx, `expires_at < NOW()`, loginReference)
}

// The parent deletion cascades to the sealed family. Retire only its linked
// grants in the same transaction, including when enrollment is disabled.
func (s *PostgresOAuthStore) deleteSessions(ctx context.Context, condition string, args ...any) (int64, error) {
	tx, err := s.beginSessionTransaction(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin session deletion: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var count int64
	var owners, sessions pq.StringArray
	if err := tx.QueryRowContext(ctx, `WITH removed AS (
		DELETE FROM oauth_sessions WHERE `+condition+` RETURNING did, session_id, access_token=$1 AS combined)
		SELECT count(*), array_agg(did) FILTER (WHERE combined),
		array_agg(session_id) FILTER (WHERE combined) FROM removed`, args...).Scan(&count, &owners, &sessions); err != nil {
		return 0, fmt.Errorf("delete sessions: %w", err)
	}
	if len(owners) > 0 {
		if _, err := retireSavesRows(ctx, tx, `(owner_did, grant_session_id) IN
			(SELECT did, $3 || id FROM unnest($1::text[], $2::text[]) AS ended(did,id))`, owners, sessions, loginGrantPrefix); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit session deletion: %w", err)
	}
	return count, nil
}

// CleanupExpiredAuthRequests removes auth requests older than 30 minutes
// Should be called periodically (e.g., via cron job)
func (s *PostgresOAuthStore) CleanupExpiredAuthRequests(ctx context.Context) (int64, error) {
	query := `DELETE FROM oauth_requests WHERE created_at < NOW() - INTERVAL '30 minutes'`

	result, err := s.db.ExecContext(ctx, query)
	if err != nil {
		return 0, fmt.Errorf("failed to cleanup expired auth requests: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get rows affected: %w", err)
	}

	return rows, nil
}

// UpdateHandleByDID updates the handle for all OAuth sessions belonging to a DID.
// This is called when identity events indicate a handle change, keeping active
// sessions in sync with the user's current handle.
// Returns the number of sessions updated.
func (s *PostgresOAuthStore) UpdateHandleByDID(ctx context.Context, did, newHandle string) (int64, error) {
	// A newer account commit may have already synced its sessions. Lock the
	// matching owner through fan-out, in the same row order as erasure, on
	// one connection. Only sessions predating first indexing lack an owner;
	// an erased or reinstated account without evidence is not a first login.
	query := `
		UPDATE oauth_sessions
		SET handle = $2, updated_at = NOW()
		WHERE did = $1 AND expires_at > NOW()
		AND (EXISTS (SELECT FROM account_identities WHERE did = $1 AND handle = $2 FOR SHARE)
			OR (NOT EXISTS (SELECT FROM account_identities WHERE did = $1)
				AND NOT EXISTS (SELECT FROM deleted_accounts WHERE did = $1)
				AND NOT EXISTS (SELECT FROM account_reinstatements WHERE did = $1)))
	`

	result, err := s.db.ExecContext(ctx, query, did, newHandle)
	if err != nil {
		return 0, fmt.Errorf("failed to update session handle: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rows > 0 {
		slog.Info("updated OAuth session handles for identity change",
			"did", did, "new_handle", newHandle, "sessions_updated", rows)
	}

	return rows, nil
}

// MobileOAuthData holds mobile-specific OAuth flow data
type MobileOAuthData struct {
	CSRFToken     string
	RedirectURI   string
	CodeChallenge string
	AppState      string
}

// MobileAuthCode is the row a one-time mobile authorization code names.
type MobileAuthCode struct {
	DID, SessionID, Handle, CodeChallenge string
	ExpiresAt                             time.Time
}

// ErrMobileAuthCodeNotFound is returned when no row exists for a code hash.
var ErrMobileAuthCodeNotFound = errors.New("mobile auth code not found")

// MobileAuthCodeStore stores one-time mobile authorization codes by hash.
type MobileAuthCodeStore interface {
	SaveMobileAuthCode(ctx context.Context, codeHash string, code MobileAuthCode) error
	// ConsumeMobileAuthCode deletes and returns the row; ErrMobileAuthCodeNotFound when absent. Expiry is NOT filtered here (handler checks ExpiresAt).
	ConsumeMobileAuthCode(ctx context.Context, codeHash string) (*MobileAuthCode, error)
}

// SaveMobileAuthCode stores a one-time mobile authorization code by its hash.
func (s *PostgresOAuthStore) SaveMobileAuthCode(ctx context.Context, codeHash string, code MobileAuthCode) error {
	query := `
		INSERT INTO oauth_mobile_codes (code_hash, did, session_id, handle, code_challenge, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`
	if _, err := s.db.ExecContext(ctx, query, codeHash, code.DID, code.SessionID, code.Handle, code.CodeChallenge, code.ExpiresAt); err != nil {
		return fmt.Errorf("failed to save mobile auth code: %w", err)
	}
	return nil
}

// ConsumeMobileAuthCode deletes the code row for a hash and returns it, so a
// code can be redeemed at most once. Expiry is checked by the caller.
func (s *PostgresOAuthStore) ConsumeMobileAuthCode(ctx context.Context, codeHash string) (*MobileAuthCode, error) {
	query := `
		DELETE FROM oauth_mobile_codes
		WHERE code_hash = $1
		RETURNING did, session_id, handle, code_challenge, expires_at
	`
	var code MobileAuthCode
	err := s.db.QueryRowContext(ctx, query, codeHash).Scan(&code.DID, &code.SessionID, &code.Handle, &code.CodeChallenge, &code.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMobileAuthCodeNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to consume mobile auth code: %w", err)
	}
	return &code, nil
}

// CleanupExpiredMobileCodes deletes expired mobile auth codes and the sessions
// they name, returning the number of code rows removed. No client ever held a
// token for those sessions, so deleting them strands nobody. A concurrent
// redemption is safe: both paths delete the code row atomically, so exactly
// one of them gets it.
func (s *PostgresOAuthStore) CleanupExpiredMobileCodes(ctx context.Context) (int64, error) {
	const query = `
		WITH expired_codes AS (
			DELETE FROM oauth_mobile_codes
			WHERE expires_at < NOW()
			RETURNING did, session_id
		), deleted_sessions AS (
			DELETE FROM oauth_sessions
			USING expired_codes
			WHERE oauth_sessions.did = expired_codes.did
			  AND oauth_sessions.session_id = expired_codes.session_id
		)
		SELECT count(*) FROM expired_codes`

	var removed int64
	if err := s.db.QueryRowContext(ctx, query).Scan(&removed); err != nil {
		return 0, fmt.Errorf("failed to cleanup expired mobile auth codes: %w", err)
	}
	return removed, nil
}

// errMobileAuthCodeStoreUnavailable is returned when the wrapped store cannot hold mobile codes.
var errMobileAuthCodeStoreUnavailable = errors.New("underlying store does not support mobile auth codes")

// SaveMobileAuthCode delegates to the underlying store.
func (w *MobileAwareStoreWrapper) SaveMobileAuthCode(ctx context.Context, codeHash string, code MobileAuthCode) error {
	codeStore, ok := w.ClientAuthStore.(MobileAuthCodeStore)
	if !ok {
		return errMobileAuthCodeStoreUnavailable
	}
	return codeStore.SaveMobileAuthCode(ctx, codeHash, code)
}

// ConsumeMobileAuthCode delegates to the underlying store.
func (w *MobileAwareStoreWrapper) ConsumeMobileAuthCode(ctx context.Context, codeHash string) (*MobileAuthCode, error) {
	codeStore, ok := w.ClientAuthStore.(MobileAuthCodeStore)
	if !ok {
		return nil, errMobileAuthCodeStoreUnavailable
	}
	return codeStore.ConsumeMobileAuthCode(ctx, codeHash)
}

// mobileFlowContextKey is the context key for mobile flow data
type mobileFlowContextKey struct{}

// ContextWithMobileFlowData adds mobile flow data to a context.
// This is used by HandleMobileLogin to pass mobile data to the store wrapper,
// which will save it when SaveAuthRequestInfo is called by indigo.
func ContextWithMobileFlowData(ctx context.Context, data MobileOAuthData) context.Context {
	return context.WithValue(ctx, mobileFlowContextKey{}, data)
}

// getMobileFlowDataFromContext retrieves mobile flow data from context, if present
func getMobileFlowDataFromContext(ctx context.Context) (MobileOAuthData, bool) {
	data, ok := ctx.Value(mobileFlowContextKey{}).(MobileOAuthData)
	return data, ok
}

// MobileAwareClientStore is a marker interface that indicates a store is properly
// configured for mobile OAuth flows. Only stores that intercept SaveAuthRequestInfo
// to save mobile CSRF data should implement this interface.
// This prevents silent mobile OAuth breakage when a plain PostgresOAuthStore is used.
type MobileAwareClientStore interface {
	IsMobileAware() bool
}

// MobileAwareStoreWrapper wraps a ClientAuthStore to automatically save mobile
// CSRF data when SaveAuthRequestInfo is called during a mobile OAuth flow.
// This is necessary because indigo's StartAuthFlow doesn't expose the OAuth state,
// so we intercept the SaveAuthRequestInfo call to capture it.
type MobileAwareStoreWrapper struct {
	oauth.ClientAuthStore
	mobileStore MobileOAuthStore
}

// IsMobileAware implements MobileAwareClientStore, indicating this store
// properly saves mobile CSRF data during OAuth flow initiation.
func (w *MobileAwareStoreWrapper) IsMobileAware() bool {
	return true
}

// NewMobileAwareStoreWrapper creates a wrapper that intercepts SaveAuthRequestInfo
// to also save mobile CSRF data when present in context.
func NewMobileAwareStoreWrapper(store oauth.ClientAuthStore) *MobileAwareStoreWrapper {
	wrapper := &MobileAwareStoreWrapper{
		ClientAuthStore: store,
	}
	// Check if the underlying store implements MobileOAuthStore
	if ms, ok := store.(MobileOAuthStore); ok {
		wrapper.mobileStore = ms
	}
	return wrapper
}

// SaveAuthRequestInfo saves the auth request and also saves mobile CSRF data
// if mobile flow data is present in the context.
func (w *MobileAwareStoreWrapper) SaveAuthRequestInfo(ctx context.Context, info oauth.AuthRequestData) (err error) {
	if receipt, ok := ctx.Value(webPersistenceContextKey{}).(*webPersistenceReceipt); ok {
		defer func() { receipt.err = err }()
	}
	if err := w.ClientAuthStore.SaveAuthRequestInfo(ctx, info); err != nil {
		return err
	}

	if webData, ok := ctx.Value(webFlowContextKey{}).(WebOAuthData); ok {
		if err := w.SaveWebOAuthData(ctx, info.State, webData); err != nil {
			return err
		}
	}

	if mobileData, ok := getMobileFlowDataFromContext(ctx); ok {
		if w.mobileStore == nil {
			return errors.New("mobile OAuth store unavailable")
		}
		if err := w.mobileStore.SaveMobileOAuthData(ctx, info.State, mobileData); err != nil {
			return fmt.Errorf("failed to save mobile OAuth data: %w", err)
		}
	}

	return nil
}

// GetMobileOAuthData implements MobileOAuthStore interface by delegating to underlying store
func (w *MobileAwareStoreWrapper) GetMobileOAuthData(ctx context.Context, state string) (*MobileOAuthData, error) {
	if w.mobileStore != nil {
		return w.mobileStore.GetMobileOAuthData(ctx, state)
	}
	return nil, nil
}

// SaveMobileOAuthData implements MobileOAuthStore interface by delegating to underlying store
func (w *MobileAwareStoreWrapper) SaveMobileOAuthData(ctx context.Context, state string, data MobileOAuthData) error {
	if w.mobileStore != nil {
		return w.mobileStore.SaveMobileOAuthData(ctx, state, data)
	}
	return nil
}

// UnwrapPostgresStore returns the underlying PostgresOAuthStore if present.
// This is useful for accessing cleanup methods that aren't part of the interface.
func (w *MobileAwareStoreWrapper) UnwrapPostgresStore() *PostgresOAuthStore {
	if ps, ok := w.ClientAuthStore.(*PostgresOAuthStore); ok {
		return ps
	}
	return nil
}

// SaveMobileOAuthData stores mobile CSRF data tied to an OAuth state
// This ties the CSRF token to the OAuth flow via the state parameter,
// which comes back through the OAuth response for server-side validation.
func (s *PostgresOAuthStore) SaveMobileOAuthData(ctx context.Context, state string, data MobileOAuthData) error {
	query := `
		UPDATE oauth_requests
		SET mobile_csrf_token = $2, mobile_redirect_uri = $3,
			mobile_code_challenge = $4, mobile_app_state = $5
		WHERE state = $1
	`

	result, err := s.db.ExecContext(ctx, query, state, data.CSRFToken, data.RedirectURI,
		nullIfEmpty(data.CodeChallenge), nullIfEmpty(data.AppState))
	if err != nil {
		return fmt.Errorf("failed to save mobile OAuth data: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rows == 0 {
		return ErrAuthRequestNotFound
	}

	return nil
}

// GetMobileOAuthData retrieves mobile CSRF data by OAuth state
// This is called during callback to compare the server-side CSRF token
// (retrieved by state from the OAuth response) against the cookie CSRF.
func (s *PostgresOAuthStore) GetMobileOAuthData(ctx context.Context, state string) (*MobileOAuthData, error) {
	query := `
		SELECT mobile_csrf_token, mobile_redirect_uri, mobile_code_challenge, mobile_app_state
		FROM oauth_requests
		WHERE state = $1
	`

	var csrfToken, redirectURI, codeChallenge, appState sql.NullString
	err := s.db.QueryRowContext(ctx, query, state).Scan(&csrfToken, &redirectURI, &codeChallenge, &appState)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAuthRequestNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get mobile OAuth data: %w", err)
	}

	// Return nil if no mobile data was stored (this was a web flow)
	if !csrfToken.Valid {
		return nil, nil
	}

	return &MobileOAuthData{
		CSRFToken:     csrfToken.String,
		RedirectURI:   redirectURI.String,
		CodeChallenge: codeChallenge.String,
		AppState:      appState.String,
	}, nil
}

// nullIfEmpty maps an empty string to SQL NULL.
func nullIfEmpty(value string) sql.NullString {
	return sql.NullString{String: value, Valid: value != ""}
}
