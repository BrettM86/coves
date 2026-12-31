package oauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// holdPARs makes the provider hold every PAR until want of them are in
// flight at once, then calls during while they are all held, then releases
// them. It returns a wait that fails the test if the overlap never happens.
func holdPARs(t *testing.T, f *savesFixture, want int, during func()) (wait func()) {
	t.Helper()
	var mu sync.Mutex
	arrived := 0
	all := make(chan struct{})
	release := make(chan struct{})
	inner := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/par" {
			mu.Lock()
			arrived++
			if arrived == want {
				close(all)
			}
			mu.Unlock()
			<-release
		}
		inner.ServeHTTP(w, r)
	})
	return func() {
		t.Helper()
		select {
		case <-all:
		case <-time.After(10 * time.Second):
			close(release)
			t.Fatalf("only %d of %d PARs were in flight together", arrived, want)
		}
		during()
		close(release)
	}
}

func sortedScopeSet(scopes []string) string {
	sorted := slices.Clone(scopes)
	slices.Sort(sorted)
	return strings.Join(sorted, " ")
}

func TestPrivateSavesLoginPARCutoff(t *testing.T) {
	for _, mode := range []string{"off", "delayed"} {
		for _, flow := range []string{"web", "mobile"} {
			t.Run(mode+"/"+flow, func(t *testing.T) {
				f, _, change := pilotSession(t)
				// The fixture normally returns the same request URI for every PAR.
				inner := f.server.Config.Handler
				f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/par" && strings.Contains(r.FormValue("scope"), savesScope) {
						inner.ServeHTTP(httptest.NewRecorder(), r)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusCreated)
						_, _ = w.Write([]byte(`{"request_uri":"urn:ietf:params:oauth:request_uri:combined","expires_in":60}`))
						return
					}
					inner.ServeHTTP(w, r)
				})
				wait := holdPARs(t, f, 1, func() { change(mode) })
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					if flow == "mobile" {
						done <- startMobileChallengeLogin(f.Handler, savesOwnerHandle, loginSavesChallenge())
						return
					}
					web := httptest.NewRecorder()
					f.Handler.HandleLogin(web, httptest.NewRequest(http.MethodGet, "/oauth/login?handle="+savesOwnerHandle+"&redirect=/", nil))
					done <- web
				}()
				wait()
				response := <-done
				require.Equal(t, http.StatusFound, response.Code)
				location, err := response.Result().Location()
				require.NoError(t, err)
				assert.Equal(t, "urn:ietf:params:oauth:request_uri:test", location.Query().Get("request_uri"))
				scopes, _ := f.PARs()
				require.Len(t, scopes, 2)
				assert.ElementsMatch(t, append(slices.Clone(covesOrdinaryScopes), savesScope), scopes[0])
				assert.ElementsMatch(t, covesOrdinaryScopes, scopes[1])
			})
		}
	}
}

// Web, S256 mobile and legacy mobile PARs in flight together on the one
// configured client each request their own exact scopes, and the metadata and
// ordinary configuration read mid-flight are unchanged.
func TestPrivateSavesOverlappingPARsKeepEachRequestScope(t *testing.T) {
	f := newSavesFixture(t)
	var midFlightMetadata []string
	var midFlightOrdinary []string
	wait := holdPARs(t, f, 3, func() {
		_, midFlightMetadata = metadataScopes(t, f.Handler)
		midFlightOrdinary = slices.Clone(f.Client.ClientApp.Config.Scopes)
	})

	web := httptest.NewRecorder()
	var mobile, legacy *httptest.ResponseRecorder
	var group sync.WaitGroup
	for _, run := range []func(){
		func() {
			f.Handler.HandleLogin(web, httptest.NewRequest(http.MethodGet, "/oauth/login?"+url.Values{"handle": {savesOwnerHandle}, "redirect": {"/"}}.Encode(), nil))
		},
		func() {
			mobile = startMobileChallengeLogin(f.Handler, savesOwnerHandle, loginSavesChallenge())
		},
		func() { legacy = startMobileChallengeLogin(f.Handler, savesOwnerHandle, nil) },
	} {
		group.Add(1)
		go func() {
			defer group.Done()
			run()
		}()
	}
	wait()
	group.Wait()

	require.Equal(t, http.StatusFound, web.Code, web.Body.String())
	require.Equal(t, http.StatusFound, mobile.Code, mobile.Body.String())
	require.Equal(t, http.StatusFound, legacy.Code, legacy.Body.String())

	scopes, _ := f.PARs()
	var requested []string
	for _, par := range scopes {
		requested = append(requested, sortedScopeSet(par))
	}
	assert.ElementsMatch(t, []string{
		sortedScopeSet(append(slices.Clone(covesOrdinaryScopes), savesScope)),
		sortedScopeSet(append(slices.Clone(covesOrdinaryScopes), savesScope)),
		sortedScopeSet(covesOrdinaryScopes),
	}, requested, "each overlapping PAR requests exactly its own scopes")
	assert.ElementsMatch(t, append(slices.Clone(covesOrdinaryScopes), savesScope), midFlightMetadata,
		"metadata read while the PARs are in flight declares the union")
	assert.Equal(t, covesOrdinaryScopes, midFlightOrdinary, "the ordinary configuration is not mutated during a saves PAR")
	assert.Equal(t, covesOrdinaryScopes, f.Client.ClientApp.Config.Scopes)
}

