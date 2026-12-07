package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/atproto/oauth"
	"Coves/internal/core/users"
)

// Handlers provides HTTP handlers for the Coves web interface.
// This includes the landing page, static files, and account management.
type Handlers struct {
	templates        *Templates
	oauthClient      *oauth.OAuthClient
	userService      users.UserService
	publicURL        string
	turnstileSiteKey string
	// removeProfileRecord removes the user's bare Coves profile record through
	// their OAuth session; nil when not configured.
	removeProfileRecord func(ctx context.Context, did, sessionID string)
	// accountDeleter runs the two-step deletion for Coves-hosted accounts;
	// nil when not configured, which leaves every account on the
	// confirmation form.
	accountDeleter AccountDeleter
}

// profileRecordRemoveTimeout bounds the profile record removal that runs
// before account deletion, so a stalled PDS cannot hold the erasure.
const profileRecordRemoveTimeout = 5 * time.Second

// NewHandlers creates a new Handlers instance with the provided dependencies.
// turnstileSiteKey is the public Cloudflare Turnstile site key injected into the
// /m/turnstile.html page. May be empty — in which case TurnstileHandler returns 503.
// publicURL is the browser-facing origin that POST /delete-account requires
// in its Origin header.
func NewHandlers(templates *Templates, oauthClient *oauth.OAuthClient, userService users.UserService, publicURL, turnstileSiteKey string) *Handlers {
	return &Handlers{
		templates:        templates,
		oauthClient:      oauthClient,
		userService:      userService,
		publicURL:        publicURL,
		turnstileSiteKey: turnstileSiteKey,
	}
}

// SetProfileRecordRemover sets the hook that removes the user's bare Coves
// profile record before their account is deleted.
func (h *Handlers) SetProfileRecordRemover(remove func(ctx context.Context, did, sessionID string)) {
	h.removeProfileRecord = remove
}

// LandingPageData holds data for the landing page template.
type LandingPageData struct {
	// Title is the page title
	Title string
	// Description is the meta description for SEO
	Description string
	// AppStoreURL is the URL for the iOS App Store listing
	AppStoreURL string
	// PlayStoreURL is the URL for the Google Play Store listing
	PlayStoreURL string
}

