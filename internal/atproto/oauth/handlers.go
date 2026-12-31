package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"Coves/internal/api/reqbody"

	coreerrors "Coves/internal/core/errors"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// mobileCallbackTemplate is the intermediate page shown after OAuth completes
// before redirecting to the mobile app via custom scheme.
// This prevents the browser from showing a stale PDS page after the redirect.
var mobileCallbackTemplate = template.Must(template.New("mobile_callback").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Login Complete - Coves</title>
  <meta http-equiv="refresh" content="1;url={{.DeepLink}}">
  <style>
    * { box-sizing: border-box; margin: 0; padding: 0; }
    body {
      font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
      background: #0B0F14;
      color: #e4e6e7;
      min-height: 100vh;
      display: flex;
      justify-content: center;
      align-items: center;
      padding: 24px;
    }
    .card {
      text-align: center;
      max-width: 320px;
    }
    .logo {
      width: 80px;
      height: 80px;
      margin: 0 auto 16px;
    }
    .checkmark {
      width: 64px;
      height: 64px;
      margin: 0 auto 24px;
      background: #FF6B35;
      border-radius: 50%;
      display: flex;
      align-items: center;
      justify-content: center;
      animation: scale-in 0.3s ease-out;
    }
    .checkmark svg {
      width: 32px;
      height: 32px;
      stroke: white;
      stroke-width: 3;
      fill: none;
    }
    @keyframes scale-in {
      0% { transform: scale(0); }
      50% { transform: scale(1.1); }
      100% { transform: scale(1); }
    }
    h1 {
      font-size: 24px;
      font-weight: 600;
      margin-bottom: 8px;
      color: #e4e6e7;
    }
    .subtitle {
      font-size: 16px;
      color: #B6C2D2;
      margin-bottom: 24px;
    }
    .handle {
      font-size: 14px;
      color: #7CB9E8;
      background: #1A1F26;
      padding: 8px 16px;
      border-radius: 8px;
      margin-bottom: 24px;
      display: inline-block;
    }
    .hint {
      font-size: 13px;
      color: #6B7280;
      line-height: 1.5;
    }
    .spinner {
      width: 20px;
      height: 20px;
      border: 2px solid #2A2F36;
      border-top-color: #FF6B35;
      border-radius: 50%;
      animation: spin 1s linear infinite;
      display: inline-block;
      vertical-align: middle;
      margin-right: 8px;
    }
    @keyframes spin {
      to { transform: rotate(360deg); }
    }
  </style>
</head>
<body>
  <div class="card">
    <div class="checkmark">
      <svg viewBox="0 0 24 24">
        <polyline points="20 6 9 17 4 12"></polyline>
      </svg>
    </div>
    <h1>Login Complete</h1>
    <p class="subtitle">
      <span class="spinner"></span>
      Returning to Coves...
    </p>
    {{if .Handle}}
    <div class="handle">@{{.Handle}}</div>
    {{end}}
    <p class="hint">If the app doesn't open automatically,<br>you can close this window.</p>
  </div>
  <script>
    // Redirect to app immediately
    window.location.href = {{.DeepLink}};
    // Try to close window after a delay
    setTimeout(function() {
      window.close();
    }, 1500);
  </script>
</body>
</html>
`))

// MobileOAuthStore interface for mobile-specific OAuth operations
// This extends the base OAuth store with mobile CSRF tracking
type MobileOAuthStore interface {
	SaveMobileOAuthData(ctx context.Context, state string, data MobileOAuthData) error
	GetMobileOAuthData(ctx context.Context, state string) (*MobileOAuthData, error)
}

// UserIndexer is the minimal interface for indexing users after OAuth login.
// This decouples the OAuth handler from the full UserService.
//
// IT ASKS FOR THE AUTHENTICATED METHOD, AND DELIBERATELY NOT FOR IndexUser.
// This callback is the erasure marker's only exit, because it is the only place
// that knows the account itself is present; the gated IndexUser would silently
// do nothing for exactly the accounts this path exists to restore. See
// users.ErasureMarkerStore for the full rationale.
type UserIndexer interface {
	// IndexAuthenticatedUser creates or updates a user in the local database
	// and clears any erasure marker, because the account has just proven who it
	// is. This is idempotent - calling it multiple times with the same DID is
	// safe.
	IndexAuthenticatedUser(ctx context.Context, did, handle, pdsURL string) error
}

// OAuthHandler handles OAuth-related HTTP endpoints
type OAuthHandler struct {
	client              *OAuthClient
	store               oauth.ClientAuthStore
	mobileStore         MobileOAuthStore    // For server-side CSRF validation
	mobileCodeStore     MobileAuthCodeStore // For one-time mobile authorization codes
	userIndexer         UserIndexer         // For indexing users after OAuth login
	devResolver         *DevHandleResolver  // For dev mode: resolve handles via local PDS
	devAuthResolver     *DevAuthResolver    // For dev mode: bypass HTTPS validation for localhost OAuth
	allowedRedirectURIs map[string]bool     // Combined allowlist for mobile + external OAuth clients
	// ensureProfileRecord writes the signed-in user's Coves profile record
	// after the login's identity has been indexed; nil when not configured.
	ensureProfileRecord func(ctx context.Context, did, sessionID string)
	// saves is the optional private saves authorization; nil when disabled.
	saves *savesAuthorization
	// Logout remains available even when enrollment is off.
	savesWithdrawal SavesWithdrawalStore
}

// profileRecordEnsureTimeout bounds the sign-in profile record hook, which
// runs inline before the callback answers.
const profileRecordEnsureTimeout = 3 * time.Second

// indexAuthenticatedIdentity indexes the account whose login just completed,
// and reports only the failure the caller must not shrug off.
//
// # WHICH FAILURES ARE SWALLOWED, AND THE ONE THAT IS NOT
//
// Indexing here is best-effort by design: a users row that failed to write is
// written by the next login or the next firehose event, so failing the login
// over it would lock somebody out of a working account for something that
// repairs itself.
//
// A marker that failed to clear is the exception, and it is why this is a
// method rather than a branch inlined at the call site. Nothing repairs it —
// the firehose path refuses erased DIDs by design, and this call is the
// marker's only exit — so the account would get a session, write posts, and
// have every one of them dropped, with the only record a log line on a server.
// A login that fails loudly is a better outcome than an account that silently
// publishes nothing.
//
// The two are told apart by errors.Is on a sentinel, which survives the
// wrapping that says which DID failed and why.
func (h *OAuthHandler) indexAuthenticatedIdentity(ctx context.Context, did, handle, pdsURL string) error {
	err := h.userIndexer.IndexAuthenticatedUser(ctx, did, handle, pdsURL)
	switch {
	case err == nil:
		slog.Info("indexed user after OAuth login", "did", did, "handle", handle)
		return nil

	case errors.Is(err, coreerrors.ErrReinstateFailed):
		slog.Error("refusing the login: this account was erased and its marker could not be cleared",
			"did", did, "handle", handle, "error", err)
		return err

	default:
		// Log but don't fail - user can still proceed with their session
		// They'll be indexed on next login or via Jetstream identity event
		slog.Warn("failed to index user after OAuth login",
			"did", did, "handle", handle, "error", err)
		return nil
	}
}

// OAuthHandlerOption is a functional option for configuring OAuthHandler
type OAuthHandlerOption func(*OAuthHandler)

// WithUserIndexer sets the user indexer for indexing users after OAuth login.
// When set, users are automatically indexed into the local database after successful authentication.
func WithUserIndexer(indexer UserIndexer) OAuthHandlerOption {
	return func(h *OAuthHandler) {
		h.userIndexer = indexer
	}
}

// WithProfileRecordEnsurer sets the hook that writes the signed-in user's
// Coves profile record after the login's identity has been indexed.
func WithProfileRecordEnsurer(ensure func(ctx context.Context, did, sessionID string)) OAuthHandlerOption {
	return func(h *OAuthHandler) {
		h.ensureProfileRecord = ensure
	}
}

// NewOAuthHandler creates a new OAuth handler
func NewOAuthHandler(client *OAuthClient, store oauth.ClientAuthStore, opts ...OAuthHandlerOption) *OAuthHandler {
	handler := &OAuthHandler{
		client:              client,
		store:               store,
		allowedRedirectURIs: BuildAllowedRedirectURIs(),
	}

	// Apply functional options
	for _, opt := range opts {
		opt(handler)
	}

	// Check if the store implements MobileOAuthStore for server-side CSRF
	if mobileStore, ok := store.(MobileOAuthStore); ok {
		handler.mobileStore = mobileStore
	}
	if codeStore, ok := store.(MobileAuthCodeStore); ok {
		handler.mobileCodeStore = codeStore
	}

	// In dev mode, create resolvers for local PDS/PLC
	// This is needed because:
	// 1. Local handles (e.g., user.local.coves.dev) can't be resolved via DNS/HTTP
	// 2. Indigo's OAuth library requires HTTPS, which localhost doesn't have
	if client.Config.DevMode {
		if client.Config.PDSURL != "" {
			handler.devResolver = NewDevHandleResolver(client.Config.PDSURL, client.Config.AllowPrivateIPs)
			slog.Info("dev mode: handle resolution via local PDS enabled", "pds_url", client.Config.PDSURL)
		}
		// Create dev auth resolver to bypass HTTPS validation (pass PDS URL for handle resolution)
		handler.devAuthResolver = NewDevAuthResolver(client.Config.PDSURL, client.Config.AllowPrivateIPs)
		slog.Info("dev mode: localhost OAuth auth resolver enabled", "pds_url", client.Config.PDSURL)
	}

	return handler
}

// isAllowedRedirectURI checks if a redirect URI is in the configured allowlist.
// This includes both the base mobile redirect URIs and any configured external client URIs.
//
// SECURITY: Uses exact string matching - no wildcards or pattern matching.
// The URI must match exactly as configured in the allowlist.
func (h *OAuthHandler) isAllowedRedirectURI(redirectURI string) bool {
	return h.allowedRedirectURIs[redirectURI]
}

// HandleClientMetadata serves the OAuth client metadata document
// GET /oauth-client-metadata.json
func (h *OAuthHandler) HandleClientMetadata(w http.ResponseWriter, r *http.Request) {
	metadata := h.client.ClientMetadata()
	// One client ID declares the union; only eligible logins request it.
	metadata.Scope = strings.Join(h.declaredScopes(), " ")

	// Validate metadata before returning (skip in dev mode - localhost doesn't need https validation)
	if !h.client.Config.DevMode {
		if err := metadata.Validate(h.client.ClientApp.Config.ClientID); err != nil {
			slog.Error("client metadata validation failed", "error", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(metadata); err != nil {
		slog.Error("failed to encode client metadata", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
}

// HandleClientJWKS serves the OAuth client public keys (JWKS)
// GET /oauth-client-keys.json
// This endpoint is only relevant for confidential clients; public clients don't have keys.
func (h *OAuthHandler) HandleClientJWKS(w http.ResponseWriter, r *http.Request) {
	jwks := h.client.ClientApp.Config.PublicJWKS()

	// Encode to buffer first to avoid setting headers on a response that may fail mid-write.
	// If encoding fails after headers are set, clients receive Content-Type: application/json
	// but an HTML error body, causing parsing failures.
	data, err := json.Marshal(jwks)
	if err != nil {
		slog.Error("failed to encode client JWKS", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	if _, err := w.Write(data); err != nil {
		slog.Error("failed to write client JWKS response", "error", err)
		// Headers already sent, can't change response at this point
	}
}

// HandleLogin starts the OAuth flow (web version)
// GET /oauth/login?handle=user.bsky.social&redirect=/saved
// redirect must be a local path; it is bound to the pending browser transaction.
func (h *OAuthHandler) HandleLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Get handle or DID from query params
	identifier := r.URL.Query().Get("handle")
	if identifier == "" {
		identifier = r.URL.Query().Get("did")
	}
	if identifier == "" {
		http.Error(w, "missing handle or did parameter", http.StatusBadRequest)
		return
	}

	data := WebOAuthData{ReturnURL: safeWebReturnURL(r.URL.Query().Get("redirect")), ExpiresAt: time.Now().Add(webOAuthLifetime)}
	// Seed the return destination first so every failure below, including a
	// misconfigured origin or an entropy failure, preserves the retry
	// destination; replace it with the bound data once the nonce exists.
	ctx = context.WithValue(ctx, webFlowContextKey{}, data)
	r = r.WithContext(ctx)

	// Indigo reports a malformed identifier with an untyped error, so validate
	// the user's input here to classify it (and never log its text).
	if !strings.HasPrefix(identifier, "https://") {
		if _, parseErr := syntax.ParseAtIdentifier(identifier); parseErr != nil {
			logOAuthFailure(ctx, "login_start", fmt.Errorf("%w: %w", ErrLoginIdentifierInvalid, parseErr))
			h.webErrorRedirect(w, r, "invalid_request")
			return
		}
	}

	// The host-only browser binding must be created on the configured callback
	// origin. Dev URLs can be reached under several local hostnames, so dev
	// canonicalizes; production only warns, because a mismatched Host means the
	// binding cookie will never reach the callback.
	publicURL, err := url.Parse(h.client.Config.PublicURL)
	if err == nil && (publicURL.Host == "" || (publicURL.Scheme != "http" && publicURL.Scheme != "https")) {
		err = errors.New("configured public URL must be an absolute http or https URL")
	}
	if h.client.Config.DevMode && err != nil {
		logOAuthFailure(ctx, "login_start", err)
		h.webErrorRedirect(w, r, "server_error")
		return
	}
	if err == nil && r.Host != publicURL.Host {
		slog.Warn("web OAuth login host differs from configured public URL", "operation", "login_start", "category", "host")
		if h.client.Config.DevMode {
			target := publicURL.ResolveReference(&url.URL{Path: "/oauth/login"})
			query := url.Values{"handle": {identifier}, "redirect": {data.ReturnURL}}
			target.RawQuery = query.Encode()
			http.Redirect(w, r, target.String(), http.StatusFound)
			return
		}
	}

	nonce, err := generateCSRFToken()
	if err != nil {
		h.webErrorRedirect(w, r, "server_error")
		return
	}
	data.BrowserNonce = nonce
	ctx = context.WithValue(ctx, webFlowContextKey{}, data)
	r = r.WithContext(ctx)

	receipt := &webPersistenceReceipt{err: errors.New("web OAuth binding was not persisted")}
	ctx = context.WithValue(ctx, webPersistenceContextKey{}, receipt)
	r = r.WithContext(ctx)
	var redirectURL string
	if h.devAuthResolver != nil {
		redirectURL, err = h.devAuthResolver.StartDevAuthFlow(ctx, h.client, identifier, h.client.ClientApp.Dir)
	} else {
		redirectURL, err = h.startLogin(ctx, identifier, true)
	}
	if err != nil || receipt.err != nil {
		failure := err
		if failure == nil {
			failure = receipt.err
		}
		logOAuthFailure(ctx, "login_start", failure)
		// An identifier that does not resolve is the user's to fix; everything
		// else is ours.
		if isIdentityResolutionFailure(failure) {
			h.webErrorRedirect(w, r, "invalid_request")
			return
		}
		h.webErrorRedirect(w, r, "server_error")
		return
	}
	http.SetCookie(w, newWebBindingCookie(nonce, !h.client.Config.DevMode))
	http.Redirect(w, r, redirectURL, http.StatusFound)
}

// HandleMobileLogin starts the OAuth flow for mobile apps
// GET /oauth/mobile/login?handle=user.bsky.social&redirect_uri=coves-app://callback
func (h *OAuthHandler) HandleMobileLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// DEV MODE: Redirect localhost to 127.0.0.1 for cookie consistency
	// The OAuth callback URL uses 127.0.0.1 (per RFC 8252), so cookies must be set
	// on 127.0.0.1. If user calls localhost, redirect to 127.0.0.1 first.
	if h.client.Config.DevMode && strings.Contains(r.Host, "localhost") {
		// Use the configured PublicURL host for consistency
		redirectURL := h.client.Config.PublicURL + r.URL.RequestURI()
		slog.Info("dev mode: redirecting localhost to PublicURL host for cookie consistency",
			"from", r.Host, "to", h.client.Config.PublicURL)
		http.Redirect(w, r, redirectURL, http.StatusFound)
		return
	}

	// Get handle or DID from query params
	identifier := r.URL.Query().Get("handle")
	if identifier == "" {
		identifier = r.URL.Query().Get("did")
	}
	if identifier == "" {
		http.Error(w, "missing handle or did parameter", http.StatusBadRequest)
		return
	}

	// Get mobile redirect URI (deep link)
	mobileRedirectURI := r.URL.Query().Get("redirect_uri")
	if mobileRedirectURI == "" {
		http.Error(w, "missing redirect_uri parameter", http.StatusBadRequest)
		return
	}

	// SECURITY FIX 1: Validate redirect_uri against allowlist
	// Uses configurable allowlist that includes both mobile deep links and external client URIs
	if !h.isAllowedRedirectURI(mobileRedirectURI) {
		slog.Warn("rejected unauthorized redirect URI", "scheme", extractScheme(mobileRedirectURI))
		http.Error(w, "invalid redirect_uri: not in allowlist", http.StatusBadRequest)
		return
	}

	// A login carrying any of the challenge parameters is a challenge flow and
	// must carry all three, well formed. It never falls back to legacy token
	// delivery; a login with none of them is a legacy flow.
	// r.URL.Query() silently drops pairs it cannot parse, which would turn a
	// challenge login into a legacy one; a malformed query is rejected instead,
	// without a state since none of it can be trusted.
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		slog.Warn("mobile login rejected: malformed query")
		redirectMobileLoginError(w, r, mobileRedirectURI, "invalid_request", "")
		return
	}
	codeChallenge, appState, challengeOK := parseMobileChallengeParameters(query)
	if !challengeOK {
		redirectMobileLoginError(w, r, mobileRedirectURI, "invalid_request", appState)
		return
	}

	// SECURITY: Verify store is properly configured for mobile OAuth
	// A plain PostgresOAuthStore implements MobileOAuthStore (has Save/GetMobileOAuthData),
	// but without the MobileAwareStoreWrapper, SaveMobileOAuthData is never called during
	// StartAuthFlow, so server-side CSRF data is never stored. This causes mobile callbacks
	// to silently fall back to web flow. Fail fast here instead of silent breakage.
	if _, ok := h.store.(MobileAwareClientStore); !ok {
		slog.Error("mobile OAuth not supported: store is not wrapped with MobileAwareStoreWrapper",
			"store_type", fmt.Sprintf("%T", h.store))
		http.Error(w, "mobile OAuth not configured on this server", http.StatusInternalServerError)
		return
	}

	// SECURITY FIX 2: Generate CSRF token
	csrfToken, err := generateCSRFToken()
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	// SECURITY FIX 4: Store CSRF server-side tied to OAuth state
	// Add mobile data to context so the store wrapper can capture it when
	// SaveAuthRequestInfo is called by the login start.
	// This is necessary because PAR redirects don't include the state in the URL,
	// so we can't extract it after the login start returns.
	mobileCtx := ContextWithMobileFlowData(ctx, MobileOAuthData{
		CSRFToken:     csrfToken,
		RedirectURI:   mobileRedirectURI,
		CodeChallenge: codeChallenge,
		AppState:      appState,
	})

	var redirectURL string

	// DEV MODE: Use custom OAuth flow that bypasses HTTPS validation
	// This is needed because:
	// 1. Local handles can't be resolved via DNS/HTTP well-known
	// 2. Indigo's OAuth library requires HTTPS for auth servers
	if h.devAuthResolver != nil {
		slog.Info("dev mode: using localhost OAuth flow for mobile", "identifier", identifier)
		redirectURL, err = h.devAuthResolver.StartDevAuthFlow(mobileCtx, h.client, identifier, h.client.ClientApp.Dir)
		if err != nil {
			slog.Error("dev mode: failed to start OAuth flow", "error", err, "identifier", identifier)
			http.Error(w, fmt.Sprintf("failed to start OAuth flow: %v", err), http.StatusBadRequest)
			return
		}
	} else {
		// Production mode: use standard indigo OAuth flow
		receipt := &webPersistenceReceipt{err: errors.New("mobile OAuth binding was not persisted")}
		mobileCtx = context.WithValue(mobileCtx, webPersistenceContextKey{}, receipt)
		redirectURL, err = h.startLogin(mobileCtx, identifier, codeChallenge != "")
		if err != nil {
			logOAuthFailure(ctx, "mobile_login_start", err)
			http.Error(w, "failed to start OAuth flow", http.StatusBadRequest)
			return
		}
		if receipt.err != nil {
			logOAuthFailure(ctx, "mobile_login_start", receipt.err)
			http.Error(w, "failed to start OAuth flow", http.StatusInternalServerError)
			return
		}
	}

	// Log mobile OAuth flow initiation (sanitized - no full URLs or sensitive params)
	slog.Info("redirecting to PDS for mobile OAuth", "identifier", identifier)

	// SECURITY FIX 2: Store CSRF token in cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_csrf",
		Value:    csrfToken,
		Path:     "/oauth",
		MaxAge:   600, // 10 minutes
		HttpOnly: true,
		Secure:   !h.client.Config.DevMode,
		SameSite: http.SameSiteLaxMode,
	})

	// SECURITY FIX 3: Generate binding token to tie CSRF token + mobile redirect to this OAuth flow
	// This prevents session fixation attacks where an attacker plants a mobile_redirect_uri
	// cookie, then the user does a web login, and credentials get sent to attacker's deep link.
	// The binding includes the CSRF token so we validate its VALUE (not just presence) on callback.
	mobileBinding := generateMobileRedirectBinding(csrfToken, mobileRedirectURI)

	// Set cookie with mobile redirect URI for use in callback
	http.SetCookie(w, &http.Cookie{
		Name:     "mobile_redirect_uri",
		Value:    url.QueryEscape(mobileRedirectURI),
		Path:     "/oauth",
		HttpOnly: true,
		Secure:   !h.client.Config.DevMode,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600, // 10 minutes
	})

	// Set binding cookie to validate mobile redirect in callback
	http.SetCookie(w, &http.Cookie{
		Name:     "mobile_redirect_binding",
		Value:    mobileBinding,
		Path:     "/oauth",
		HttpOnly: true,
		Secure:   !h.client.Config.DevMode,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600, // 10 minutes
	})

	// Redirect to PDS
	http.Redirect(w, r, redirectURL, http.StatusFound)
}

// HandleCallback handles the OAuth callback from the PDS
// GET /oauth/callback?code=...&state=...&iss=...
func (h *OAuthHandler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// IMPORTANT: Look up mobile CSRF data BEFORE ProcessCallback
	// ProcessCallback deletes the oauth_requests row, so we must retrieve mobile data first.
	// Both the success path and the error paths below consume this result (all of
	// them tolerate a nil result). The lookup is unconditional whenever we have a
	// state and a mobile store - NOT gated on the mobile cookies - so mobile flows
	// are recognized from server-side data even when the browser dropped cookies,
	// and so we can distinguish real callbacks from forged ones.
	var serverMobileData *MobileOAuthData
	var mobileDataLookupErr error
	stateRowExists := false
	oauthState := r.URL.Query().Get("state")

	// Cookie presence is tracked for observability only - the server-side data,
	// keyed by the OAuth state, is what qualifies a mobile flow.
	mobileRedirectCookie, _ := r.Cookie("mobile_redirect_uri")
	hadMobileCookie := mobileRedirectCookie != nil && mobileRedirectCookie.Value != ""

	if h.mobileStore != nil && oauthState != "" {
		serverMobileData, mobileDataLookupErr = h.mobileStore.GetMobileOAuthData(ctx, oauthState)
		switch {
		case mobileDataLookupErr == nil:
			// A pending oauth_requests row exists for this state.
			// serverMobileData is nil for web flows, non-nil for mobile flows.
			stateRowExists = true
		case errors.Is(mobileDataLookupErr, ErrAuthRequestNotFound):
			// No pending auth request for this state - expected for forged or
			// expired callbacks. Not a lookup failure.
			mobileDataLookupErr = nil
		}
	}

	// Classification comes from persisted mobile data, never browser cookies.
	if mobileDataLookupErr != nil {
		logOAuthFailure(ctx, "mobile_lookup", mobileDataLookupErr)
		h.webErrorRedirect(w, r, "server_error")
		return
	}
	// Reject unknown states before claiming a browser binding or exchanging a code.
	if oauthState != "" && !stateRowExists {
		if h.mobileStore == nil {
			info, err := h.store.GetAuthRequestInfo(ctx, oauthState)
			stateRowExists = err == nil && info != nil && info.State == oauthState
		}
		if !stateRowExists {
			h.webErrorRedirect(w, r, "invalid_request")
			return
		}
	}
	if serverMobileData == nil {
		cookie, cookieErr := r.Cookie(webOAuthCookieName)
		webStore, supportsWeb := h.store.(WebOAuthStore)
		if cookieErr != nil || cookie.Value == "" || oauthState == "" {
			category := "cookie"
			if oauthState == "" {
				category = "state"
			}
			slog.Warn("web OAuth callback rejected", "operation", "binding_claim", "category", category)
			h.webErrorRedirect(w, r, "invalid_request")
			return
		}
		if !supportsWeb {
			slog.Error("web OAuth store unavailable", "operation", "binding_claim", "category", "store")
			h.webErrorRedirect(w, r, "server_error")
			return
		}
		data, claimErr := webStore.ClaimWebOAuthData(ctx, oauthState, cookie.Value)
		if errors.Is(claimErr, ErrAuthRequestNotFound) {
			slog.Warn("web OAuth binding rejected", "operation", "binding_claim", "category", "binding")
			h.webErrorRedirect(w, r, "invalid_request")
			return
		}
		if claimErr != nil || data == nil {
			logOAuthFailure(ctx, "binding_claim", claimErr)
			h.webErrorRedirect(w, r, "server_error")
			return
		}
		ctx = context.WithValue(ctx, webFlowContextKey{}, *data)
		ctx = context.WithValue(ctx, claimedWebFlowContextKey{}, *data)
		r = r.WithContext(ctx)
		http.SetCookie(w, expiredWebBindingCookie(!h.client.Config.DevMode))
	}

	// Authorization server errors (user cancelled/denied, expired request, ...)
	// arrive as ?error=...&error_description=... instead of a code. Send the
	// user back to the client instead of stranding them on a raw error page.
	//
	// SECURITY: this endpoint is reachable via cross-site GET riding the
	// victim's SameSite=Lax cookies, with attacker-chosen error params. So the
	// error is only honored when the state param correlates with a pending
	// oauth_requests row (mirroring indigo's ProcessCallback, which validates
	// state before looking at error), and the outgoing code is clamped to a
	// known OAuth error code.
	if asError := r.URL.Query().Get("error"); asError != "" {
		rawDesc := r.URL.Query().Get("error_description")
		errCode, errDesc := clampOAuthError(asError, rawDesc)
		slog.Info("OAuth callback returned authorization server error",
			"code", errCode)

		// (a) Forged or expired: no state, or no pending auth request for it.
		// Do NOT clear mobile cookies (a forged request must not kill an
		// in-flight login) and do NOT redirect into the app.
		if oauthState == "" || (h.mobileStore != nil && !stateRowExists) {
			slog.Warn("OAuth callback error without matching pending auth request - possible forged callback",
				"code", errCode, "state_present", oauthState != "", "had_mobile_cookie", hadMobileCookie)
			h.webErrorRedirect(w, r, "invalid_request")
			return
		}

		// (b) Pending row with server-stored mobile redirect data: deliver the
		// error into the app (allowlist-checked, clears mobile cookies).
		if h.redirectMobileError(w, r, serverMobileData, errCode, errDesc) {
			return
		}

		// (c) Pending row without mobile data (web flow), or no mobile store to
		// correlate against: end the flow on the web side, not a raw text page.
		slog.Info("returning OAuth error to web client",
			"code", errCode, "had_mobile_cookie", hadMobileCookie)
		clearMobileCookies(w)
		h.webErrorRedirect(w, r, errCode)
		return
	}

	// Process the callback (this deletes the oauth_requests row)
	callbackCtx := context.WithValue(ctx, loginCallbackKey{}, &loginRequest{policy: h.saves})
	sessData, err := h.client.ClientApp.ProcessCallback(callbackCtx, r.URL.Query())
	if err != nil {
		logOAuthFailure(ctx, "callback", err)
		// Give mobile flows closure in the app rather than a dead-end page.
		// Details stay in the server log; the client only gets a generic code.
		if h.redirectMobileError(w, r, serverMobileData, "server_error", "OAuth callback failed") {
			return
		}
		slog.Info("returning OAuth error to web client",
			"code", "server_error", "had_mobile_cookie", hadMobileCookie)
		clearMobileCookies(w)
		h.webErrorRedirect(w, r, "server_error")
		return
	}

	// Ensure sessData is not nil before using it
	if sessData == nil {
		slog.Error("OAuth callback returned nil session data")
		if !h.redirectMobileError(w, r, serverMobileData, "server_error", "OAuth callback failed") {
			h.webErrorRedirect(w, r, "server_error")
		}
		return
	}

	// Validate that critical scopes were granted by the authorization server.
	// Log warnings for missing scopes but don't fail auth - users can still use limited functionality.
	criticalScopes := []string{"atproto", "blob:*/*"}
	for _, required := range criticalScopes {
		if !scopesContain(sessData.Scopes, required) {
			slog.Warn("OAuth callback: critical scope not granted",
				"did", sessData.AccountDID,
				"missing_scope", required,
				"granted_scopes", sessData.Scopes)
		}
	}

	// Bidirectional handle verification: ensure the DID actually controls a valid handle
	// This prevents impersonation via compromised PDS that issues tokens with invalid handle mappings
	// Per AT Protocol spec: "Bidirectional verification required; confirm DID document claims handle"
	// verifiedHandle stores the successfully verified handle for use in mobile callback
	// verifiedIdent stores the identity for reuse (PDS URL extraction, etc.)
	verifiedHandle := ""
	var verifiedIdent *identity.Identity
	if h.client.ClientApp.Dir != nil {
		ident, err := h.client.ClientApp.Dir.LookupDID(ctx, sessData.AccountDID)
		if err != nil {
			// Directory lookup failed - this is a hard error for security
			slog.Error("OAuth callback: DID lookup failed during handle verification",
				"did", sessData.AccountDID, "error", err)
			if !h.redirectMobileError(w, r, serverMobileData, "server_error", "OAuth callback failed") {
				h.webErrorRedirect(w, r, "server_error")
			}
			return
		}

		// Check if the handle is the special "handle.invalid" value
		// This indicates that bidirectional verification failed (DID->handle->DID roundtrip failed)
		if ident.Handle.String() == "handle.invalid" {
			// DEV MODE: For local handles, verify via PDS instead of DNS/HTTP
			// Local handles like "user.local.coves.dev" can't be resolved via DNS
			if h.devResolver != nil {
				// Get the handle from DID document (alsoKnownAs)
				declaredHandle := ""
				if len(ident.AlsoKnownAs) > 0 {
					// Extract handle from at:// URI
					for _, aka := range ident.AlsoKnownAs {
						if len(aka) > 5 && aka[:5] == "at://" {
							declaredHandle = aka[5:]
							break
						}
					}
				}

				if declaredHandle != "" {
					// Verify handle via PDS
					resolvedDID, err := h.devResolver.ResolveHandle(ctx, declaredHandle)
					if err == nil && resolvedDID == sessData.AccountDID.String() {
						slog.Info("OAuth callback successful (dev mode: handle verified via PDS)",
							"did", sessData.AccountDID, "handle", declaredHandle)
						verifiedHandle = declaredHandle
						verifiedIdent = ident // Reuse the identity for PDS URL extraction
						goto handleVerificationPassed
					}
					slog.Warn("dev mode: PDS handle verification failed",
						"did", sessData.AccountDID, "handle", declaredHandle,
						"resolved_did", resolvedDID, "error", err)
				}
			}

			slog.Warn("OAuth callback: bidirectional handle verification failed",
				"did", sessData.AccountDID,
				"handle", "handle.invalid",
				"reason", "DID document claims a handle that doesn't resolve back to this DID")
			if !h.redirectMobileError(w, r, serverMobileData, "server_error", "OAuth callback failed") {
				h.webErrorRedirect(w, r, "server_error")
			}
			return
		}

		// Success: handle is valid and bidirectionally verified
		slog.Info("OAuth callback successful", "did", sessData.AccountDID, "handle", ident.Handle)
		verifiedHandle = ident.Handle.String()
		verifiedIdent = ident
	} else {
		// No directory client available - log warning but proceed
		// This should only happen in testing scenarios
		slog.Warn("OAuth callback: directory client not available, skipping handle verification",
			"did", sessData.AccountDID)
		slog.Info("OAuth callback successful (no handle verification)", "did", sessData.AccountDID)
	}
handleVerificationPassed:

	// Index user in local database after successful OAuth login
	// This ensures users are available for profile lookups immediately after authentication
	//
	// This call is also the erasure marker's only exit: an account that was
	// deleted and logs in again is reinstated here and nowhere else. Nothing
	// else will do it later — the firehose path refuses erased DIDs by design —
	// so when the reinstatement fails the login fails with it, rather than
	// handing the account a session it cannot publish through.
	if h.userIndexer != nil && verifiedHandle != "" && verifiedIdent != nil {
		pdsURL := verifiedIdent.PDSEndpoint()
		if pdsURL == "" {
			// No PDS URL available - skip indexing, user will be indexed on next login
			// We don't fallback to bsky.social since not all users are on Bluesky
			slog.Warn("skipping user indexing: no PDS URL in identity",
				"did", sessData.AccountDID, "handle", verifiedHandle)
		} else if indexErr := h.indexAuthenticatedIdentity(ctx, sessData.AccountDID.String(), verifiedHandle, pdsURL); indexErr != nil {
			// The same ending as any other server-side failure in this callback:
			// mobile flows get closure inside the app, web flows a redirect, and
			// no session is issued either way. Details stay in the server log.
			if h.redirectMobileError(w, r, serverMobileData, "server_error", "Account could not be restored") {
				return
			}
			slog.Info("returning OAuth error to web client",
				"code", "server_error", "had_mobile_cookie", hadMobileCookie)
			clearMobileCookies(w)
			h.webErrorRedirect(w, r, "server_error")
			return
		} else if h.ensureProfileRecord != nil {
			// Best effort and bounded: the hook logs its own failures, and a
			// stalled PDS must not hold the login past the deadline.
			ensureCtx, cancelEnsure := context.WithTimeout(context.WithoutCancel(ctx), profileRecordEnsureTimeout)
			h.ensureProfileRecord(ensureCtx, sessData.AccountDID.String(), sessData.SessionID)
			cancelEnsure()
		}
	}

	// Server data classifies mobile flows; cookies must also prove the browser binding.
	mobileRedirect, err := r.Cookie("mobile_redirect_uri")
	if serverMobileData != nil && err == nil && mobileRedirect.Value != "" {
		// SECURITY FIX 2: Validate CSRF token for mobile callback
		csrfCookie, err := r.Cookie("oauth_csrf")
		if err != nil {
			slog.Warn("mobile callback missing CSRF token")
			clearMobileCookies(w)
			http.Error(w, "invalid request: missing CSRF token", http.StatusForbidden)
			return
		}

		// SECURITY FIX 3: Validate mobile redirect binding
		// This prevents session fixation attacks where an attacker plants a mobile_redirect_uri
		// cookie, then the user does a web login, and credentials get sent to attacker's deep link
		bindingCookie, err := r.Cookie("mobile_redirect_binding")
		if err != nil {
			slog.Warn("mobile callback missing redirect binding - possible attack attempt")
			clearMobileCookies(w)
			http.Error(w, "invalid request: missing redirect binding", http.StatusForbidden)
			return
		}

		// Decode the mobile redirect URI to validate binding
		mobileRedirectURI, err := url.QueryUnescape(mobileRedirect.Value)
		if err != nil {
			slog.Error("failed to decode mobile redirect URI", "error", err)
			clearMobileCookies(w)
			http.Error(w, "invalid mobile redirect URI", http.StatusBadRequest)
			return
		}

		// Validate that the binding matches both the CSRF token AND redirect URI
		// This is the actual CSRF validation - we verify the token VALUE by checking
		// that hash(csrfToken + redirectURI) == binding. This prevents:
		// 1. CSRF attacks: attacker can't forge binding without knowing CSRF token
		// 2. Session fixation: cookies must all originate from the same /oauth/mobile/login request
		if !validateMobileRedirectBinding(csrfCookie.Value, mobileRedirectURI, bindingCookie.Value) {
			slog.Warn("mobile redirect binding/CSRF validation failed - possible attack attempt",
				"expected_scheme", extractScheme(mobileRedirectURI))
			clearMobileCookies(w)
			// Fail closed: treat as web flow instead of mobile
			h.handleWebCallback(w, r, sessData)
			return
		}

		// SECURITY FIX 4: Validate CSRF cookie against server-side state
		// This compares the cookie CSRF against a value tied to the OAuth state parameter
		// (which comes back through the OAuth response), satisfying the requirement to
		// validate against server-side state rather than only against other cookies.
		//
		// This branch runs only when persisted mobile data classified the flow,
		// so attacker-planted mobile cookies on a web-started state never reach
		// it. Cookies that disagree with the persisted data fall through to
		// handleWebCallback, which rejects any completion the web flow did not
		// claim and discards the session Indigo just persisted.
		//
		// NOTE: serverMobileData was fetched BEFORE ProcessCallback (which deletes the row)
		// at the top of this function. We use the pre-fetched result here.
		if h.mobileStore != nil && oauthState != "" {
			// Validate that the persisted mobile data matches the cookies
			if !constantTimeCompare(csrfCookie.Value, serverMobileData.CSRFToken) {
				slog.Warn("mobile callback CSRF mismatch: cookie differs from server-side state",
					"state", oauthState)
				clearMobileCookies(w)
				h.handleWebCallback(w, r, sessData)
				return
			}
			if serverMobileData.RedirectURI != mobileRedirectURI {
				slog.Warn("mobile callback redirect URI mismatch: cookie differs from server-side state",
					"cookie_uri", extractScheme(mobileRedirectURI),
					"server_uri", extractScheme(serverMobileData.RedirectURI))
				clearMobileCookies(w)
				h.handleWebCallback(w, r, sessData)
				return
			}
			slog.Debug("server-side CSRF validation passed", "state", oauthState)
		} else if h.mobileStore != nil {
			// mobileStore exists but no state in query - shouldn't happen with valid OAuth
			slog.Warn("mobile cookies present but no OAuth state in callback - using web flow")
			clearMobileCookies(w)
			h.handleWebCallback(w, r, sessData)
			return
		}
		// Note: if h.mobileStore is nil (e.g., in tests), we fall back to cookie-only validation

		// All security checks passed - proceed with mobile flow
		// Mobile flow: seal the session and redirect to deep link
		h.handleMobileCallback(w, r, sessData, serverMobileData, mobileRedirect.Value, verifiedHandle)
		return
	}

	// Web flow: set session cookie
	h.handleWebCallback(w, r, sessData)
}

// handleWebCallback handles the web OAuth callback flow
func (h *OAuthHandler) handleWebCallback(w http.ResponseWriter, r *http.Request, sessData *oauth.ClientSessionData) {
	if _, claimed := r.Context().Value(claimedWebFlowContextKey{}).(WebOAuthData); !claimed {
		// Indigo already persisted this session during ProcessCallback. A
		// completion no web browser claimed must not leave those tokens behind.
		slog.Warn("web OAuth completion rejected without a claimed browser binding", "operation", "callback", "category", "binding")
		if err := h.store.DeleteSession(r.Context(), sessData.AccountDID, sessData.SessionID); err != nil {
			logOAuthFailure(r.Context(), "callback", err)
		}
		h.webErrorRedirect(w, r, "invalid_request")
		return
	}
	// Use sealed tokens for web flow (same as mobile) per atProto OAuth spec:
	// "Access and refresh tokens should never be copied or shared across end devices.
	// They should not be stored in session cookies."

	// Seal the session data using AES-GCM encryption
	sealedToken, err := h.client.SealSession(
		sessData.AccountDID.String(),
		sessData.SessionID,
		h.client.Config.SealedTokenTTL,
	)
	if err != nil {
		slog.Error("failed to seal session for web", "error", err)
		h.webErrorRedirect(w, r, "server_error")
		return
	}

	h.completeLogin(r.Context(), sessData.AccountDID, sessData.SessionID)
	http.SetCookie(w, &http.Cookie{
		Name:     "coves_session",
		Value:    sealedToken,
		Path:     "/",
		HttpOnly: true,
		Secure:   !h.client.Config.DevMode,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(h.client.Config.SealedTokenTTL.Seconds()),
	})

	// Clear all mobile cookies if they exist (defense in depth)
	clearMobileCookies(w)

	data, _ := r.Context().Value(webFlowContextKey{}).(WebOAuthData)
	redirectURL := safeWebReturnURL(data.ReturnURL)
	http.Redirect(w, r, redirectURL, http.StatusFound)
}

// oauthErrorCodes are the RFC 6749 / OIDC authorization error codes we allow
// to flow through to clients. Anything else is collapsed to server_error so
// attacker-chosen strings never reach the app or the web frontend.
var oauthErrorCodes = map[string]bool{
	"access_denied":             true,
	"invalid_request":           true,
	"unauthorized_client":       true,
	"server_error":              true,
	"temporarily_unavailable":   true,
	"invalid_scope":             true,
	"unsupported_response_type": true,
	"login_required":            true,
	"interaction_required":      true,
}

// clampOAuthError restricts an authorization server error to a known OAuth
// error code. Unknown codes become server_error, and the (equally untrusted)
// description is dropped with them.
func clampOAuthError(code, description string) (string, string) {
	if oauthErrorCodes[code] {
		return code, description
	}
	return "server_error", ""
}

// webErrorRedirect returns a known error and revalidated saved destination to
// the login page. It never clears cookies: an invalid callback may belong to
// a different attempt than the browser's active transaction.
func (h *OAuthHandler) webErrorRedirect(w http.ResponseWriter, r *http.Request, errCode string) {
	code, _ := clampOAuthError(errCode, "")
	data, _ := r.Context().Value(webFlowContextKey{}).(WebOAuthData)
	target := "/login?" + url.Values{"error": {code}, "redirect": {safeWebReturnURL(data.ReturnURL)}}.Encode()
	if !h.client.Config.DevMode {
		target = h.client.Config.PublicURL + target
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// redirectMobileError sends an OAuth error outcome (user denied consent,
// cancelled sign-in, failed code exchange, ...) back to the mobile app's
// redirect URI as ?error=...&error_description=..., so the user lands in the
// app instead of on a raw error page at the AppView callback URL.
//
// The flow is qualified by SERVER-SIDE data: serverMobileData is the mobile
// redirect information stored (keyed by the OAuth state) when
// /oauth/mobile/login started the flow, and its redirect URI is the only
// redirect target. Cookies are a secondary binding check, not a prerequisite:
// when both the CSRF and binding cookies are present the binding must
// validate; a partial pair fails closed; when both are absent the
// server-stored data alone is sufficient. Whatever URI is used must pass the
// redirect URI allowlist.
//
// Returns false when this is not a qualified mobile flow - the caller must
// then handle the error itself (cookies are left untouched). On a successful
// redirect the mobile cookies are cleared. No tokens are involved on this
// path - the redirect carries only an OAuth error code — either the one the
// authorization server returned or a generic server_error — never internal
// details or tokens.
func (h *OAuthHandler) redirectMobileError(w http.ResponseWriter, r *http.Request, serverMobileData *MobileOAuthData, errCode, errDesc string) bool {
	// Clamp defensively so no caller can leak an unknown code into the app.
	errCode, errDesc = clampOAuthError(errCode, errDesc)

	// Server-stored redirect data is the primary (and only) qualification and
	// target; it cannot have been planted via cross-site cookie writes.
	if serverMobileData == nil || serverMobileData.RedirectURI == "" {
		return false
	}
	redirectURI := serverMobileData.RedirectURI

	// Observability: a redirect cookie that fails decoding is suspicious even
	// though the server-stored URI is what we redirect to.
	if cookie, cookieErr := r.Cookie("mobile_redirect_uri"); cookieErr == nil && cookie.Value != "" {
		if _, unescapeErr := url.QueryUnescape(cookie.Value); unescapeErr != nil {
			slog.Warn("mobile error redirect: mobile_redirect_uri cookie failed to decode",
				"error", unescapeErr)
		}
	}

	// Cookie-based CSRF binding is a secondary check when present.
	csrfCookie, csrfErr := r.Cookie("oauth_csrf")
	bindingCookie, bindingErr := r.Cookie("mobile_redirect_binding")
	hasCSRF := csrfErr == nil && csrfCookie.Value != ""
	hasBinding := bindingErr == nil && bindingCookie.Value != ""
	switch {
	case hasCSRF != hasBinding:
		// Exactly one of the pair present: fail closed - a legitimate
		// /oauth/mobile/login sets both together.
		slog.Warn("mobile error redirect: partial binding cookie pair, not redirecting",
			"has_csrf", hasCSRF, "has_binding", hasBinding)
		return false
	case hasCSRF && hasBinding:
		if !validateMobileRedirectBinding(csrfCookie.Value, redirectURI, bindingCookie.Value) {
			slog.Warn("mobile error redirect: binding validation failed, not redirecting",
				"scheme", extractScheme(redirectURI))
			return false
		}
	}
	// Both absent: proceed on server-stored data alone (e.g. the browser
	// dropped the cookies mid-flow).

	if !h.isAllowedRedirectURI(redirectURI) {
		slog.Warn("mobile error redirect: redirect URI not in allowlist",
			"scheme", extractScheme(redirectURI))
		return false
	}

	clearMobileCookies(w)

	errorURL := fmt.Sprintf("%s?error=%s", redirectURI, url.QueryEscape(errCode))
	if errDesc != "" {
		errorURL += "&error_description=" + url.QueryEscape(errDesc)
	}
	if serverMobileData.AppState != "" {
		errorURL += "&state=" + url.QueryEscape(serverMobileData.AppState)
	}

	slog.Info("redirecting OAuth error to mobile app",
		"code", errCode, "scheme", extractScheme(redirectURI))
	http.Redirect(w, r, errorURL, http.StatusFound)
	return true
}

// handleMobileCallback handles the mobile OAuth callback flow.
// The redirect URI must be on the allowlist, which holds only the custom
// scheme (social.coves:/callback), so every mobile callback renders the
// intermediate page that opens the app.
func (h *OAuthHandler) handleMobileCallback(w http.ResponseWriter, r *http.Request, sessData *oauth.ClientSessionData, serverMobileData *MobileOAuthData, mobileRedirectURIEncoded, verifiedHandle string) {
	// Decode the redirect URI
	redirectURI, err := url.QueryUnescape(mobileRedirectURIEncoded)
	if err != nil {
		slog.Error("failed to decode redirect URI", "error", err)
		http.Error(w, "invalid redirect URI", http.StatusBadRequest)
		return
	}

	// SECURITY FIX 1: Re-validate redirect URI against allowlist
	// Uses configurable allowlist that includes both mobile deep links and external client URIs
	if !h.isAllowedRedirectURI(redirectURI) {
		slog.Error("callback attempted with unauthorized redirect URI", "scheme", extractScheme(redirectURI))
		http.Error(w, "invalid redirect URI", http.StatusBadRequest)
		return
	}

	// Get account handle for convenience
	// Use the already-verified handle if available (important for dev mode where LookupDID returns "handle.invalid")
	handle := verifiedHandle
	if handle == "" {
		if ident, err := h.client.ClientApp.Dir.LookupDID(r.Context(), sessData.AccountDID); err == nil {
			handle = ident.Handle.String()
		}
	}

	// Challenge flow: deliver a one-time code the app redeems with its
	// verifier, never the sealed token itself.
	if serverMobileData != nil && serverMobileData.CodeChallenge != "" {
		h.issueMobileAuthCode(w, r, sessData, serverMobileData, redirectURI, handle)
		return
	}

	// Seal the session data
	sealedToken, err := h.client.SealSession(
		sessData.AccountDID.String(),
		sessData.SessionID,
		h.client.Config.SealedTokenTTL,
	)
	if err != nil {
		slog.Error("failed to seal session data", "error", err)
		http.Error(w, "failed to create session token", http.StatusInternalServerError)
		return
	}

	// Clear all mobile/external cookies to prevent reuse (defense in depth)
	clearMobileCookies(w)

	// Build redirect URL with sealed token
	callbackURL := fmt.Sprintf("%s?token=%s&did=%s&session_id=%s",
		redirectURI,
		url.QueryEscape(sealedToken),
		url.QueryEscape(sessData.AccountDID.String()),
		url.QueryEscape(sessData.SessionID),
	)
	if handle != "" {
		callbackURL += "&handle=" + url.QueryEscape(handle)
	}

	// Serve intermediate page that redirects to the app via the custom scheme.
	// This prevents the browser from showing a stale PDS page after the custom scheme redirect
	slog.Info("redirecting to mobile app", "did", sessData.AccountDID, "handle", handle)
	renderMobileCallbackPage(w, r, callbackURL, handle)
}

// mobileAuthCodeTTL is how long a one-time mobile authorization code can be redeemed.
const mobileAuthCodeTTL = 120 * time.Second

var (
	// mobileCodeChallengePattern matches an S256 challenge: 43 base64url characters.
	mobileCodeChallengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	// mobileAppStatePattern matches the app's state: 16-128 URL-safe unreserved characters.
	mobileAppStatePattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{16,128}$`)
)

