package oauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

const (
	// SavesScope is the additional permission on an ordinary combined login.
	SavesScope       = "space:social.coves.feed.saves?authority=self&skey=self&action=read&action=create&action=delete&collection=social.coves.feed.bookmark&manage=create"
	loginReference   = "sealed:saves-login"
	loginGrantPrefix = "login:"
)

// ConfigureCombinedLogins lets ordinary session operations load and rotate
// the shared family. Background commands omit origin and disclosure so they
// cannot renew custody.
func (s *PostgresOAuthStore) ConfigureCombinedLogins(private *PostgresSavesAuthorizationStore, scopes []string, origin, disclosure string) {
	s.login, s.loginScopes = private, scopes
	s.loginOrigin, s.loginConsentVersion = origin, disclosure
}

type (
	loginOfferKey    struct{}
	loginCallbackKey struct{}
)

type loginOffer struct {
	Owner                        syntax.DID
	Origin, Version, Incarnation string
	Generation                   int64
	Verification                 int64
}

type loginRequest struct {
	Info  oauth.AuthRequestData
	Offer loginOffer
	// Only the callback supplies this; it is not part of the encrypted request.
	policy *savesAuthorization
}

// Snapshot the owner fence before PAR, not when the browser returns. No
// session exists yet; the session fence starts at one for the random state.
func (h *OAuthHandler) loginOffer(ctx context.Context, identifier string) (loginOffer, bool) {
	id, err := syntax.ParseAtIdentifier(identifier)
	if err != nil {
		return loginOffer{}, false
	}
	identity, err := h.client.ClientApp.Dir.Lookup(ctx, id)
	if err != nil || identity == nil || h.saves.mode() != savesOn {
		return loginOffer{}, false
	}
	offer := loginOffer{Owner: identity.DID, Origin: h.instanceOrigin(), Version: h.saves.consentVersion, Generation: 1}
	if store, ok := h.saves.store.(*PostgresSavesAuthorizationStore); ok {
		if store.cipher == nil {
			return loginOffer{}, false
		}
		// A new authorization must start behind any overdue withdrawal, even
		// if the periodic sweep hasn't run. Never rebase a returning callback.
		var expired bool
		err := store.db.QueryRowContext(ctx, `SELECT generation, incarnation, l.owner_did IS NOT NULL
			FROM saves_enrollment_fences f LEFT JOIN (`+lapsedSaves+`) l USING(owner_did,origin,generation)
			WHERE owner_did=$2 AND origin=$3`, nil, offer.Owner.String(), offer.Origin).Scan(&offer.Generation, &offer.Incarnation, &expired)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return loginOffer{}, false
		}
		if expired {
			_, err := store.disconnect(ctx, offer.Owner, offer.Origin, &sql.NullTime{}, withdrawalTarget{offer.Incarnation, offer.Generation})
			if err != nil {
				return loginOffer{}, false
			}
			// Another worker may have advanced the fence first.
			if err := store.db.QueryRowContext(ctx, `SELECT generation, incarnation FROM saves_enrollment_fences
				WHERE owner_did=$1 AND origin=$2`, offer.Owner.String(), offer.Origin).Scan(&offer.Generation, &offer.Incarnation); err != nil {
				return loginOffer{}, false
			}
		}
	}
	return offer, true
}

// Select scopes per request. Loopback clients use the separate dev resolver;
// their client ID only declares ordinary scopes.
func (h *OAuthHandler) startLogin(ctx context.Context, identifier string, verifiedFlow bool) (string, error) {
	app := h.client.ClientApp
	if verifiedFlow && h.saves != nil {
		if offer, ok := h.loginOffer(ctx, identifier); ok {
			combined, config := *app, *app.Config
			config.Scopes = h.declaredScopes()
			combined.Config = &config
			redirect, err := combined.StartAuthFlow(context.WithValue(ctx, loginOfferKey{}, offer), identifier)
			if err == nil && h.saves.mode() != savesOn {
				return app.StartAuthFlow(ctx, identifier)
			}
			// Indigo exposes the provider's PAR error code only in this message.
			if err == nil || !strings.HasSuffix(err.Error(), "PAR request failed (HTTP 400): invalid_scope") {
				return redirect, err
			}
		}
	}
	return app.StartAuthFlow(ctx, identifier)
}

