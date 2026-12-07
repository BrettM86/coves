package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Mobile challenge flow (chunk 02): /oauth/mobile/login accepts the app's
// code_challenge, code_challenge_method=S256 and state; the callback delivers a
// one-time code instead of a sealed token; error redirects echo the app state.

const (
	mobileChallengeRedirect = "social.coves:/callback"
	// 43 characters of the base64url alphabet.
	loginChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	// 16 characters of the URL-safe unreserved alphabet.
	loginAppState = "app-state.16_ch~"
)

// startMobileChallengeLogin sends GET /oauth/mobile/login for identifier with
// the allowlisted redirect URI plus extra query parameters.
func startMobileChallengeLogin(handler *OAuthHandler, identifier string, extra url.Values) *httptest.ResponseRecorder {
	query := url.Values{"handle": {identifier}, "redirect_uri": {mobileChallengeRedirect}}
	for key, values := range extra {
		query[key] = values
	}
	response := httptest.NewRecorder()
	handler.HandleMobileLogin(response, httptest.NewRequest(http.MethodGet, "/oauth/mobile/login?"+query.Encode(), nil))
	return response
}

// assertAppErrorRedirect checks a 302 into the app with the given error code
// and, when wantState is non-empty, that state; an empty wantState requires
// the state parameter to be absent. No token or code may ride along.
func assertAppErrorRedirect(t *testing.T, response *httptest.ResponseRecorder, wantError, wantState string) {
	t.Helper()
	require.Equal(t, http.StatusFound, response.Code, "expected a redirect into the app")
	target, err := url.Parse(response.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "social.coves", target.Scheme, "redirect must target the app")
	assert.Equal(t, "/callback", target.Path, "redirect must target the app callback")
	query := target.Query()
	assert.Equal(t, wantError, query.Get("error"))
	if wantState == "" {
		assert.False(t, query.Has("state"), "state must be absent from this error redirect")
	} else {
		assert.True(t, query.Get("state") == wantState, "error redirect must echo the app state")
	}
	for _, key := range []string{"token", "code", "did", "session_id"} {
		assert.False(t, query.Has(key), "error redirect must not carry %q", key)
	}
}

func newMobileLoginFixture(t *testing.T) *scopeLoginFixture {
	t.Helper()
	fixture := newScopeLoginFixture(t)
	fixture.AddAccount("did:plc:aaaaaaaaaaaaaaaaaaaaaaaa", "alice.example.com", "https://pds.example.net")
	return fixture
}

// assertLoginNotStarted checks that no auth request (and so no mobile data)
// was saved for a rejected login.
func assertLoginNotStarted(t *testing.T, fixture *scopeLoginFixture) {
	t.Helper()
	assert.Empty(t, fixture.store.states, "a rejected login must not save an auth request")
	fixture.store.mu.Lock()
	defer fixture.store.mu.Unlock()
	assert.Empty(t, fixture.store.rows, "a rejected login must not save mobile data")
}

// B1: a partial set of the three challenge parameters (a key present with an
// empty value counts as present) is rejected into the app, never legacy.
func TestHandleMobileLogin_PartialChallengeParametersAreRejected(t *testing.T) {
	cases := []struct {
		name      string
		params    url.Values
		wantState string // echoed only when the state itself is valid
	}{
		{"challenge only", url.Values{"code_challenge": {loginChallenge}}, ""},
		{"method only", url.Values{"code_challenge_method": {"S256"}}, ""},
		{"state only", url.Values{"state": {loginAppState}}, loginAppState},
		{"challenge and method", url.Values{"code_challenge": {loginChallenge}, "code_challenge_method": {"S256"}}, ""},
		{"challenge and state", url.Values{"code_challenge": {loginChallenge}, "state": {loginAppState}}, loginAppState},
		{"method and state", url.Values{"code_challenge_method": {"S256"}, "state": {loginAppState}}, loginAppState},
		{"all three present but empty", url.Values{"code_challenge": {""}, "code_challenge_method": {""}, "state": {""}}, ""},
		{"lone empty state", url.Values{"state": {""}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogsAtLevel(t, slog.LevelDebug)
			fixture := newMobileLoginFixture(t)
			response := startMobileChallengeLogin(fixture.Handler, "alice.example.com", tc.params)
			assertAppErrorRedirect(t, response, "invalid_request", tc.wantState)
			assertLoginNotStarted(t, fixture)
			assertLogsOmitSecrets(t, logs.String(), map[string]string{
				"app state": tc.params.Get("state"), "code challenge": tc.params.Get("code_challenge"),
			})
		})
	}
}

