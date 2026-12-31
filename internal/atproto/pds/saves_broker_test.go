package pds_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/pds"
)

func TestBrokerPolicyChangesDuringTokenRefresh(t *testing.T) {
	var changed, minted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/xrpc/com.atproto.space.getSpace":
			policy := "personalspace"
			if changed.Load() {
				policy = "memberspace"
			}
			_, _ = fmt.Fprintf(w, `{"space":%q,"policy":{"$type":"com.atproto.%s.policy"}}`, discoverySpace, policy)
		case "/xrpc/com.atproto.space.getDelegationToken":
			if r.Header.Get("Authorization") != "DPoP replacement" {
				w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			minted.Store(true)
			_, _ = w.Write([]byte(`{"token":"obsolete"}`))
		case "/token":
			assert.Equal(t, "refresh_token", r.FormValue("grant_type"))
			changed.Store(true)
			_, _ = w.Write([]byte(`{"access_token":"replacement"}`))
		default:
			t.Error("unexpected endpoint")
		}
	}))
	defer server.Close()
	key, err := atcrypto.GeneratePrivateKeyP256()
	require.NoError(t, err)
	session := oauth.ClientSession{
		Client: server.Client(), Config: &oauth.ClientConfig{ClientID: "https://client.invalid"}, DPoPPrivateKey: key,
		Data: &oauth.ClientSessionData{AccountDID: discoveryOwner, AuthServerTokenEndpoint: server.URL + "/token", AccessToken: "old", RefreshToken: "refresh"},
		PersistSessionCallback: func(_ context.Context, data *oauth.ClientSessionData) {
			assert.Equal(t, "replacement", data.AccessToken)
		},
	}
	token, err := pds.FetchSavesDelegation(t.Context(), server.URL, discoveryOwner, func(r *http.Request) (*http.Response, error) {
		return session.DoWithAuth(session.Client, r, syntax.NSID(strings.TrimPrefix(r.URL.Path, "/xrpc/")))
	})
	require.True(t, minted.Load())
	require.Empty(t, token)
	require.Error(t, err)
}

func TestBrokerChecksPolicyBeforeMinting(t *testing.T) {
	for _, tc := range []struct {
		name, policy, body string
		status             int
	}{
		{"personal", "personalspace", `{"token":"private-proof"}`, 200},
		{"policy changed", "memberspace", `{"token":"private-proof"}`, 200},
		{"ambiguous token", "personalspace", `{"token":"private-proof","token":"other"}`, 200},
		{"outage", "personalspace", `{"message":"provider-detail-3f9c","token":"private-proof"}`, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var verified atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, url.Values{"space": {discoverySpace}}, r.URL.Query())
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/xrpc/com.atproto.space.getSpace":
					verified.Store(tc.policy == "personalspace")
					_, _ = fmt.Fprintf(w, `{"space":%q,"policy":{"$type":"com.atproto.%s.policy"}}`, discoverySpace, tc.policy)
				case "/xrpc/com.atproto.space.getDelegationToken":
					assert.True(t, verified.Load(), "no token request before current personal policy")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				default:
					t.Errorf("unexpected PDS endpoint %q", r.URL.Path)
				}
			}))
			defer server.Close()
			token, err := pds.FetchSavesDelegation(t.Context(), server.URL, discoveryOwner, server.Client().Do)
			if tc.name == "personal" {
				require.NoError(t, err)
				require.Equal(t, "private-proof", token)
				return
			}
			require.Error(t, err)
			require.Empty(t, token)
			for _, private := range []string{discoverySpace, discoveryLeak, "private-proof"} {
				assert.NotContains(t, err.Error(), private)
			}
		})
	}
}
