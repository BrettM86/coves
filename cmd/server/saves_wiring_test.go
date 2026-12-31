package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"Coves/internal/atproto/oauth"
	"Coves/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const wiringSavesScope = "space:social.coves.feed.saves?authority=self&skey=self&action=read&action=create&action=delete&collection=social.coves.feed.bookmark&manage=create"

// savesWiredHandler builds the production OAuth client (confidential, named
// HTTPS client ID) through buildAuth and the handler with the production
// saves options, under the given saves configuration.
func savesWiredHandler(t *testing.T, saves config.SavesConfig) (*application, *oauth.OAuthHandler) {
	t.Helper()
	a := savesWiringApplication(saves)
	require.NoError(t, a.buildAuth())
	return a, oauth.NewOAuthHandler(a.oauthClient, a.oauthStore, a.savesAuthorizationOptions()...)
}

func savesWiringApplication(saves config.SavesConfig) *application {
	a := &application{cfg: &config.Config{
		OAuth: config.OAuthConfig{
			PublicURL:                 "https://coves.example",
			SealSecret:                "MTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI=",
			ClientPrivateKeyMultibase: "z42tn7PHdrLvcwoYGtY71n4g56NcQ3vJn3W5NNJV9mmqDL68",
			ClientKeyID:               "coves-wiring-test",
		},
		Saves: saves,
	}}
	a.cfg.Identity.PLCURL = "https://plc.example.invalid"
	return a
}

// The production wiring keeps the one client's default request scopes exactly
// oauthScopes() whether saves is enabled, disabled or missing its key; only an
// enabled, keyed configuration adds the saves scope to the metadata and serves
// enrollment.
func TestPrivateSavesProductionWiringKeepsOrdinaryScopesExact(t *testing.T) {
	const savesKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=" // 32 bytes, base64
	cases := []struct {
		name    string
		saves   config.SavesConfig
		enabled bool
	}{
		{"enabled with dedicated key", config.SavesConfig{AuthorizationEnabled: true, CredentialKey: savesKey, ConsentVersion: "saves-consent-draft-1"}, true},
		{"enabled, key missing", config.SavesConfig{AuthorizationEnabled: true, ConsentVersion: "saves-consent-draft-1"}, false},
		{"enabled, key malformed", config.SavesConfig{AuthorizationEnabled: true, CredentialKey: "not-a-key", ConsentVersion: "saves-consent-draft-1"}, false},
		{"disabled with key", config.SavesConfig{CredentialKey: savesKey, ConsentVersion: "saves-consent-draft-1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, handler := savesWiredHandler(t, tc.saves)
			assert.Equal(t, oauthScopes(), a.oauthClient.ClientApp.Config.Scopes, "base scopes exclude the optional Saves offer")
			assert.Equal(t, oauthScopes(), a.oauthClient.Config.Scopes)

			metadata := httptest.NewRecorder()
			handler.HandleClientMetadata(metadata, httptest.NewRequest(http.MethodGet, "/oauth-client-metadata.json", nil))
			require.Equal(t, http.StatusOK, metadata.Code, metadata.Body.String())
			var declared struct {
				ClientID string `json:"client_id"`
				Scope    string `json:"scope"`
			}
			require.NoError(t, json.Unmarshal(metadata.Body.Bytes(), &declared))
			assert.Equal(t, "https://coves.example/oauth-client-metadata.json", declared.ClientID, "one client ID in every configuration")
			want := oauthScopes()
			if tc.enabled {
				want = append(want, wiringSavesScope)
			}
			assert.ElementsMatch(t, want, strings.Fields(declared.Scope))

			assert.Equal(t, tc.enabled, handler.SavesDiscoveryWake() != nil, "private workers require enabled authorization and a usable key")
			assert.Equal(t, oauthScopes(), a.oauthClient.ClientApp.Config.Scopes, "serving saves never mutates the ordinary scopes")
		})
	}
}