// B2: malformed challenge, method or state values are rejected into the app
// (state echoed only when valid); well-formed values start the flow and are
// stored with the auth request.
func TestHandleMobileLogin_ChallengeParameterValidation(t *testing.T) {
	state128 := strings.Repeat("Az09._~-", 16)
	params := func(challenge, method, state string) url.Values {
		return url.Values{"code_challenge": {challenge}, "code_challenge_method": {method}, "state": {state}}
	}
	cases := []struct {
		name        string
		params      url.Values
		wantStarted bool
		wantState   string // rejected rows: echoed state, empty = absent
	}{
		{"challenge of 42 characters", params(loginChallenge[:42], "S256", loginAppState), false, loginAppState},
		{"challenge of 44 characters", params(loginChallenge+"A", "S256", loginAppState), false, loginAppState},
		{"challenge with a non-base64url character", params("E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw+cM", "S256", loginAppState), false, loginAppState},
		{"method plain", params(loginChallenge, "plain", loginAppState), false, loginAppState},
		{"state of 15 characters", params(loginChallenge, "S256", loginAppState[:15]), false, ""},
		{"state of 129 characters", params(loginChallenge, "S256", state128+"a"), false, ""},
		{"state containing plus", params(loginChallenge, "S256", "app-state+16_ch~"), false, ""},
		{"state of exactly 16 characters", params(loginChallenge, "S256", loginAppState), true, loginAppState},
		{"state of exactly 128 characters", params(loginChallenge, "S256", state128), true, state128},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogsAtLevel(t, slog.LevelDebug)
			fixture := newMobileLoginFixture(t)
			response := startMobileChallengeLogin(fixture.Handler, "alice.example.com", tc.params)
			assertLogsOmitSecrets(t, logs.String(), map[string]string{
				"app state": tc.params.Get("state"), "code challenge": tc.params.Get("code_challenge"),
			})
			if !tc.wantStarted {
				assertAppErrorRedirect(t, response, "invalid_request", tc.wantState)
				assertLoginNotStarted(t, fixture)
				return
			}
			require.Equal(t, http.StatusFound, response.Code, response.Body.String())
			assert.Contains(t, response.Header().Get("Location"), "/authorize", "a valid challenge login must redirect to the PDS")
			require.Len(t, fixture.store.states, 1)
			stored, err := fixture.store.GetMobileOAuthData(context.Background(), fixture.store.states[0])
			require.NoError(t, err)
			require.NotNil(t, stored, "mobile data must be stored with the auth request")
			assert.Equal(t, mobileChallengeRedirect, stored.RedirectURI)
			assert.NotEmpty(t, stored.CSRFToken)
			assert.True(t, stored.CodeChallenge == loginChallenge, "stored challenge must be the login's challenge")
			assert.True(t, stored.AppState == tc.wantState, "stored app state must be the login's state")
		})
	}
}

// startMobileLoginRawQuery sends GET /oauth/mobile/login with rawQuery as
// the query string, unparsed, so malformed encodings reach the handler.
func startMobileLoginRawQuery(handler *OAuthHandler, rawQuery string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/oauth/mobile/login", nil)
	request.URL.RawQuery = rawQuery
	response := httptest.NewRecorder()
	handler.HandleMobileLogin(response, request)
	return response
}

// A query the server cannot fully parse (a bad percent escape or a semicolon)
// is rejected into the app without a state, never read as a legacy login.
func TestHandleMobileLogin_MalformedQueryIsRejected(t *testing.T) {
	const base = "handle=alice.example.com&redirect_uri=social.coves%3A%2Fcallback"
	cases := []struct {
		name  string
		extra string
	}{
		{"bad escape in code_challenge", "code_challenge=%ZZ"},
		{"bad escape in code_challenge_method", "code_challenge_method=%ZZ"},
		{"bad escape in state", "state=%ZZ"},
		{"semicolon in code_challenge", "code_challenge=abc;x"},
		{"bad escape in code_challenge with valid method and state", "code_challenge=%ZZ&code_challenge_method=S256&state=" + loginAppState},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newMobileLoginFixture(t)
			response := startMobileLoginRawQuery(fixture.Handler, base+"&"+tc.extra)
			assertAppErrorRedirect(t, response, "invalid_request", "")
			assertLoginNotStarted(t, fixture)
		})
	}
}

