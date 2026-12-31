package routes_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"Coves/internal/api/routes"
	"Coves/internal/atproto/oauth"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const savesRouterOrigin = "https://coves.example"

// savesRouter mounts the OAuth routes with saves enabled over an ordinary
// store the test can seed.
func savesRouter(t *testing.T) (*chi.Mux, *oauth.OAuthClient, indigooauth.ClientAuthStore) {
	t.Helper()
	ordinary := indigooauth.NewMemStore()
	client, err := oauth.NewOAuthClient(&oauth.OAuthConfig{
		PublicURL:  savesRouterOrigin,
		Scopes:     []string{"atproto"},
		PLCURL:     "http://127.0.0.1:1",
		SealSecret: "MTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI=",
	}, ordinary)
	require.NoError(t, err)
	handler := oauth.NewOAuthHandler(client, ordinary, oauth.WithSavesAuthorization(oauth.SavesAuthorizationConfig{
		Scopes:         []string{"atproto", "space:social.coves.feed.saves?authority=self&skey=self&action=read&action=create&action=delete&collection=social.coves.feed.bookmark&manage=create"},
		ConsentVersion: "saves-consent-test-1",
		Store:          emptySavesStore{oauth.NewPostgresSavesAuthorizationStore(nil, nil)},
	}))
	mux := chi.NewRouter()
	routes.RegisterOAuthRoutes(mux, handler, []string{savesRouterOrigin})
	return mux, client, ordinary
}

// Rate-limited auth responses are private and uncacheable too, on the shared
// callback as well as the saves routes.
func TestPrivateSavesRateLimitedAuthResponsesArePrivateNoStore(t *testing.T) {
	cases := []struct {
		name, method, path string
		limit              int
	}{
		{"shared callback", http.MethodGet, "/oauth/callback?state=unknown&code=x", 10},
		{"saves disclosure", http.MethodGet, "/oauth/authorize?purpose=saves", 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, _, _ := savesRouter(t)
			var response *httptest.ResponseRecorder
			for range tc.limit + 1 {
				request := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Origin", savesRouterOrigin)
				request.RemoteAddr = "192.0.2.21:40000"
				response = httptest.NewRecorder()
				mux.ServeHTTP(response, request)
			}
			require.Equal(t, http.StatusTooManyRequests, response.Code, "the request past the limit is rejected")
			assert.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
		})
	}
}

// The retention link the disclosure hands out resolves through the router to
// the local draft page for this disclosure version, without a session.
func TestPrivateSavesDisclosureRetentionLinkResolvesThroughRouter(t *testing.T) {
	mux, client, ordinary := savesRouter(t)
	const did, sessionID = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa", "ordinary-mobile"
	require.NoError(t, ordinary.SaveSession(context.Background(), indigooauth.ClientSessionData{
		AccountDID: syntax.DID(did), SessionID: sessionID, HostURL: "https://pds.example.invalid",
		AuthServerURL: "https://pds.example.invalid", Scopes: []string{"atproto"},
	}))
	token, err := client.SealSession(did, sessionID, time.Hour)
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodGet, "/oauth/authorize?purpose=saves", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	request.RemoteAddr = "192.0.2.22:40000"
	disclosure := httptest.NewRecorder()
	mux.ServeHTTP(disclosure, request)
	require.Equal(t, http.StatusOK, disclosure.Code)
	var settings map[string]any
	require.NoError(t, json.Unmarshal(disclosure.Body.Bytes(), &settings))
	for _, key := range []string{"csrf_token", "enable_label", "cancel_label", "authorization_url"} {
		_, present := settings[key]
		assert.False(t, present, "unexpected Settings field %s", key)
	}
	for _, prompt := range []string{"enable private saves", "allow this instance to read and sync"} {
		assert.False(t, strings.Contains(strings.ToLower(disclosure.Body.String()), prompt), "unexpected consent prompt: %s", prompt)
	}
	retentionURL, ok := settings["retention_url"].(string)
	require.True(t, ok)
	require.Equal(t, "/oauth/authorize/retention", retentionURL)

	retention := httptest.NewRequest(http.MethodGet, retentionURL, nil)
	retention.RemoteAddr = "192.0.2.23:40000"
	page := httptest.NewRecorder()
	mux.ServeHTTP(page, retention)
	require.Equal(t, http.StatusOK, page.Code, page.Body.String())
	assert.Equal(t, "private, no-store", page.Header().Get("Cache-Control"))
	assert.True(t, strings.HasPrefix(page.Header().Get("Content-Type"), "text/html"))
	assert.Contains(t, page.Body.String(), "saves-consent-test-1", "the page is the draft for the disclosed version")
	assert.Contains(t, page.Body.String(), "coves.example", "the page names this instance")
	assert.NotContains(t, page.Body.String(), "Disconnect in Settings")
	assert.Contains(t, page.Body.String(), "private archive")
	assert.Contains(t, page.Body.String(), "originals")
	assert.NotContains(t, page.Body.String(), "session you enable it from")
}
