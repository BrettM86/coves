//go:build integration

package oauth

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Chunk 02 on the real store: a mobile challenge login persists its challenge
// and app state with the auth request, and the callback stores the one-time
// code by hash in oauth_mobile_codes instead of handing out a sealed token.

// newPostgresCompletionHandler is the in-process provider fixture backed by
// the wrapped Postgres store, as production wires it.
func newPostgresCompletionHandler(t *testing.T, database *sql.DB) *OAuthHandler {
	t.Helper()
	store := NewMobileAwareStoreWrapper(NewPostgresOAuthStore(database, 0))
	client, _, _ := newCompletionClient(t, store)
	return NewOAuthHandler(client, store)
}

// startPostgresMobileLogin starts a mobile login with the extra parameters and
// returns the OAuth state of the single auth request it saved and the login's
// cookies.
func startPostgresMobileLogin(t *testing.T, handler *OAuthHandler, database *sql.DB, extra url.Values) (string, []*http.Cookie) {
	t.Helper()
	started := startMobileChallengeLogin(handler, "https://example.com", extra)
	require.Equal(t, http.StatusFound, started.Code, started.Body.String())
	rows, err := database.QueryContext(context.Background(), `SELECT state FROM oauth_requests`)
	require.NoError(t, err)
	defer rows.Close()
	var states []string
	for rows.Next() {
		var state string
		require.NoError(t, rows.Scan(&state))
		states = append(states, state)
	}
	require.NoError(t, rows.Err())
	require.Len(t, states, 1, "the login must save exactly one auth request")
	return states[0], started.Result().Cookies()
}

