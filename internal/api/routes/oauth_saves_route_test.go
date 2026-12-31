package routes_test

import (
	"context"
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

// The store has no database: metadata and callback routing remain available
// while private grants are paused waiting for the startup marker.
type emptySavesStore struct {
	*oauth.PostgresSavesAuthorizationStore
}

func (emptySavesStore) GetSavesAuthorization(context.Context, string) (*oauth.SavesAuthorization, error) {
	return nil, oauth.ErrSavesAuthorizationNotFound
}

// Auth and settings responses, including errors and router-generated
// rejections, are private and uncacheable.
func TestPrivateSavesOAuthRoutesAreRegisteredPrivateNoStore(t *testing.T) {
	const origin = "https://coves.example"
	client, err := oauth.NewOAuthClient(&oauth.OAuthConfig{
		PublicURL:  origin,
		Scopes:     []string{"atproto"},
		PLCURL:     "http://127.0.0.1:1",
		SealSecret: "MTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI=",
	}, indigooauth.NewMemStore())
	require.NoError(t, err)
	handler := oauth.NewOAuthHandler(client, indigooauth.NewMemStore(), oauth.WithSavesAuthorization(oauth.SavesAuthorizationConfig{
		Scopes:         []string{"atproto", "space:social.coves.feed.saves?authority=self&skey=self&action=read&action=create&action=delete&collection=social.coves.feed.bookmark&manage=create"},
		ConsentVersion: "saves-consent-test-1",
		Store:          emptySavesStore{oauth.NewPostgresSavesAuthorizationStore(nil, nil)},
	}))
	mux := chi.NewRouter()
	routes.RegisterOAuthRoutes(mux, handler, []string{origin})

	cases := []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/oauth/authorize?purpose=saves", http.StatusUnauthorized},
		{http.MethodPost, "/oauth/authorize", http.StatusMethodNotAllowed},
		{http.MethodPost, "/oauth/authorize/redeem", http.StatusNotFound},
		{http.MethodPost, "/oauth/authorize/cancel", http.StatusNotFound},
		{http.MethodPost, "/oauth/authorize/disconnect", http.StatusNotFound},
		{http.MethodPut, "/oauth/authorize", http.StatusMethodNotAllowed},
		{http.MethodGet, "/oauth/callback?state=unknown&code=x", http.StatusFound},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Origin", origin)
			request.RemoteAddr = "192.0.2.20:40000"
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			assert.Equal(t, tc.status, response.Code, response.Body.String())
			assert.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
		})
	}
}