// The redirect_uri allowlist is checked before the challenge parameters: a
// non-allowlisted redirect_uri with malformed challenge parameters gets a 400
// with no Location, never a redirect to the unlisted URI.
func TestHandleMobileLogin_UnlistedRedirectWithMalformedChallengeIsBadRequest(t *testing.T) {
	fixture := newMobileLoginFixture(t)
	query := url.Values{
		"handle":         {"alice.example.com"},
		"redirect_uri":   {"https://attacker.example/cb"},
		"code_challenge": {"short"},
		"state":          {loginAppState},
	}
	response := startMobileLoginRawQuery(fixture.Handler, query.Encode())
	assert.Equal(t, http.StatusBadRequest, response.Code)
	assert.Empty(t, response.Header().Get("Location"), "an unlisted redirect_uri must not be redirected to")
	assertLoginNotStarted(t, fixture)
}

// A challenge rejection's reason survives the production log filter, which
// keeps message literals and drops attributes.
func TestHandleMobileLogin_ChallengeRejectionLogNamesReason(t *testing.T) {
	cases := []struct {
		name       string
		rawExtra   string
		wantReason string
	}{
		{"malformed query", "code_challenge=%ZZ", "mobile login rejected: malformed query"},
		{"invalid challenge", "code_challenge=short&code_challenge_method=S256&state=" + loginAppState, "mobile login rejected: code_challenge invalid"},
		{"invalid method", "code_challenge=" + loginChallenge + "&code_challenge_method=plain&state=" + loginAppState, "mobile login rejected: code_challenge_method invalid"},
		{"invalid state", "code_challenge=" + loginChallenge + "&code_challenge_method=S256&state=short", "mobile login rejected: state invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureProductionLogsAtLevel(t, slog.LevelDebug)
			fixture := newMobileLoginFixture(t)
			response := startMobileLoginRawQuery(fixture.Handler, "handle=alice.example.com&redirect_uri=social.coves%3A%2Fcallback&"+tc.rawExtra)
			require.Equal(t, http.StatusFound, response.Code)
			assert.Contains(t, logs.String(), tc.wantReason, "the production log must name the rejection reason")
		})
	}
}

// newChallengeCompletionHandler is newCompletionHandler with the handler's
// store wrapped so mobile logins are accepted.
func newChallengeCompletionHandler(t *testing.T) (*OAuthHandler, *webFlowRecordingStore) {
	t.Helper()
	handler, store, _, _ := newCompletionHandler(t)
	return NewOAuthHandler(handler.client, NewMobileAwareStoreWrapper(store)), store
}

// startChallengeFlow starts a mobile challenge login against the in-process
// provider and returns the OAuth state and the login's cookies.
func startChallengeFlow(t *testing.T, handler *OAuthHandler, store *webFlowRecordingStore, challenge, appState string) (string, []*http.Cookie) {
	t.Helper()
	started := startMobileChallengeLogin(handler, "https://example.com", url.Values{
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "state": {appState},
	})
	require.Equal(t, http.StatusFound, started.Code, started.Body.String())
	require.Len(t, store.states, 1)
	return store.states[0], started.Result().Cookies()
}

