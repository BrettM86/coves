package routes_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"Coves/internal/api/routes"
	"Coves/internal/atproto/oauth"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B15: POST /oauth/mobile/token has its own per-IP budget of 20 a minute,
// separate from /oauth/refresh, and no CORS: it is called by the native app,
// never by a browser page on another origin.
func TestOAuthRoutes_MobileTokenHasItsOwnPerIPLimiterAndNoCORS(t *testing.T) {
	const (
		allowedOrigin = "https://coves.social"
		ipA           = "192.0.2.10:40000"
		ipB           = "192.0.2.11:40000"
		budget        = 20
	)
	client, err := oauth.NewOAuthClient(&oauth.OAuthConfig{
		PublicURL:  "https://coves.social",
		Scopes:     []string{"atproto"},
		PLCURL:     "http://127.0.0.1:1",
		SealSecret: "MTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI=", // base64 encoded 32 bytes
	}, indigooauth.NewMemStore())
	require.NoError(t, err)
	mux := chi.NewRouter()
	routes.RegisterOAuthRoutes(mux, oauth.NewOAuthHandler(client, indigooauth.NewMemStore()), []string{allowedOrigin})

	post := func(path, remoteAddr string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		request.RemoteAddr = remoteAddr
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", allowedOrigin)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		return response
	}
	assertNoCORSHeaders := func(t *testing.T, response *httptest.ResponseRecorder, attempt int) {
		t.Helper()
		for name := range response.Header() {
			assert.False(t, strings.HasPrefix(http.CanonicalHeaderKey(name), "Access-Control-"),
				"token response %d carries CORS header %s", attempt, name)
		}
	}

	for attempt := 1; attempt <= budget; attempt++ {
		response := post("/oauth/mobile/token", ipA)
		require.NotEqual(t, http.StatusNotFound, response.Code, "POST /oauth/mobile/token must be registered")
		require.NotEqual(t, http.StatusMethodNotAllowed, response.Code, "POST /oauth/mobile/token must be registered")
		require.NotEqual(t, http.StatusTooManyRequests, response.Code, "attempt %d is within the budget", attempt)
		assertNoCORSHeaders(t, response, attempt)
	}

	over := post("/oauth/mobile/token", ipA)
	assert.Equal(t, http.StatusTooManyRequests, over.Code, "request %d from one address must be refused", budget+1)
	assertNoCORSHeaders(t, over, budget+1)

	other := post("/oauth/mobile/token", ipB)
	assert.NotEqual(t, http.StatusTooManyRequests, other.Code, "another address keeps its own budget")
	assertNoCORSHeaders(t, other, budget+2)

	for attempt := 1; attempt <= budget; attempt++ {
		response := post("/oauth/refresh", ipA)
		require.NotEqual(t, http.StatusTooManyRequests, response.Code,
			"refresh attempt %d: the token endpoint must not spend the refresh budget", attempt)
	}
}
