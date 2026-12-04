package oauth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func startScopeWebLogin(t *testing.T, fixture *scopeLoginFixture, identifier string) {
	t.Helper()
	response := httptest.NewRecorder()
	fixture.Handler.HandleLogin(response, httptest.NewRequest(http.MethodGet, "/oauth/login?"+url.Values{"handle": {identifier}, "redirect": {"/"}}.Encode(), nil))
	require.Equal(t, http.StatusFound, response.Code, response.Body.String())
}

func startScopeMobileLogin(t *testing.T, fixture *scopeLoginFixture, identifier string) {
	t.Helper()
	response := httptest.NewRecorder()
	fixture.Handler.HandleMobileLogin(response, httptest.NewRequest(http.MethodGet, "/oauth/mobile/login?"+url.Values{"handle": {identifier}, "redirect_uri": {"social.coves:/callback"}}.Encode(), nil))
	require.Equal(t, http.StatusFound, response.Code, response.Body.String())
}

// B3: the web login start requests exactly the base scopes, whichever PDS
// hosts the account (including the production Coves PDS origins).
func TestHandleLogin_RequestsOnlyBaseScopes(t *testing.T) {
	cases := []struct {
		name       string
		identifier string
		pdsURL     string // empty: server login, no account
	}{
		{"DID document on pds.coves.me", "alice.example.com", "https://pds.coves.me"},
		{"DID document on coves.me", "alice.example.com", "https://coves.me"},
		{"DID document on another PDS", "alice.example.com", "https://pds.example.net"},
		{"server login to coves.me", "https://coves.me", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newScopeLoginFixture(t)
			const did = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
			if tc.pdsURL != "" {
				fixture.AddAccount(did, tc.identifier, tc.pdsURL)
			}
			startScopeWebLogin(t, fixture, tc.identifier)
			scopes := fixture.PARScopes()
			require.Len(t, scopes, 1)
			assert.ElementsMatch(t, []string{"atproto", "transition:generic"}, scopes[0])

			// A handle login sends the handle as the login hint and binds the
			// auth request to the resolved DID (indigo's callback checks the
			// token subject against it); a server login does neither.
			wantHint, wantDID := tc.identifier, did
			if tc.pdsURL == "" {
				wantHint, wantDID = "", ""
			}
			assert.Equal(t, []string{wantHint}, fixture.PARLoginHints())
			assert.Equal(t, []string{wantDID}, fixture.SavedAccountDIDs(t))
		})
	}
}

// B3: consecutive logins on one handler and client each request exactly the
// base scopes and leave the configured scope lists unchanged.
func TestHandleLogin_ConsecutiveLoginsKeepBaseScopes(t *testing.T) {
	fixture := newScopeLoginFixture(t)
	fixture.AddAccount("did:plc:aaaaaaaaaaaaaaaaaaaaaaaa", "alice.example.com", "https://pds.coves.me")
	fixture.AddAccount("did:plc:bbbbbbbbbbbbbbbbbbbbbbbb", "bob.example.net", "https://pds.example.net")

	startScopeWebLogin(t, fixture, "alice.example.com")
	startScopeWebLogin(t, fixture, "bob.example.net")

	scopes := fixture.PARScopes()
	require.Len(t, scopes, 2)
	assert.ElementsMatch(t, []string{"atproto", "transition:generic"}, scopes[0])
	assert.ElementsMatch(t, []string{"atproto", "transition:generic"}, scopes[1])
	assert.Equal(t, []string{"atproto", "transition:generic"}, fixture.Client.Config.Scopes)
	assert.Equal(t, []string{"atproto", "transition:generic"}, fixture.Client.ClientApp.Config.Scopes)
}

// B3: the mobile login start requests exactly the base scopes.
func TestHandleMobileLogin_RequestsOnlyBaseScopes(t *testing.T) {
	cases := []struct {
		name   string
		pdsURL string
	}{
		{"DID document on pds.coves.me", "https://pds.coves.me"},
		{"DID document on coves.me", "https://coves.me"},
		{"DID document on another PDS", "https://pds.example.net"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newScopeLoginFixture(t)
			fixture.AddAccount("did:plc:aaaaaaaaaaaaaaaaaaaaaaaa", "alice.example.com", tc.pdsURL)
			startScopeMobileLogin(t, fixture, "alice.example.com")
			scopes := fixture.PARScopes()
			require.Len(t, scopes, 1)
			assert.ElementsMatch(t, []string{"atproto", "transition:generic"}, scopes[0])
			assert.Equal(t, []string{"alice.example.com"}, fixture.PARLoginHints())
			assert.Equal(t, []string{"did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"}, fixture.SavedAccountDIDs(t))
		})
	}
}