// renderedDeepLink extracts the deep link from the intermediate callback page.
func renderedDeepLink(t *testing.T, response *httptest.ResponseRecorder) *url.URL {
	t.Helper()
	match := regexp.MustCompile(`window\.location\.href = ("[^"]*");`).FindStringSubmatch(response.Body.String())
	require.Len(t, match, 2, "callback page must render a deep link")
	var deepLink string
	require.NoError(t, json.Unmarshal([]byte(match[1]), &deepLink))
	target, err := url.Parse(deepLink)
	require.NoError(t, err)
	return target
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// assertLogsOmitSecrets fails when any captured record contains one of the
// labelled secret values. Messages name the label, never the value.
func assertLogsOmitSecrets(t *testing.T, logs string, secrets map[string]string) {
	t.Helper()
	for label, secret := range secrets {
		if secret == "" {
			continue
		}
		assert.False(t, strings.Contains(logs, secret), "a log record contains the %s", label)
	}
}

// B18 (+B16 issuance): a stored challenge flow delivers a code only after the
// cookie, binding and server-CSRF checks pass; a passing callback logs none of
// the code, its hash, the app state or the challenge.
func TestHandleCallback_ChallengeFlowDeliversCodeOnlyAfterBrowserChecks(t *testing.T) {
	const (
		challenge = "q2Wv8UbR0zXk3PfNh5Lm7Ty9Ec1Ga4Jd6Os-Iu_HpYw"
		appState  = "b18-app-state-value"
	)
	for _, scenario := range []string{"valid cookies", "missing cookies", "bad binding", "wrong server CSRF"} {
		t.Run(scenario, func(t *testing.T) {
			logs := captureLogsAtLevel(t, slog.LevelDebug)
			handler, store := newChallengeCompletionHandler(t)
			state, cookies := startChallengeFlow(t, handler, store, challenge, appState)
			switch scenario {
			case "missing cookies":
				cookies = nil
			case "bad binding":
				for _, cookie := range cookies {
					if cookie.Name == "mobile_redirect_binding" {
						cookie.Value = "wrong-binding"
					}
				}
			case "wrong server CSRF":
				for _, cookie := range cookies {
					if cookie.Name == "oauth_csrf" {
						cookie.Value = "different-csrf"
					}
					if cookie.Name == "mobile_redirect_binding" {
						cookie.Value = generateMobileRedirectBinding("different-csrf", mobileChallengeRedirect)
					}
				}
			}

			response := completeLogin(t, handler, state, cookies)

			if scenario != "valid cookies" {
				assert.Zero(t, len(store.attemptedCodeHashes), "no code may be issued when the browser checks fail")
				assert.Zero(t, store.savedCodeCount())
				assert.False(t, strings.Contains(response.Header().Get("Location"), "code="), "no redirect may carry a code")
				assert.False(t, strings.Contains(response.Body.String(), "code="), "no response may carry a code")
				return
			}

			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			target := renderedDeepLink(t, response)
			assert.Equal(t, "social.coves", target.Scheme)
			assert.Equal(t, "/callback", target.Path)
			query := target.Query()
			code := query.Get("code")
			assert.True(t, len(code) == 43, "deep link must carry a 43-character code")
			assert.True(t, query.Get("state") == appState, "deep link must carry the app state")
			for _, key := range []string{"token", "did", "session_id"} {
				assert.False(t, query.Has(key), "challenge deep link must not carry %q", key)
			}
			assert.Equal(t, 1, store.savedCodeCount(), "one code row must be saved")
			assertLogsOmitSecrets(t, logs.String(), map[string]string{
				"code":      code,
				"code hash": sha256Hex(code),
				"app state": appState,
				"challenge": challenge,
			})
		})
	}
}

// B6 (+B16): a challenge flow whose code insert fails deletes the OAuth
// session and sends the app server_error with its state.
func TestHandleCallback_ChallengeCodeInsertFailureDeletesSession(t *testing.T) {
	const (
		challenge = "Zx81-aQ_Pm3Lk5Jh7Gf9Ds2Wq4Er6Ty0Ui1Op3As5Df"
		appState  = "b6-app-state-value~"
	)
	logs := captureLogsAtLevel(t, slog.LevelDebug)
	handler, store := newChallengeCompletionHandler(t)
	store.codeSaveErr = errors.New("code insert failed")
	state, cookies := startChallengeFlow(t, handler, store, challenge, appState)

	response := completeLogin(t, handler, state, cookies)

	assertAppErrorRedirect(t, response, "server_error", appState)
	_, err := store.GetSession(context.Background(), syntax.DID(completionDID), state)
	assert.Error(t, err, "the OAuth session must be deleted when the code insert fails")
	secrets := map[string]string{"app state": appState, "challenge": challenge}
	for index, hash := range store.attemptedCodeHashes {
		secrets[fmt.Sprintf("code hash %d", index)] = hash
	}
	assertLogsOmitSecrets(t, logs.String(), secrets)
}

// B7 (+B16): an authorization server error on a challenge flow echoes the app
// state into the app; a legacy flow adds no state.
func TestHandleCallback_AuthServerErrorEchoesAppState(t *testing.T) {
	const (
		csrfToken = "test-csrf-token-value-1234567890"
		challenge = "Mn5Bv7Cx9Zl1Kj3Hg5Fd7Sa9Qw1Er3Ty5Ui7Op9As_D"
		appState  = "b7-app-state-value.x"
	)
	cases := []struct {
		name      string
		data      MobileOAuthData
		wantState string
	}{
		{"challenge flow", MobileOAuthData{CSRFToken: csrfToken, RedirectURI: mobileChallengeRedirect, CodeChallenge: challenge, AppState: appState}, appState},
		{"legacy flow", MobileOAuthData{CSRFToken: csrfToken, RedirectURI: mobileChallengeRedirect}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogsAtLevel(t, slog.LevelDebug)
			handler, store := newErrorRedirectTestHandler(t, true)
			require.NoError(t, store.SaveMobileOAuthData(context.Background(), "state-b7", tc.data))

			response := httptest.NewRecorder()
			handler.HandleCallback(response, httptest.NewRequest(http.MethodGet,
				"/oauth/callback?state=state-b7&error=access_denied&error_description=User%20denied%20access", nil))

			assertAppErrorRedirect(t, response, "access_denied", tc.wantState)
			assertLogsOmitSecrets(t, logs.String(), map[string]string{"app state": appState, "challenge": challenge})
		})
	}
}