// parseMobileChallengeParameters reads code_challenge, code_challenge_method
// and state from a mobile login query. With none of them present it returns
// ok with empty values (legacy flow). With any present (even empty), all three
// must be valid; otherwise ok is false. appState is returned whenever the state
// itself is valid, so a rejection can echo it.
func parseMobileChallengeParameters(query url.Values) (codeChallenge, appState string, ok bool) {
	if !query.Has("code_challenge") && !query.Has("code_challenge_method") && !query.Has("state") {
		return "", "", true
	}
	codeChallenge = query.Get("code_challenge")
	method := query.Get("code_challenge_method")
	state := query.Get("state")

	challengeValid := mobileCodeChallengePattern.MatchString(codeChallenge)
	methodValid := method == "S256"
	stateValid := mobileAppStatePattern.MatchString(state)
	if stateValid {
		appState = state
	}
	// One message per invalid parameter: the production log filter keeps
	// message literals but drops attributes.
	if !challengeValid {
		slog.Warn("mobile login rejected: code_challenge invalid")
	}
	if !methodValid {
		slog.Warn("mobile login rejected: code_challenge_method invalid")
	}
	if !stateValid {
		slog.Warn("mobile login rejected: state invalid")
	}
	if !challengeValid || !methodValid || !stateValid {
		return "", appState, false
	}
	return codeChallenge, appState, true
}