func challengeLoginParams(challenge, appState string) url.Values {
	return url.Values{"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "state": {appState}}
}

func countMobileCodes(t *testing.T, database *sql.DB) int {
	t.Helper()
	var count int
	require.NoError(t, database.QueryRowContext(context.Background(), `SELECT count(*) FROM oauth_mobile_codes`).Scan(&count))
	return count
}

// B3: the auth request row carries the challenge and app state beside the
// CSRF token and redirect URI; a legacy login leaves both columns NULL.
func TestPostgresMobileLogin_StoresChallengeAndAppStateWithAuthRequest(t *testing.T) {
	const (
		challenge = "Pq7Rs9Tu1Vw3Xy5Za7Bc9De1Fg3Hi5Jk7Lm9No1Pq3R"
		appState  = "b3-app-state.value~"
	)
	cases := []struct {
		name          string
		params        url.Values
		wantChallenge sql.NullString
		wantAppState  sql.NullString
	}{
		{"challenge login", challengeLoginParams(challenge, appState), sql.NullString{String: challenge, Valid: true}, sql.NullString{String: appState, Valid: true}},
		{"legacy login", nil, sql.NullString{}, sql.NullString{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			database := testkit.DB(t)
			handler := newPostgresCompletionHandler(t, database)

			state, cookies := startPostgresMobileLogin(t, handler, database, tc.params)

			var csrfToken, redirectURI, storedChallenge, storedAppState sql.NullString
			require.NoError(t, database.QueryRowContext(context.Background(),
				`SELECT mobile_csrf_token, mobile_redirect_uri, mobile_code_challenge, mobile_app_state FROM oauth_requests WHERE state = $1`, state,
			).Scan(&csrfToken, &redirectURI, &storedChallenge, &storedAppState))
			var csrfCookie string
			for _, cookie := range cookies {
				if cookie.Name == "oauth_csrf" {
					csrfCookie = cookie.Value
				}
			}
			require.NotEmpty(t, csrfCookie, "the login must set the CSRF cookie")
			assert.True(t, csrfToken.Valid && csrfToken.String == csrfCookie, "stored CSRF token must be the login's CSRF token")
			assert.Equal(t, sql.NullString{String: mobileChallengeRedirect, Valid: true}, redirectURI)
			assert.True(t, storedChallenge == tc.wantChallenge, "stored challenge must match the login (NULL for legacy)")
			assert.True(t, storedAppState == tc.wantAppState, "stored app state must match the login (NULL for legacy)")
		})
	}
}

// B4: a challenge flow's callback renders a code deep link and stores exactly
// one code row keyed by the code's SHA-256 hash, naming the new session.
func TestPostgresMobileCallback_ChallengeFlowStoresHashedCode(t *testing.T) {
	const (
		challenge = "Hk2Jm4Np6Qr8St0Uv2Wx4Yz6Ab8Cd0Ef2Gh4Ij6Kl8M"
		appState  = "b4-app-state-value_"
	)
	database := testkit.DB(t)
	handler := newPostgresCompletionHandler(t, database)
	state, cookies := startPostgresMobileLogin(t, handler, database, challengeLoginParams(challenge, appState))

	before := time.Now()
	response := completeLogin(t, handler, state, cookies)
	after := time.Now()

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	target := renderedDeepLink(t, response)
	assert.Equal(t, "social.coves", target.Scheme)
	assert.Equal(t, "/callback", target.Path)
	query := target.Query()
	code := query.Get("code")
	require.True(t, len(code) == 43, "deep link must carry a 43-character code")
	assert.True(t, query.Get("state") == appState, "deep link must carry the app state")
	for _, key := range []string{"token", "did", "session_id"} {
		assert.False(t, query.Has(key), "challenge deep link must not carry %q", key)
	}

	require.Equal(t, 1, countMobileCodes(t, database), "exactly one code row must be stored")
	var codeHash, did, sessionID, handle, storedChallenge string
	var expiresAt time.Time
	require.NoError(t, database.QueryRowContext(context.Background(),
		`SELECT code_hash, did, session_id, handle, code_challenge, expires_at FROM oauth_mobile_codes`,
	).Scan(&codeHash, &did, &sessionID, &handle, &storedChallenge, &expiresAt))
	assert.True(t, codeHash == sha256Hex(code), "code_hash must be the lowercase hex SHA-256 of the code")
	assert.False(t, codeHash == code, "the stored hash must not be the code itself")
	assert.Equal(t, completionDID, did)
	assert.Equal(t, "alice.example.invalid", handle, "the row must carry the verified handle")
	assert.True(t, storedChallenge == challenge, "the row must carry the login's challenge")

	var sessionCount int
	require.NoError(t, database.QueryRowContext(context.Background(),
		`SELECT count(*) FROM oauth_sessions WHERE did = $1 AND session_id = $2`, did, sessionID,
	).Scan(&sessionCount))
	assert.Equal(t, 1, sessionCount, "the row's session ID must name the session the callback created")

	// One second of slack each way absorbs host/container clock skew if the
	// expiry is computed by the database.
	assert.False(t, expiresAt.Before(before.Add(119*time.Second)), "code must expire 120s after issue, got %s after the callback started", expiresAt.Sub(before))
	assert.False(t, expiresAt.After(after.Add(121*time.Second)), "code must expire 120s after issue, got %s after the callback ended", expiresAt.Sub(after))
}

// B5: a legacy flow still receives the sealed token and stores no code row.
func TestPostgresMobileCallback_LegacyFlowDeliversSealedTokenWithoutCode(t *testing.T) {
	database := testkit.DB(t)
	handler := newPostgresCompletionHandler(t, database)
	state, cookies := startPostgresMobileLogin(t, handler, database, nil)

	response := completeLogin(t, handler, state, cookies)

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	query := renderedDeepLink(t, response).Query()
	assert.NotEmpty(t, query.Get("token"), "legacy deep link must carry the sealed token")
	assert.Equal(t, completionDID, query.Get("did"))
	assert.True(t, query.Get("session_id") == state, "legacy deep link must carry the session ID")
	assert.False(t, query.Has("code"), "legacy deep link must not carry a code")
	assert.Equal(t, 0, countMobileCodes(t, database), "a legacy flow must store no code row")
}
