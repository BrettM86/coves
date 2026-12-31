package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertNoLoginSideEffects(t *testing.T, f *savesFixture, response *httptest.ResponseRecorder) {
	t.Helper()
	for _, cookie := range response.Result().Cookies() {
		assert.NotEqual(t, "coves_session", cookie.Name, "saves responses must not sign anybody in")
	}
	assert.Zero(t, f.Ordinary.sessionSaves, "saves credentials must not reach the ordinary OAuth store")
	assert.Zero(t, f.Effects.indexed, "saves must not run login indexing")
	assert.Zero(t, f.Effects.profile, "saves must not run the login profile hook")
	assert.Zero(t, f.Ordinary.claims, "saves must not consume an ordinary web login binding")
}

func metadataScopes(t *testing.T, h *OAuthHandler) (string, []string) {
	t.Helper()
	response := httptest.NewRecorder()
	h.HandleClientMetadata(response, httptest.NewRequest(http.MethodGet, "/oauth-client-metadata.json", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var metadata struct {
		ClientID string `json:"client_id"`
		Scope    string `json:"scope"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &metadata))
	return metadata.ClientID, strings.Fields(metadata.Scope)
}

func TestPrivateSavesMetadataDeclaresUnionOnceUnderOneClientID(t *testing.T) {
	enabled := newSavesFixture(t)
	clientID, scopes := metadataScopes(t, enabled.Handler)
	assert.Equal(t, "https://coves.example/oauth-client-metadata.json", clientID)
	assert.ElementsMatch(t, append(append([]string(nil), covesOrdinaryScopes...), savesScope), scopes,
		"enabled metadata declares the ordinary scopes and the saves scope, atproto once")
	assert.Equal(t, covesOrdinaryScopes, enabled.Client.Config.Scopes, "enabling saves must not mutate the ordinary configuration")
	assert.Equal(t, covesOrdinaryScopes, enabled.Client.ClientApp.Config.Scopes)

	for name, option := range map[string]func(*savesHandlerOptions){
		"disabled":    func(o *savesHandlerOptions) { o.disabled = true },
		"missing key": func(o *savesHandlerOptions) { o.nilStore = true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newSavesFixture(t, option)
			disabledID, disabledScopes := metadataScopes(t, f.Handler)
			assert.Equal(t, clientID, disabledID, "one client ID whether saves is on or off")
			assert.ElementsMatch(t, covesOrdinaryScopes, disabledScopes)
		})
	}
}

// Eligible web and S256 mobile sign-ins include the owner scope.
func TestPrivateSavesLoginPARsIncludeOwnerScope(t *testing.T) {
	f := newSavesFixture(t)
	startScopeWebLogin(t, &scopeLoginFixture{Handler: f.Handler}, savesOwnerHandle)
	startScopeWebLogin(t, &scopeLoginFixture{Handler: f.Handler}, "moderator.example.invalid")
	start := startMobileChallengeLogin(f.Handler, savesOwnerHandle, loginSavesChallenge())
	require.Equal(t, http.StatusFound, start.Code)

	scopes, hints := f.PARs()
	require.Equal(t, []string{savesOwnerHandle, "moderator.example.invalid", savesOwnerHandle}, hints)
	union := append(append([]string(nil), covesOrdinaryScopes...), savesScope)
	for i, requested := range scopes {
		assert.ElementsMatch(t, union, requested, "PAR %d", i)
	}
}

func loginSavesChallenge() url.Values {
	return url.Values{"code_challenge": {s256(savesMobileVerifier)}, "code_challenge_method": {"S256"}, "state": {loginAppState}}
}

type savesMobilePersistenceFailureStore struct {
	*diagnosticStore
}

func (s *savesMobilePersistenceFailureStore) SaveMobileOAuthData(context.Context, string, MobileOAuthData) error {
	return errors.New("fixture mobile data persistence failed")
}

func TestPrivateSavesMobileLoginPersistenceFailureStopsProviderNavigation(t *testing.T) {
	for _, operation := range []string{"auth request", "mobile data"} {
		t.Run(operation, func(t *testing.T) {
			f := newSavesFixture(t)
			store := attachDiagnosticStore(f.Handler, f.Ordinary.webFlowRecordingStore)
			if operation == "auth request" {
				store.authSaveError = privateDatabaseError()
			} else {
				wrapper := NewMobileAwareStoreWrapper(&savesMobilePersistenceFailureStore{store})
				f.Handler.store, f.Handler.mobileStore, f.Client.ClientApp.Store = wrapper, wrapper, wrapper
			}

			response := startMobileChallengeLogin(f.Handler, savesOwnerHandle, loginSavesChallenge())

			require.Equal(t, http.StatusInternalServerError, response.Code)
			assert.NotContains(t, response.Header().Get("Location"), "/authorize", "failed persistence must not navigate to the provider")
			assert.NotContains(t, response.Body.String(), "/authorize", "failed persistence must not publish a provider navigation link")
			var activeCookies []string
			for _, cookie := range response.Result().Cookies() {
				if cookie.MaxAge >= 0 {
					activeCookies = append(activeCookies, cookie.Name)
				}
			}
			assert.Empty(t, activeCookies, "failed persistence must not publish initiation cookies")
		})
	}
}

func TestPrivateSavesLoginPilot(t *testing.T) {
	f, _, change := pilotSession(t)
	for _, control := range []string{"off", "pilot " + savesOwnerDID, "delayed", "on"} {
		change(control)
		startScopeWebLogin(t, &scopeLoginFixture{Handler: f.Handler}, savesOwnerHandle)
	}
	par, _ := f.PARs()
	require.Len(t, par, 4)
	for _, scopes := range par[:3] {
		assert.ElementsMatch(t, covesOrdinaryScopes, scopes)
	}
	assert.ElementsMatch(t, append(append([]string(nil), covesOrdinaryScopes...), savesScope), par[3])
}

func TestPrivateSavesDisabledOrDeclinedLeavesSignInUsable(t *testing.T) {
	t.Run("disabled and missing key", func(t *testing.T) {
		for _, option := range []func(*savesHandlerOptions){
			func(o *savesHandlerOptions) { o.disabled = true },
			func(o *savesHandlerOptions) { o.nilStore = true },
		} {
			f := newSavesFixture(t, option)
			caller := f.Session(savesOwnerDID, "ordinary", false)
			disclosure, _ := f.Disclosure(caller)
			assert.Equal(t, http.StatusNotFound, disclosure.Code)
			scopes, _ := f.PARs()
			assert.Empty(t, scopes)
			assert.ErrorIs(t, f.Handler.CheckSavesPermission(context.Background(), caller.DID, caller.SessionID), ErrSavesNotAuthorized)
			assert.True(t, f.signInUsable(caller))
			startScopeWebLogin(t, &scopeLoginFixture{Handler: f.Handler}, savesOwnerHandle)
			scopes, _ = f.PARs()
			require.Len(t, scopes, 1)
			assert.ElementsMatch(t, covesOrdinaryScopes, scopes[0])
		}
	})
}

func TestPrivateSavesDisclosureNamesInstanceAccountVersionAndRetention(t *testing.T) {
	f := newSavesFixture(t)
	caller := f.Session(savesOwnerDID, "ordinary", true)
	response, disclosure := f.Disclosure(caller)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, SavesPurpose, disclosure.Purpose)
	assert.Equal(t, savesVersion, disclosure.ConsentVersion)
	assert.Equal(t, "coves.example", disclosure.Instance)
	assert.Equal(t, savesOwnerHandle, disclosure.Account)
	retention, err := url.Parse(disclosure.RetentionURL)
	require.NoError(t, err)
	assert.Contains(t, []string{"", "coves.example"}, retention.Host, "the retention link stays on this instance")
	assert.NotContains(t, []string{"", "/"}, retention.Path)

	unauthenticated, _ := f.Disclosure(nil)
	assert.Equal(t, http.StatusUnauthorized, unauthenticated.Code)
}

func grantFor(t *testing.T, f *savesFixture, caller *savesCaller) string {
	t.Helper()
	discoveryGrant(t, f, caller, "saves-fixture-access")
	sessions := f.Private.liveSessions()
	require.Len(t, sessions, 1)
	return sessions[0]
}

func TestPrivateSavesPermissionRequiresThisActiveIndividuallyAuthorizedSession(t *testing.T) {
	f := newSavesFixture(t)
	authorized := f.Session(savesOwnerDID, "authorized-tab", true)
	sibling := f.Session(savesOwnerDID, "sibling-tab", true)
	moderator := f.Session(savesModeratorDID, "moderator-tab", true)
	grantKey := grantFor(t, f, authorized)
	grantDID, grantSessionID, _ := strings.Cut(grantKey, "|")
	ctx := context.Background()

	require.NoError(t, f.Handler.CheckSavesPermission(ctx, authorized.DID, authorized.SessionID))
	_, otherInstance := f.newHandler(withPublicURL("https://other.example"))
	for name, check := range map[string]error{
		"sibling same-DID session":   f.Handler.CheckSavesPermission(ctx, sibling.DID, sibling.SessionID),
		"background grant session":   f.Handler.CheckSavesPermission(ctx, syntax.DID(grantDID), grantSessionID),
		"moderator identity":         f.Handler.CheckSavesPermission(ctx, moderator.DID, moderator.SessionID),
		"owner DID, moderator tab":   f.Handler.CheckSavesPermission(ctx, authorized.DID, moderator.SessionID),
		"other instance, same store": otherInstance.CheckSavesPermission(ctx, authorized.DID, authorized.SessionID),
	} {
		assert.ErrorIs(t, check, ErrSavesNotAuthorized, name)
	}

	require.NoError(t, f.Ordinary.DeleteSession(ctx, authorized.DID, authorized.SessionID))
	assert.ErrorIs(t, f.Handler.CheckSavesPermission(ctx, authorized.DID, authorized.SessionID), ErrSavesNotAuthorized,
		"an expired or ended ordinary session no longer carries the grant")
}

func TestPrivateSavesScopeRule(t *testing.T) {
	required := []string{"atproto", savesScope}
	owner := syntax.DID(savesOwnerDID)
	cases := []struct {
		name    string
		granted string
		want    bool
	}{
		{"exact request", "atproto " + savesScope, true},
		{"issuer-normalized owner and reordered", savesNormalizedScope + " atproto", true},
		{"narrowed refresh to atproto", "atproto", false},
		{"no atproto", savesNormalizedScope, false},
		{"other authority", "atproto " + strings.Replace(savesNormalizedScope, savesOwnerDID, savesModeratorDID, 1), false},
		{"delete dropped", "atproto " + strings.Replace(savesNormalizedScope, "action=delete&", "", 1), false},
		{"read dropped", "atproto " + strings.Replace(savesNormalizedScope, "action=read&", "", 1), false},
		{"creation dropped", "atproto " + strings.Replace(savesNormalizedScope, "&manage=create", "", 1), false},
		{"other collection", "atproto " + strings.Replace(savesNormalizedScope, "feed.bookmark", "feed.vote", 1), false},
		{"other Space type", "atproto " + strings.Replace(savesNormalizedScope, "feed.saves?", "feed.other?", 1), false},
		{"other Space key", "atproto " + strings.Replace(savesNormalizedScope, "skey=self", "skey=archive", 1), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, savesScopeSatisfied(required, strings.Fields(tc.granted), owner))
		})
	}
}