// redirectMobileLoginError sends a login rejection to the allowlisted mobile
// redirect URI, echoing appState when it is non-empty.
func redirectMobileLoginError(w http.ResponseWriter, r *http.Request, redirectURI, errCode, appState string) {
	errorURL := redirectURI + "?error=" + url.QueryEscape(errCode)
	if appState != "" {
		errorURL += "&state=" + url.QueryEscape(appState)
	}
	http.Redirect(w, r, errorURL, http.StatusFound)
}

// generateMobileAuthCode returns a one-time code (32 random bytes, base64url
// without padding) and the lowercase hex SHA-256 of it that is stored.
func generateMobileAuthCode() (code, codeHash string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	code = base64.RawURLEncoding.EncodeToString(raw)
	return code, hashMobileAuthCode(code), nil
}

// hashMobileAuthCode returns the lowercase hex SHA-256 of a mobile code.
func hashMobileAuthCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// issueMobileAuthCode stores a one-time code for the session and renders the
// page that opens the app with the code and the app's state. When the code
// cannot be stored, the session is deleted and the app gets server_error.
func (h *OAuthHandler) issueMobileAuthCode(w http.ResponseWriter, r *http.Request, sessData *oauth.ClientSessionData, serverMobileData *MobileOAuthData, redirectURI, handle string) {
	ctx := r.Context()
	err := errMobileAuthCodeStoreUnavailable
	var code, codeHash string
	if h.mobileCodeStore != nil {
		code, codeHash, err = generateMobileAuthCode()
		if err == nil {
			err = h.mobileCodeStore.SaveMobileAuthCode(ctx, codeHash, MobileAuthCode{
				DID:           sessData.AccountDID.String(),
				SessionID:     sessData.SessionID,
				Handle:        handle,
				CodeChallenge: serverMobileData.CodeChallenge,
				ExpiresAt:     time.Now().Add(mobileAuthCodeTTL),
			})
		}
	}
	if err != nil {
		slog.Error("failed to issue mobile authorization code", "did", sessData.AccountDID, "error", err)
		if deleteErr := h.store.DeleteSession(context.WithoutCancel(ctx), sessData.AccountDID, sessData.SessionID); deleteErr != nil {
			slog.Error("failed to delete OAuth session after mobile code failure",
				"did", sessData.AccountDID, "error", deleteErr)
		}
		if !h.redirectMobileError(w, r, serverMobileData, "server_error", "Sign-in could not be completed") {
			clearMobileCookies(w)
			http.Error(w, "failed to complete sign-in", http.StatusInternalServerError)
		}
		return
	}

	clearMobileCookies(w)
	callbackURL := redirectURI + "?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(serverMobileData.AppState)
	slog.Info("redirecting to mobile app with authorization code", "did", sessData.AccountDID, "handle", handle)
	renderMobileCallbackPage(w, r, callbackURL, handle)
}

