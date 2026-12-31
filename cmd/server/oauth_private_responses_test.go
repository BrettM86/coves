package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"Coves/internal/api/routes"
	"Coves/internal/atproto/oauth"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// unavailableSessionStore fails every session read, as during a store outage.
type unavailableSessionStore struct{ indigooauth.ClientAuthStore }

func (unavailableSessionStore) GetSession(context.Context, syntax.DID, string) (*indigooauth.ClientSessionData, error) {
	return nil, errors.New("session store unavailable")
}

// Auth responses answered before or outside the route middleware (the global
// limiter's 429, the router's 405 and a logout store outage) are still
// private, no-store; ordinary paths are left alone.
func TestNewRouter_OAuthResponsesArePrivateNoStoreBeforeRouting(t *testing.T) {
	const origin = "https://coves.example"
	store := unavailableSessionStore{indigooauth.NewMemStore()}
	client, err := oauth.NewOAuthClient(&oauth.OAuthConfig{
		PublicURL:  origin,
		Scopes:     []string{"atproto"},
		PLCURL:     "http://127.0.0.1:1",
		SealSecret: "MTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI=",
	}, store)
	if err != nil {
		t.Fatalf("NewOAuthClient: %v", err)
	}
	token, err := client.SealSession("did:plc:privateresponses", "session-1", time.Hour)
	if err != nil {
		t.Fatalf("SealSession: %v", err)
	}
	r := newRouter(nil)
	routes.RegisterOAuthRoutes(r, oauth.NewOAuthHandler(client, store), []string{origin})

	serve := func(method, path, remoteAddr string, cookie *http.Cookie) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, nil)
		request.RemoteAddr = remoteAddr
		if cookie != nil {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		r.ServeHTTP(response, request)
		return response
	}
	assertPrivate := func(t *testing.T, response *httptest.ResponseRecorder, status int) {
		t.Helper()
		if response.Code != status {
			t.Fatalf("status = %d, want %d", response.Code, status)
		}
		if got := response.Header().Get("Cache-Control"); got != "private, no-store" {
			t.Fatalf("Cache-Control = %q, want private, no-store", got)
		}
	}

	t.Run("callback 405", func(t *testing.T) {
		assertPrivate(t, serve(http.MethodPost, "/oauth/callback", "192.0.2.31:40000", nil), http.StatusMethodNotAllowed)
	})
	t.Run("logout 503", func(t *testing.T) {
		cookie := &http.Cookie{Name: "coves_session", Value: token}
		assertPrivate(t, serve(http.MethodPost, "/oauth/logout", "192.0.2.32:40000", cookie), http.StatusServiceUnavailable)
	})
	t.Run("global 429", func(t *testing.T) {
		const remoteAddr = "192.0.2.33:40000"
		for range globalRateLimit {
			response := serve(http.MethodGet, "/not-an-auth-path", remoteAddr, nil)
			if got := response.Header().Get("Cache-Control"); got != "" {
				t.Fatalf("ordinary path Cache-Control = %q, want none", got)
			}
		}
		assertPrivate(t, serve(http.MethodGet, "/oauth/callback?state=s&code=c", remoteAddr, nil), http.StatusTooManyRequests)
	})
}
