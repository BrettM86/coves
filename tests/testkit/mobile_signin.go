package testkit

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
)

// Headless mobile OAuth sign-in with a PKCE-style challenge.
//
// The mobile app starts at /oauth/mobile/login with a code_challenge and its
// own state, and the AppView's callback ends the flow on an intermediate HTML
// page whose script sends the browser to the app's deep link. That deep link
// carries a one-time code, which the app redeems at /oauth/mobile/token with
// the code_verifier for the sealed session.
//
// MobileSignInE drives that flow exactly as SignInE drives the web one — the
// same signInFlow steps for the PDS side, the same cookie jar, client headers
// and dev canonical-host hop on the AppView side — and returns the deep link
// the page would open. It reads the link from the page's
// `window.location.href = "...";` script: the page's <meta refresh> URL is
// rendered by html/template as #ZgotmplZ for the social.coves: scheme.
//
// Secrecy is as in SignInE: the password, the verifier, every code, state and
// cookie value the flow handled, and every value the deep link carries are
// scrubbed from its errors.

// MobileCallbackRedirectURI is the deep link the mobile app registers.
const MobileCallbackRedirectURI = "social.coves:/callback"

// maxMobileCallbackPage bounds how much of the callback page is read.
const maxMobileCallbackPage = 256 << 10

// mobileDeepLinkScript matches the callback page's redirect script and
// captures its JavaScript string literal.
var mobileDeepLinkScript = regexp.MustCompile(`window\.location\.href\s*=\s*("(?:[^"\\]|\\.)*")\s*;`)

// MobilePKCE is one mobile sign-in's client secrets: the code verifier, its
// S256 challenge, and the app's opaque state.
type MobilePKCE struct {
	Verifier  string
	Challenge string
	State     string
}

// NewMobilePKCE generates a fresh verifier (43 base64url characters), its S256
// challenge (base64url of the verifier's SHA-256, no padding) and a
// 32-character base64url app state. Fatal on failure.
func NewMobilePKCE(t TestingT) MobilePKCE {
	t.Helper()
	verifier, err := randomBase64URL(32)
	if err != nil {
		t.Fatalf("testkit: generating a mobile code verifier: %v", err)
	}
	state, err := randomBase64URL(24)
	if err != nil {
		t.Fatalf("testkit: generating a mobile app state: %v", err)
	}
	return MobilePKCE{Verifier: verifier, Challenge: S256Challenge(verifier), State: state}
}

// S256Challenge is base64url (no padding) of SHA-256 over verifier, the
// RFC 7636 S256 transform, computed here rather than by production code.
func S256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomBase64URL(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// MobileSignIn runs the mobile challenge sign-in for account and returns the
// deep link the callback page opens. Fatal on failure.
func (a *AppView) MobileSignIn(t TestingT, account *Account, pkce MobilePKCE) *url.URL {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), signInTimeout)
	defer cancel()
	link, err := a.MobileSignInE(ctx, account.Handle, account.Password, pkce)
	if err != nil {
		t.Fatalf("testkit: signing %s in through the AppView's mobile OAuth flow: %v", account.Handle, err)
	}
	return link
}

// MobileSignInE is the error-returning form of MobileSignIn. Its error is
// scrubbed of every secret the flow handled.
func (a *AppView) MobileSignInE(ctx context.Context, handle, password string, pkce MobilePKCE) (*url.URL, error) {
	flow, err := a.newSignInFlow()
	if err != nil {
		return nil, err
	}
	flow.remember(password, pkce.Verifier, pkce.State)
	link, err := flow.runMobile(ctx, handle, password, pkce)
	if err != nil {
		return nil, flow.scrub(err)
	}
	return link, nil
}

func (f *signInFlow) runMobile(ctx context.Context, handle, password string, pkce MobilePKCE) (*url.URL, error) {
	authorizeURL, err := f.startMobileLogin(ctx, handle, pkce)
	if err != nil {
		return nil, err
	}
	callback, err := f.authorize(ctx, authorizeURL, handle, password)
	if err != nil {
		return nil, err
	}
	return f.completeMobileCallback(ctx, callback)
}