func loginContext(did syntax.DID, id string) string {
	return "login-session:" + did.String() + ":" + id
}

// Indigo persists before identity indexing and mobile verification. Store the
// encrypted family once, without creating any background authority.
func (s *PostgresOAuthStore) createLogin(ctx context.Context, data oauth.ClientSessionData, request *loginRequest) error {
	owner, id := data.AccountDID, data.SessionID
	sealed, err := s.login.seal(data, loginContext(owner, id))
	if err != nil {
		return fmt.Errorf("seal login: %w", err)
	}
	var offer []byte
	if request.Offer.Verification > 0 && request.Offer.Owner == owner && request.policy.mode() == savesOn && hasSavesCredentials(&data) &&
		savesScopeSatisfied(s.loginScopes, request.Info.Scopes, owner) && savesScopeSatisfied(s.loginScopes, data.Scopes, owner) {
		offer, err = s.login.seal(request.Offer, "login-offer:"+id)
		if err != nil {
			return fmt.Errorf("seal login offer: %w", err)
		}
	}
	tx, err := s.beginSessionTransaction(ctx)
	if err != nil {
		return fmt.Errorf("begin login: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	data.AccessToken, data.RefreshToken, data.DPoPPrivateKeyMultibase = loginReference, "", ""
	data.Scopes = []string{}
	if err := s.saveSession(ctx, tx, data); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO saves_login_sessions(did,session_id,sealed_session,sealed_offer) VALUES($1,$2,$3,$4)`, owner.String(), id, sealed, offer); err != nil {
		return fmt.Errorf("insert login: %w", err)
	}
	return tx.Commit()
}

func (s *PostgresSavesAuthorizationStore) readLogin(ctx context.Context, db sessionDatabase, owner syntax.DID, id string, locked bool) (*oauth.ClientSessionData, error) {
	var sealed []byte
	query := `SELECT sealed_session FROM saves_login_sessions WHERE did=$1 AND session_id=$2`
	if locked {
		query += ` FOR SHARE`
	}
	err := db.QueryRowContext(ctx, query, owner.String(), id).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read login: %w", err)
	}
	var data oauth.ClientSessionData
	// An unavailable or misconfigured key is not evidence of a bad session.
	if err := s.open(sealed, loginContext(owner, id), &data); err != nil {
		return nil, fmt.Errorf("open combined login: %w", err)
	}
	if data.AccountDID != owner || data.SessionID != id {
		return nil, ErrSessionCorrupt
	}
	return &data, nil
}

func (s *PostgresOAuthStore) rotateLogin(ctx context.Context, data oauth.ClientSessionData, renew bool) (bool, error) {
	owner, id := data.AccountDID, data.SessionID
	var shared bool
	if err := s.sessionDatabase(ctx).QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM saves_login_sessions WHERE did=$1 AND session_id=$2)`, owner.String(), id).Scan(&shared); err != nil || !shared {
		return false, err
	}
	tx, err := s.beginSessionTransaction(ctx)
	if err != nil {
		return true, fmt.Errorf("begin login rotation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Match grant withdrawal: lock the grant before the ordinary login.
	// A deadlock rollback here would lose the provider's replacement token.
	eligible := hasSavesCredentials(&data) && savesScopeSatisfied(s.loginScopes, data.Scopes, owner)
	if !eligible {
		if _, err := retireSavesRows(ctx, tx, `owner_did=$1 AND grant_session_id=$2`, owner.String(), loginGrantPrefix+id); err != nil {
			return true, err
		}
	}
	ordinary := !hasSpaceScope(data.Scopes)
	if ordinary {
		// A narrowed family can now use ordinary storage and move to an API key.
		if err := s.saveSession(ctx, tx, data); err != nil {
			return true, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM saves_login_sessions WHERE did=$1 AND session_id=$2`, owner.String(), id); err != nil {
			return true, fmt.Errorf("remove narrowed login: %w", err)
		}
		return true, tx.Commit()
	}
	if renew && s.loginOrigin != "" {
		// Serialize with the lapse recheck, taking the enrollment fence before
		// the grant and ordinary login. Never renew a session that expired
		// while its rotating token was at the provider.
		if _, err := tx.ExecContext(ctx, `SELECT FROM saves_enrollment_fences f
			JOIN saves_authorizations a USING(owner_did,origin,generation)
			WHERE owner_did=$1 AND grant_session_id=$2 AND phase='active' FOR SHARE OF f`, owner.String(), loginGrantPrefix+id); err != nil {
			return true, fmt.Errorf("lock login enrollment: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT FROM saves_authorizations
			WHERE owner_did=$1 AND grant_session_id=$2 AND phase='active' FOR UPDATE`, owner.String(), loginGrantPrefix+id); err != nil {
			return true, fmt.Errorf("lock login grant: %w", err)
		}
		if err := lockOrdinarySession(ctx, tx, owner.String(), id); err != nil {
			return true, err
		}
		var deadline time.Time
		if err := tx.QueryRowContext(ctx, `UPDATE oauth_sessions SET expires_at=$3,updated_at=NOW() WHERE did=$1 AND session_id=$2 RETURNING expires_at`, owner.String(), id, time.Now().Add(s.sessionTTL)).Scan(&deadline); err != nil {
			return true, fmt.Errorf("renew login: %w", err)
		}
		// A different disclosure may have extended the login but not custody.
		// Returning to the original disclosure must not revive an expired grant.
		if _, err := tx.ExecContext(ctx, `UPDATE saves_authorizations SET expires_at=GREATEST(expires_at,$3)
			WHERE owner_did=$1 AND grant_session_id=$2 AND phase='active' AND expires_at>clock_timestamp()
			AND origin=$4 AND purpose=$5 AND consent_version=$6`,
			owner.String(), loginGrantPrefix+id, deadline, s.loginOrigin, SavesPurpose, s.loginConsentVersion); err != nil {
			return true, fmt.Errorf("renew saves custody: %w", err)
		}
	}
	sealed, err := s.login.seal(data, loginContext(owner, id))
	if err != nil {
		return true, fmt.Errorf("seal login rotation: %w", err)
	}
	var updated string
	if err := tx.QueryRowContext(ctx, `UPDATE saves_login_sessions SET sealed_session=$3,
		sealed_offer=CASE WHEN $4 THEN sealed_offer END WHERE did=$1 AND session_id=$2 RETURNING session_id`, owner.String(), id, sealed, eligible).Scan(&updated); err != nil {
		return true, fmt.Errorf("rotate login: %w", err)
	}
	return true, tx.Commit()
}

// A browser claim or verified mobile code is the only completion boundary.
// Failure of optional enrollment must not break the ordinary sign-in.
func (h *OAuthHandler) completeLogin(ctx context.Context, owner syntax.DID, id string) {
	if h.saves.mode() != savesOn {
		return
	}
	store, ok := h.saves.store.(*PostgresSavesAuthorizationStore)
	if !ok {
		return
	}
	var sealed []byte
	err := store.db.QueryRowContext(ctx, `SELECT sealed_offer FROM saves_login_sessions WHERE did=$1 AND session_id=$2 AND sealed_offer IS NOT NULL`, owner.String(), id).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	var offer loginOffer
	if err != nil || store.open(sealed, "login-offer:"+id, &offer) != nil || offer.Owner != owner || offer.Origin != h.instanceOrigin() || offer.Version != h.saves.consentVersion {
		slog.Warn("login offer unavailable")
		return
	}
	now := time.Now()
	grant := SavesAuthorization{
		State: id, Phase: SavesPhaseCandidate, OwnerDID: owner, SessionID: id,
		Origin: offer.Origin, Purpose: SavesPurpose, ConsentVersion: offer.Version,
		Generation: offer.Generation, SessionEpoch: 1, incarnation: offer.Incarnation,
		GrantSessionID: loginGrantPrefix + id, ConsentedAt: now, ExpiresAt: now.Add(time.Minute),
	}
	grant.verification = offer.Verification
	if err := store.SaveSavesAuthorization(ctx, grant); err != nil {
		slog.Warn("login grant no longer current")
		return
	}
	grant.Phase = SavesPhaseActive
	if err := store.UpdateSavesAuthorization(ctx, SavesPhaseCandidate, grant, func() bool { return h.saves.mode() == savesOn }); err != nil {
		slog.Warn("login grant not activated")
		return
	}
	select {
	case h.saves.discoveryWake <- struct{}{}:
	default:
	}
}