// renderMobileCallbackPage serves the intermediate page that opens the app at
// deepLink, falling back to a direct redirect when the template fails.
func renderMobileCallbackPage(w http.ResponseWriter, r *http.Request, deepLink, handle string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")

	data := struct {
		DeepLink string
		Handle   string
	}{
		DeepLink: deepLink,
		Handle:   handle,
	}

	if err := mobileCallbackTemplate.Execute(w, data); err != nil {
		slog.Error("failed to render mobile callback template", "error", err)
		// Fallback to direct redirect if template fails
		http.Redirect(w, r, deepLink, http.StatusFound)
	}
}

// HandleLogout revokes the session and clears cookies only after local revocation.
// Accepts the sealed token as Authorization: Bearer (mobile) or the
// coves_session cookie (web); Bearer takes precedence, as in the auth middleware.
// POST /oauth/logout
func (h *OAuthHandler) HandleLogout(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Decode credentials without reading the store: a store outage must not
	// masquerade as an invalid token. Missing or invalid credentials are an
	// idempotent success: there is no row they could name.
	did, sessionID, err := h.getSessionIdentifiersFromRequest(r)
	if err != nil {
		h.clearSessionCookie(w)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "logged_out"})
		return
	}

	// Wait for earlier operations before revoking and deleting this session.
	// Otherwise their delayed persistence can recreate the logged-out row.
	// Do not let a corrupt key trigger a separate, early local deletion.
	logout := func(ctx context.Context) error {
		session, err := readSession(ctx, h.client.ClientApp, did, sessionID)
		if err != nil && !errors.Is(err, ErrSessionNotFound) && !errors.Is(err, ErrSessionCorrupt) {
			return err
		}
		if session != nil && session.Data.AuthServerRevocationEndpoint != "" {
			if err := session.RevokeSession(ctx); err != nil {
				logOAuthFailure(ctx, "logout_revoke", err)
			}
		}
		if h.savesWithdrawal != nil {
			return h.savesWithdrawal.LogoutSession(ctx, did, sessionID)
		}
		if errors.Is(err, ErrSessionNotFound) {
			return err
		}
		if deleteErr := h.client.ClientApp.Store.DeleteSession(ctx, did, sessionID); deleteErr != nil {
			return deleteErr
		}
		return err // nil or a corrupt session now removed
	}
	if coordinator, ok := h.client.ClientApp.Store.(sessionOperationCoordinator); ok {
		err = coordinator.withSessionOperation(ctx, did, sessionID, logout)
	} else {
		err = logout(ctx)
	}
	if h.savesWithdrawal == nil && (errors.Is(err, ErrSessionNotFound) || errors.Is(err, ErrSessionCorrupt)) {
		slog.Info("logout: session already removed", "did", did, "session_id", sessionID)
	} else if err != nil {
		// Keep the cookie: the row may still exist, so reporting success would
		// leave a replayable token behind. Clients retry on 503.
		if h.savesWithdrawal != nil {
			logOAuthFailure(ctx, "logout", err)
		} else {
			slog.Error("failed to revoke or delete OAuth session", "error", err, "did", did, "session_id", sessionID)
		}
		http.Error(w, "logout temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	h.clearSessionCookie(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "logged_out"})
}

// HandleRefresh refreshes the session token (for mobile)
// POST /oauth/refresh
// Body: {"did": "did:plc:...", "session_id": "...", "sealed_token": "..."}
func (h *OAuthHandler) HandleRefresh(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req struct {
		DID         string `json:"did"`
		SessionID   string `json:"session_id"`
		SealedToken string `json:"sealed_token,omitempty"`
	}
	// Unauthenticated endpoint: cap the body before decoding. A sealed token
	// is a few hundred base64 bytes; the small tier leaves room for the DID
	// appearing twice (raw and sealed) even for a long did:web.
	if err := reqbody.DecodeJSON(w, r, reqbody.LimitSmall, &req); err != nil {
		var tooLarge *reqbody.TooLargeError
		if errors.As(err, &tooLarge) {
			slog.Info("refresh: body over limit", "limit", tooLarge.Limit)
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		// Security event: malformed probes against a credential endpoint are
		// worth counting, same as oversize ones.
		slog.Info("refresh: invalid request body", "error", err.Error())
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// SECURITY: Require sealed_token for proof of possession
	// Without this, anyone who knows a DID + session_id can steal credentials
	if req.SealedToken == "" {
		slog.Warn("refresh: missing sealed_token", "did", req.DID)
		http.Error(w, "sealed_token required for refresh", http.StatusUnauthorized)
		return
	}

	// SECURITY: Unseal and validate the token
	unsealed, err := h.client.UnsealSession(req.SealedToken)
	if err != nil {
		slog.Warn("refresh: invalid sealed token", "error", err)
		http.Error(w, "Invalid or expired token", http.StatusUnauthorized)
		return
	}

	// SECURITY: Verify the unsealed token matches the claimed DID
	if unsealed.DID != req.DID {
		slog.Warn("refresh: DID mismatch", "token_did", unsealed.DID, "claimed_did", req.DID)
		http.Error(w, "Token DID mismatch", http.StatusUnauthorized)
		return
	}

	// SECURITY: Verify the unsealed token matches the claimed session_id
	if unsealed.SessionID != req.SessionID {
		slog.Warn("refresh: session_id mismatch", "token_session", unsealed.SessionID, "claimed_session", req.SessionID)
		http.Error(w, "Token session mismatch", http.StatusUnauthorized)
		return
	}

	// Parse DID after validation
	did, err := syntax.ParseDID(req.DID)
	if err != nil {
		http.Error(w, "invalid DID", http.StatusBadRequest)
		return
	}

	// Share coordination and terminal-error handling with authenticated writes.
	// The operation persists rotated credentials before reporting success.
	var newAccessToken string
	err = RunSessionOperation(ctx, h.client.ClientApp, did, req.SessionID, func(session *oauth.ClientSession) error {
		var refreshError error
		newAccessToken, refreshError = session.RefreshTokens(ctx)
		return refreshError
	})
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) || errors.Is(err, ErrRefreshRejected) || errors.Is(err, ErrSessionCorrupt) {
			sentinel := "ErrSessionNotFound"
			switch {
			case errors.Is(err, ErrRefreshRejected):
				sentinel = "ErrRefreshRejected"
			case errors.Is(err, ErrSessionCorrupt):
				sentinel = "ErrSessionCorrupt"
			}
			slog.Info("refresh: session invalid", "sentinel", sentinel, "did", did, "session_id", req.SessionID)
			http.Error(w, "session not found or expired", http.StatusUnauthorized)
		} else {
			slog.Error("OAuth session refresh temporarily unavailable", "error", err, "did", did, "session_id", req.SessionID)
			http.Error(w, "session refresh temporarily unavailable", http.StatusServiceUnavailable)
		}
		return
	}

	// Create new sealed token for mobile
	sealedToken, err := h.client.SealSession(
		did.String(),
		req.SessionID,
		h.client.Config.SealedTokenTTL,
	)
	if err != nil {
		slog.Error("failed to seal new session data", "error", err)
		http.Error(w, "failed to create session token", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"access_token": newAccessToken,
		"sealed_token": sealedToken,
	})
}

// clearSessionCookie clears the session cookie
func (h *OAuthHandler) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:   "coves_session",
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})
}