// LandingHandler handles GET / requests and renders the landing page.
func (h *Handlers) LandingHandler(w http.ResponseWriter, r *http.Request) {
	// Only handle exact root path - let other routes handle their own paths
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	data := LandingPageData{
		Title:        "Coves - Community-Driven Forums on atProto",
		Description:  "Coves is a forum-like social app built on the AT Protocol. Join communities, share content, and own your data.",
		AppStoreURL:  "https://apps.apple.com/app/coves-social/id6758530907",
		PlayStoreURL: "https://play.google.com/store/apps/details?id=social.coves",
	}

	if err := h.templates.Render(w, "landing.html", data); err != nil {
		log.Printf("Failed to render landing page: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

// DeleteAccountPageData contains the data for the delete account template
type DeleteAccountPageData struct {
	LoggedIn bool
	Handle   string
	DID      string
	// Step is the Coves-hosted deletion step ("password" or "code"); empty
	// for the single confirmation form used for other PDSes.
	Step string
	// Error is the error code of a failed Coves-hosted step, or empty.
	Error string
	// CSRFToken is the session-bound token the deletion forms post back.
	// Empty when no CSRF key is available, in which case submits are refused.
	CSRFToken string
}

// DeleteAccountSuccessPageData contains the data for the deletion success
// template.
type DeleteAccountSuccessPageData struct {
	// Account is "pds" when the Coves-hosted PDS account was deleted too, and
	// "appview" when only the AppView copy was erased.
	Account string
}

// renderDeleteAccountPage renders the signed-in delete page for did with the
// given status, hosted step and error code. The request must have passed
// auth.OptionalAuth with a live session, whose CSRF token the forms carry.
func (h *Handlers) renderDeleteAccountPage(w http.ResponseWriter, r *http.Request, status int, did, step, errorCode string) {
	data := DeleteAccountPageData{LoggedIn: true, DID: did, Step: step, Error: errorCode}
	if session := middleware.GetOAuthSession(r); session != nil {
		if token, ok := h.deleteAccountCSRFToken(did, session.SessionID); ok {
			data.CSRFToken = token
		} else {
			slog.Error("delete account: CSRF key unavailable; deletion form will be refused", "did", did)
		}
	}
	user, err := h.userService.GetUserByDID(r.Context(), did)
	if err != nil || user == nil {
		slog.Warn("delete account: failed to get user by DID", "did", did, "error", err)
	} else {
		data.Handle = user.Handle
	}
	if err := h.templates.RenderStatus(w, status, "delete_account.html", data); err != nil {
		slog.Error("failed to render delete account template", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// deleteAccountCSRFKeyLabel separates the delete-account CSRF key from every
// other use of the seal secret.
const deleteAccountCSRFKeyLabel = "coves web delete-account csrf v1"

// deleteAccountCSRFToken returns the CSRF token bound to one OAuth session:
// base64url(HMAC-SHA256(key, DID + "\x00" + sessionID)), where key is
// HMAC-SHA256(SealSecret, deleteAccountCSRFKeyLabel). It returns false when no
// seal secret is configured, so callers fail closed.
func (h *Handlers) deleteAccountCSRFToken(did, sessionID string) (string, bool) {
	if h.oauthClient == nil || len(h.oauthClient.SealSecret) == 0 {
		return "", false
	}
	keyMAC := hmac.New(sha256.New, h.oauthClient.SealSecret)
	keyMAC.Write([]byte(deleteAccountCSRFKeyLabel))
	tokenMAC := hmac.New(sha256.New, keyMAC.Sum(nil))
	tokenMAC.Write([]byte(did + "\x00" + sessionID))
	return base64.RawURLEncoding.EncodeToString(tokenMAC.Sum(nil)), true
}

// isSameOriginRequest reports whether a state-changing browser request comes
// from the configured public origin. A Sec-Fetch-Site of cross-site is
// refused, and the Origin header must be present and match publicURL's scheme
// and host (including port). A missing Origin header is refused, and so is
// every request while publicURL has no scheme and host.
func (h *Handlers) isSameOriginRequest(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	public, err := url.Parse(h.publicURL)
	if err != nil || public.Scheme == "" || public.Host == "" {
		return false
	}
	requestOrigin, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(requestOrigin.Scheme, public.Scheme) && strings.EqualFold(requestOrigin.Host, public.Host)
}

// DeleteAccountPageHandler renders the delete account page.
// GET /delete-account, behind auth.OptionalAuth: the signed-in view is shown
// only when the middleware found a live server-side session.
//
// A Coves-hosted account gets the two-step flow: step 1 asks for the password
// and has the PDS email a deletion code; ?step=code shows step 2, which takes
// the password and the code. Other accounts get the confirmation form.
func (h *Handlers) DeleteAccountPageHandler(w http.ResponseWriter, r *http.Request) {
	data := DeleteAccountPageData{}

	did := middleware.GetUserDID(r)
	session := middleware.GetOAuthSession(r)
	if did != "" && session != nil {
		user, err := h.userService.GetUserByDID(r.Context(), did)
		if err == nil && user != nil {
			data.LoggedIn = true
			data.Handle = user.Handle
			data.DID = user.DID
			if token, ok := h.deleteAccountCSRFToken(did, session.SessionID); ok {
				data.CSRFToken = token
			} else {
				slog.Error("delete account: CSRF key unavailable; deletion form will be refused", "did", did)
			}
			if h.covesHosted(session) {
				data.Step = deleteStepPassword
				if r.URL.Query().Get("step") == deleteStepCode {
					data.Step = deleteStepCode
				}
			}
		} else {
			slog.Warn("delete account: failed to get user by DID", "did", did, "error", err)
		}
	}

	if err := h.templates.Render(w, "delete_account.html", data); err != nil {
		slog.Error("failed to render delete account template", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// DeleteAccountSubmitHandler processes the account deletion request.
// POST /delete-account, behind auth.OptionalAuth. Without a live server-side
// session (logged out in another tab, expired) the stale cookie is cleared and
// the browser is sent back to the page. The request must be same-origin and
// carry the CSRF token rendered for the caller's session; the account deleted
// is always that session's DID.
func (h *Handlers) DeleteAccountSubmitHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	did := middleware.GetUserDID(r)
	session := middleware.GetOAuthSession(r)
	if did == "" || session == nil {
		slog.Warn("delete account submit: no authenticated session")
		h.clearSessionCookie(w)
		http.Redirect(w, r, "/delete-account", http.StatusFound)
		return
	}

	if !h.isSameOriginRequest(r) {
		slog.Warn("delete account submit: cross-origin request refused", "did", did, "origin", r.Header.Get("Origin"))
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	// The legitimate payload is a CSRF token plus a step, a password and a
	// code, or a single checkbox field, so cap the body far below net/http's
	// 10MB form default before ParseForm reads it.
	r.Body = http.MaxBytesReader(w, r.Body, int64(reqbody.LimitTiny))
	if err := r.ParseForm(); err != nil { // coves:allow-raw-body-decode: form endpoint, not JSON — capped by the MaxBytesReader on the line above
		slog.Error("delete account submit: failed to parse form", "error", err)
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	expectedToken, ok := h.deleteAccountCSRFToken(did, session.SessionID)
	if !ok || !hmac.Equal([]byte(r.PostFormValue("csrf_token")), []byte(expectedToken)) {
		slog.Warn("delete account submit: missing or invalid CSRF token", "did", did)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	if h.covesHosted(session) {
		h.hostedDeleteSubmit(w, r, session)
		return
	}

	// Verify confirmation checkbox was checked
	if r.FormValue("confirm") != "true" {
		slog.Warn("delete account submit: confirmation not checked", "did", did)
		http.Redirect(w, r, "/delete-account", http.StatusFound)
		return
	}

	// Remove the bare Coves profile record through the user's OAuth session
	// while it still exists. Best effort and bounded: the remover logs its own
	// failures and never blocks the erasure.
	if h.removeProfileRecord != nil {
		removeCtx, cancelRemove := context.WithTimeout(context.WithoutCancel(ctx), profileRecordRemoveTimeout)
		h.removeProfileRecord(removeCtx, did, session.SessionID)
		cancelRemove()
	}

	// Delete the user's account
	if err := h.userService.DeleteAccount(ctx, did); err != nil {
		slog.Error("delete account submit: failed to delete account",
			"did", did, "error", err)
		http.Error(w, "Failed to delete account", http.StatusInternalServerError)
		return
	}

	slog.Info("account deleted successfully via web", "did", did)

	// Clear the session cookie
	h.clearSessionCookie(w)

	// Redirect to success page
	http.Redirect(w, r, "/delete-account/success", http.StatusFound)
}

// DeleteAccountSuccessHandler renders the deletion success page
// GET /delete-account/success
//
// ?account=pds shows the Coves-hosted copy; anything else shows the AppView
// copy.
func (h *Handlers) DeleteAccountSuccessHandler(w http.ResponseWriter, r *http.Request) {
	data := DeleteAccountSuccessPageData{Account: "appview"}
	if r.URL.Query().Get("account") == "pds" {
		data.Account = "pds"
	}
	if err := h.templates.Render(w, "delete_success.html", data); err != nil {
		slog.Error("failed to render delete success template", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// clearSessionCookie clears the session cookie
func (h *Handlers) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:   "coves_session",
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})
}

// PrivacyHandler handles GET /privacy requests and renders the privacy policy page.
func (h *Handlers) PrivacyHandler(w http.ResponseWriter, r *http.Request) {
	if err := h.templates.Render(w, "privacy.html", nil); err != nil {
		slog.Error("failed to render privacy policy template", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// ChildSafetyHandler handles GET /safety/child-safety requests and renders the child safety standards page.
func (h *Handlers) ChildSafetyHandler(w http.ResponseWriter, r *http.Request) {
	if err := h.templates.Render(w, "child-safety.html", nil); err != nil {
		slog.Error("failed to render child safety standards template", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// TurnstilePageData holds data injected into the Turnstile widget page.
type TurnstilePageData struct {
	// SiteKey is the public Cloudflare Turnstile site key. Embedded into the
	// rendered HTML server-side so the mobile binary doesn't need to ship it.
	SiteKey string
}

// TurnstileHandler renders the Cloudflare Turnstile widget host page for the
// mobile WebView. The mobile signup flow loads this URL, the user solves the
// widget, and the success callback posts the token back to Flutter via the
// "Turnstile" JS channel.
//
// Symmetric with the createAccount endpoint: if TURNSTILE_SITE_KEY is
// missing the handler returns 503 rather than rendering a broken widget.
// The signup flow then fails closed at the captcha step.
func (h *Handlers) TurnstileHandler(w http.ResponseWriter, r *http.Request) {
	if h.turnstileSiteKey == "" {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "Turnstile not configured", http.StatusServiceUnavailable)
		return
	}

	// Lock the page to Cloudflare's challenge origin. The inline script and
	// style are tiny and stable; using nonces would add complexity without
	// meaningful gain on a self-contained page with no user input.
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; "+
			"script-src 'unsafe-inline' https://challenges.cloudflare.com; "+
			"style-src 'unsafe-inline'; "+
			"frame-src https://challenges.cloudflare.com; "+
			"connect-src https://challenges.cloudflare.com",
	)
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// The site key is public; cache briefly so the WebView doesn't re-fetch
	// on every signup retry, but stay short so a key rotation propagates fast.
	w.Header().Set("Cache-Control", "public, max-age=300, must-revalidate")

	if err := h.templates.Render(w, "turnstile.html", TurnstilePageData{SiteKey: h.turnstileSiteKey}); err != nil {
		slog.Error("failed to render turnstile template", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// turnstileRedirectStatePattern bounds the opaque state the app round-trips
// through the fallback page: URL-safe characters only, so it can be echoed into
// the page and the redirect query without any further escaping concerns.
var turnstileRedirectStatePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// turnstileRedirectScheme is the app's custom URL scheme. The fallback page
// returns tokens only to OAuth redirect URIs with this scheme: an https
// universal link would carry the token in a URL that servers and proxies log.
const turnstileRedirectScheme = "social.coves"

// isTurnstileReturnTarget reports whether redirectURI is exactly one of the
// custom-scheme OAuth mobile redirect URIs.
func isTurnstileReturnTarget(redirectURI string) bool {
	if !oauth.BuildAllowedRedirectURIs()[redirectURI] {
		return false
	}
	parsed, err := url.Parse(redirectURI)
	return err == nil && parsed.Scheme == turnstileRedirectScheme
}

// TurnstileRedirectPageData holds data injected into the browser fallback page.
type TurnstileRedirectPageData struct {
	SiteKey string
	// ReturnTarget is the allowlisted app redirect URI the token is sent to.
	ReturnTarget string
	State        string
}

// TurnstileRedirectHandler renders the browser fallback for the Turnstile
// step: GET /m/turnstile-redirect?redirect_uri=<uri>&state=<state>. The app
// opens it in the system browser when the in-app WebView cannot run the
// widget. On success the page navigates to
// <redirect_uri>?turnstileToken=<token>&state=<state>, which returns to the app.
//
// redirect_uri must be exactly an allowlisted OAuth mobile redirect URI
// (social.coves:/callback), so the page cannot be used to hand a token to an arbitrary site or put
// it in a logged https URL.
func (h *Handlers) TurnstileRedirectHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.turnstileSiteKey == "" {
		http.Error(w, "Turnstile not configured", http.StatusServiceUnavailable)
		return
	}

	query := r.URL.Query()
	redirectURI := query.Get("redirect_uri")
	if !isTurnstileReturnTarget(redirectURI) {
		http.Error(w, "Invalid redirect_uri", http.StatusBadRequest)
		return
	}
	state := query.Get("state")
	if !turnstileRedirectStatePattern.MatchString(state) {
		http.Error(w, "Invalid state", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; "+
			"script-src 'unsafe-inline' https://challenges.cloudflare.com; "+
			"style-src 'unsafe-inline'; "+
			"frame-src https://challenges.cloudflare.com; "+
			"connect-src https://challenges.cloudflare.com; "+
			"frame-ancestors 'none'; "+
			"base-uri 'none'; "+
			"form-action 'none'",
	)
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")

	data := TurnstileRedirectPageData{SiteKey: h.turnstileSiteKey, ReturnTarget: redirectURI, State: state}
	if err := h.templates.Render(w, "turnstile_redirect.html", data); err != nil {
		slog.Error("failed to render turnstile redirect template", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}