// startMobileLogin requests /oauth/mobile/login and returns the PDS authorize
// URL it redirects to, taking at most one dev-mode canonical-host hop.
func (f *signInFlow) startMobileLogin(ctx context.Context, handle string, pkce MobilePKCE) (string, error) {
	const step = "appview mobile login"
	target := f.appViewOrigin + "/oauth/mobile/login?" + url.Values{
		"handle":                {handle},
		"redirect_uri":          {MobileCallbackRedirectURI},
		"code_challenge":        {pkce.Challenge},
		"code_challenge_method": {"S256"},
		"state":                 {pkce.State},
	}.Encode()
	for hop := 0; hop < 2; hop++ {
		resp, err := f.appViewRequest(ctx, step, target)
		if err != nil {
			return "", err
		}
		location, err := redirectLocation(step, resp)
		if err != nil {
			return "", err
		}
		if location.Scheme == "social.coves" {
			f.rememberQuery(location.Query())
			return "", fmt.Errorf("%s: redirected to the app with %s", step, sanitizeOAuthError(location.Query().Get("error")))
		}
		switch location.Path {
		case "/oauth/authorize":
			return location.String(), nil
		case "/oauth/mobile/login":
			f.appViewOrigin = location.Scheme + "://" + location.Host
			target = location.String()
		default:
			return "", fmt.Errorf("%s: redirected to unexpected path %q", step, location.Path)
		}
	}
	return "", fmt.Errorf("%s: redirected to /oauth/mobile/login more than once", step)
}

// completeMobileCallback hands the authorization response to the AppView's
// callback, which for a mobile flow answers 200 with the intermediate page,
// and returns the deep link that page's script opens.
func (f *signInFlow) completeMobileCallback(ctx context.Context, params url.Values) (*url.URL, error) {
	const step = "appview mobile callback"
	resp, err := f.appViewOpen(ctx, step, f.appViewOrigin+"/oauth/callback?"+params.Encode())
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp)
	if resp.StatusCode != http.StatusOK {
		if location, err := resp.Location(); err == nil {
			f.rememberQuery(location.Query())
			return nil, fmt.Errorf("%s: HTTP %d, redirected (scheme %q, path %q) with %s",
				step, resp.StatusCode, location.Scheme, location.Path, sanitizeOAuthError(location.Query().Get("error")))
		}
		return nil, fmt.Errorf("%s: HTTP %d, expected the intermediate page", step, resp.StatusCode)
	}
	page, err := io.ReadAll(io.LimitReader(resp.Body, maxMobileCallbackPage))
	if err != nil {
		return nil, fmt.Errorf("%s: reading the page: %w", step, err)
	}
	link, err := extractMobileDeepLink(page)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", step, err)
	}
	f.rememberQuery(link.Query())
	return link, nil
}

// extractMobileDeepLink reads the deep link from the callback page's
// `window.location.href = "...";` script. html/template renders it as a
// JSON-compatible string literal (& as &), so it is decoded as JSON.
// Its errors never quote the page.
func extractMobileDeepLink(page []byte) (*url.URL, error) {
	match := mobileDeepLinkScript.FindSubmatch(page)
	if match == nil {
		return nil, errors.New("page has no window.location.href deep-link script")
	}
	var raw string
	if err := json.Unmarshal(match[1], &raw); err != nil {
		return nil, errors.New("page's deep-link script is not a decodable string literal")
	}
	link, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("page's deep link is not a URL")
	}
	return link, nil
}

// rememberQuery records every value in query as a secret.
func (f *signInFlow) rememberQuery(query url.Values) {
	for _, values := range query {
		f.remember(values...)
	}
}

// MobileTokenResponse is the AppView's answer to POST /oauth/mobile/token:
// the HTTP status and the decoded JSON body, success or error fields.
type MobileTokenResponse struct {
	Status      int
	SealedToken string `json:"sealed_token"`
	DID         string `json:"did"`
	SessionID   string `json:"session_id"`
	Handle      string `json:"handle"`
	Error       string `json:"error"`
}

// RedeemMobileCodeE POSTs {code, code_verifier} to /oauth/mobile/token with
// the client's headers and returns the status and decoded body. A non-2xx
// status is not an error; an error means no usable answer arrived, and it
// never repeats the code, the verifier or the body.
func (a *AppView) RedeemMobileCodeE(ctx context.Context, code, verifier string) (MobileTokenResponse, error) {
	const step = "appview mobile token"
	body, err := json.Marshal(map[string]string{"code": code, "code_verifier": verifier})
	if err != nil {
		return MobileTokenResponse{}, fmt.Errorf("%s: encoding request failed", step)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.BaseURL+"/oauth/mobile/token", bytes.NewReader(body))
	if err != nil {
		return MobileTokenResponse{}, fmt.Errorf("%s: building request failed", step)
	}
	for name, values := range a.Headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := send(a.HTTP, req, step)
	if err != nil {
		return MobileTokenResponse{}, err
	}
	defer drainAndClose(resp)
	out := MobileTokenResponse{Status: resp.StatusCode}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxErrorBody)).Decode(&out); err != nil {
		return MobileTokenResponse{Status: resp.StatusCode},
			fmt.Errorf("%s: HTTP %d, body (Content-Type %q) is not JSON", step, resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	out.Status = resp.StatusCode
	return out, nil
}