// GetSessionFromRequest extracts session data from an HTTP request.
func (h *OAuthHandler) GetSessionFromRequest(r *http.Request) (*oauth.ClientSessionData, error) {
	did, sessionID, err := h.getSessionIdentifiersFromRequest(r)
	if err != nil {
		return nil, err
	}
	return h.store.GetSession(r.Context(), did, sessionID)
}

// getSessionIdentifiersFromRequest validates credentials without accessing the
// session store. Its errors describe unusable credentials, never store failures.
func (h *OAuthHandler) getSessionIdentifiersFromRequest(r *http.Request) (syntax.DID, string, error) {
	var token string
	if authorization := r.Header.Get("Authorization"); authorization != "" {
		// Match the auth middleware: Bearer takes precedence, schemes are
		// case-insensitive, and an invalid header never falls back to a cookie.
		scheme, value, found := strings.Cut(authorization, " ")
		if !found || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(value) == "" {
			return "", "", fmt.Errorf("invalid Authorization header")
		}
		token = strings.TrimSpace(value)
	} else if cookie, err := r.Cookie("coves_session"); err == nil {
		token = cookie.Value
	}
	if token == "" {
		return "", "", fmt.Errorf("no session found")
	}

	sealed, err := h.client.UnsealSession(token)
	if err != nil {
		return "", "", fmt.Errorf("invalid sealed token: %w", err)
	}
	did, err := syntax.ParseDID(sealed.DID)
	if err != nil {
		return "", "", fmt.Errorf("invalid DID in sealed token: %w", err)
	}
	return did, sealed.SessionID, nil
}

// HandleProtectedResourceMetadata returns OAuth protected resource metadata
// per RFC 9449 and atproto OAuth spec. This endpoint allows third-party OAuth
// clients to discover which authorization server to use for this resource.
// Spec: https://datatracker.ietf.org/doc/html/rfc9449#section-5
func (h *OAuthHandler) HandleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	metadata := map[string]interface{}{
		"resource":              h.client.Config.PublicURL,
		"authorization_servers": []string{"https://bsky.social"},
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	if err := json.NewEncoder(w).Encode(metadata); err != nil {
		slog.Error("failed to encode protected resource metadata", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
}

// scopesContain checks if a required scope is present in the granted scopes list.
// It performs an exact match comparison.
func scopesContain(granted []string, required string) bool {
	for _, scope := range granted {
		if scope == required {
			return true
		}
	}
	return false
}