// refreshingResource serves one saves resource that answers the first call
// with an expired-token challenge, and a token endpoint whose refresh grants
// refreshScope. It records the access tokens the resource sees after the
// challenge.
type refreshingResource struct {
	mu            sync.Mutex
	retries       []string
	refreshes     int
	refreshScope  string
	refreshedWith string
}

func (resource *refreshingResource) install(f *savesFixture) {
	inner := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token" && r.Method == http.MethodPost:
			if err := r.ParseForm(); err == nil && r.PostForm.Get("grant_type") == "refresh_token" {
				resource.mu.Lock()
				resource.refreshes++
				resource.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"saves-refreshed-refresh","token_type":"DPoP","expires_in":3600,"scope":%q,"sub":%q}`,
					resource.refreshedWith, resource.refreshScope, savesOwnerDID)
				return
			}
		case r.URL.Path == "/xrpc/com.atproto.space.listRecords":
			authorization := r.Header.Get("Authorization")
			if authorization == "DPoP saves-fixture-access" {
				w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token", error_description="expired"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			resource.mu.Lock()
			resource.retries = append(resource.retries, authorization)
			resource.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"records":[]}`))
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// A saves resource call whose token refresh comes back narrowed must not be
// retried with the narrowed token, and the grant must not stay active; a
// refresh that keeps the (issuer-normalized) saves scopes retries and stays
// usable.
func TestPrivateSavesNarrowedRefreshNeverAuthorizesRetryOrStaysActive(t *testing.T) {
	cases := []struct {
		name         string
		refreshScope string
		usable       bool
	}{
		{"narrowed to atproto", "atproto", false},
		{"saves Space dropped delete", "atproto " + strings.Replace(savesNormalizedScope, "action=delete&", "", 1), false},
		{"same scopes, issuer-normalized", savesNormalizedScope + " atproto", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSavesFixture(t)
			caller := f.Session(savesOwnerDID, "ordinary-web", true)
			grantKey := grantFor(t, f, caller)
			_, grantSessionID, _ := strings.Cut(grantKey, "|")
			ctx := context.Background()
			require.NoError(t, f.Handler.CheckSavesPermission(ctx, caller.DID, caller.SessionID))

			resource := &refreshingResource{refreshScope: tc.refreshScope, refreshedWith: "saves-refreshed-access"}
			resource.install(f)
			operationErr := RunSessionOperation(ctx, f.Handler.savesClientApp(f.Private), syntax.DID(savesOwnerDID), grantSessionID,
				func(session *indigooauth.ClientSession) error {
					request, err := http.NewRequestWithContext(ctx, http.MethodGet, session.Data.HostURL+"/xrpc/com.atproto.space.listRecords", nil)
					if err != nil {
						return err
					}
					response, err := session.DoWithAuth(session.Client, request, syntax.NSID("com.atproto.space.listRecords"))
					if err != nil {
						return err
					}
					_ = response.Body.Close()
					if response.StatusCode != http.StatusOK {
						return errors.New("saves resource call was not authorized")
					}
					return nil
				})

			resource.mu.Lock()
			retries, refreshes := slices.Clone(resource.retries), resource.refreshes
			resource.mu.Unlock()
			require.Equal(t, 1, refreshes, "the expired-token challenge drives exactly one refresh")
			if tc.usable {
				assert.NoError(t, operationErr)
				assert.Equal(t, []string{"DPoP saves-refreshed-access"}, retries, "an intact grant retries with its refreshed token")
				assert.NoError(t, f.Handler.CheckSavesPermission(ctx, caller.DID, caller.SessionID), "an intact refreshed grant stays usable")
				assert.Contains(t, f.Private.phases(), SavesPhaseActive)
				return
			}
			assert.Error(t, operationErr, "a narrowed refresh fails the saves operation")
			assert.Empty(t, retries, "a narrowed token must never authorize the resource retry")
			assert.ErrorIs(t, f.Handler.CheckSavesPermission(ctx, caller.DID, caller.SessionID), ErrSavesNotAuthorized)
			assert.NotContains(t, f.Private.phases(), SavesPhaseActive, "a narrowed grant must not persist as active")
			assert.ErrorIs(t, f.Handler.CheckSavesPermission(ctx, caller.DID, caller.SessionID), ErrSavesReconnect)
			f.Private.revoke(caller.DID, savesOrigin)
			assert.NotErrorIs(t, f.Handler.CheckSavesPermission(ctx, caller.DID, caller.SessionID), ErrSavesReconnect)
			assert.True(t, f.signInUsable(caller), "losing saves access leaves sign-in usable")
		})
	}
}
