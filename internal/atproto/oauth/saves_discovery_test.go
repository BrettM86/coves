package oauth

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const discoveryGetSpace = "/xrpc/com.atproto.space.getSpace?space=at:space/" + savesOwnerDID + "/social.coves.feed.saves/self"

// discoveryResource records the authorization of every request reaching a
// provider resource.
type discoveryResource struct {
	mu             sync.Mutex
	authorizations []string
}

func installDiscoveryResource(f *savesFixture, redirect bool) *discoveryResource {
	resource := &discoveryResource{}
	inner := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/xrpc/") {
			resource.mu.Lock()
			resource.authorizations = append(resource.authorizations, r.Header.Get("Authorization"))
			resource.mu.Unlock()
			assert.NotEmpty(f.t, r.Header.Get("DPoP"))
			if redirect && r.URL.Path == "/xrpc/com.atproto.space.getSpace" {
				http.Redirect(w, r, "/xrpc/elsewhere", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		inner.ServeHTTP(w, r)
	})
	return resource
}

func (r *discoveryResource) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.authorizations)
}

// discoveryGrant authorizes caller with a grant whose access token is access
// and returns the grant session ID.
func discoveryGrant(t *testing.T, f *savesFixture, caller *savesCaller, access string) string {
	t.Helper()
	response, _ := f.Disclosure(caller)
	require.Equal(t, http.StatusOK, response.Code)
	record := historicalCandidate(t, f.Private, caller, access)
	require.NoError(t, activateHistorical(t.Context(), f.Handler, record))
	return record.GrantSessionID
}

func discoveryGetSpaceThrough(ctx context.Context, host string, send SavesResourceRequest) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, host+discoveryGetSpace, nil)
	if err != nil {
		return err
	}
	response, err := send(request)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

func discoveryWorkGrants(works []SavesGrantWork) []string {
	var grants []string
	for _, work := range works {
		grants = append(grants, work.OwnerDID.String()+"|"+work.GrantSessionID)
	}
	return grants
}

func TestDiscoveryDoesNotFollowProviderRedirects(t *testing.T) {
	f := newSavesFixture(t)
	resource := installDiscoveryResource(f, true)
	discoveryGrant(t, f, f.Session(savesOwnerDID, "web", true), "web-access")
	work, err := f.Handler.SavesDiscoveryWork(t.Context())
	require.NoError(t, err)
	require.Len(t, work, 1)
	// Either return the 302 to the policy verifier or fail dispatch outright.
	_ = f.Handler.WithSavesGrant(t.Context(), work[0], discoveryGetSpaceThrough)
	assert.Equal(t, []string{"DPoP web-access"}, resource.calls(), "no request may reach the redirect destination")
}

func TestDiscoveryDeniedGrantPausesOnlyThatSession(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ctx := t.Context()
			f := newSavesFixture(t)
			inner := f.server.Config.Handler
			calls := make(chan string, 4)
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/xrpc/") {
					calls <- r.Header.Get("Authorization")
					w.WriteHeader(status)
					return
				}
				inner.ServeHTTP(w, r)
			})
			web := f.Session(savesOwnerDID, "web", true)
			discoveryGrant(t, f, web, "web-access")
			work, err := f.Handler.SavesDiscoveryWork(ctx)
			require.NoError(t, err)
			require.Len(t, work, 1)
			peer := discoveryGrant(t, f, f.Session(savesOwnerDID, "peer", true), "peer-access")
			assert.Error(t, f.Handler.WithSavesGrant(ctx, work[0], discoveryGetSpaceThrough))
			require.Len(t, calls, 1)
			require.Equal(t, "DPoP web-access", <-calls)
			require.ErrorIs(t, f.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesReconnect)
			next, err := f.Handler.SavesDiscoveryWork(ctx)
			require.NoError(t, err)
			require.Len(t, next, 1)
			require.Equal(t, peer, next[0].GrantSessionID)
			require.Equal(t, work[0].Generation, next[0].Generation)
		})
	}
}

func TestDiscoveryRepeatedChallenges(t *testing.T) {
	for _, final := range []int{401, 503} {
		t.Run(http.StatusText(final), func(t *testing.T) {
			ctx := t.Context()
			f := newSavesFixture(t)
			resource := refreshingResource{refreshScope: "atproto " + savesScope, refreshedWith: "rotated"}
			resource.install(f)
			inner := f.server.Config.Handler
			calls := make(chan string, 4)
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/xrpc/") {
					inner.ServeHTTP(w, r)
					return
				}
				calls <- r.Header.Get("Authorization")
				if len(calls) == 3 && final == 503 {
					w.WriteHeader(final)
					return
				}
				w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
				w.WriteHeader(http.StatusUnauthorized)
			})
			web := f.Session(savesOwnerDID, "web", true)
			discoveryGrant(t, f, web, "web-access")
			work, err := f.Handler.SavesDiscoveryWork(ctx)
			require.NoError(t, err)
			require.Len(t, work, 1)
			peer := discoveryGrant(t, f, f.Session(savesOwnerDID, "peer", true), "peer-access")
			err = f.Handler.WithSavesGrant(ctx, work[0], discoveryGetSpaceThrough)
			require.Len(t, calls, 3)
			require.Equal(t, []string{"DPoP web-access", "DPoP rotated", "DPoP rotated"}, []string{<-calls, <-calls, <-calls})
			if final == 503 {
				require.NoError(t, err, "resource status returned to the caller")
				require.NoError(t, f.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
				return
			}
			require.ErrorIs(t, err, ErrSavesResourceDenied)
			require.ErrorIs(t, f.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesReconnect)
			next, err := f.Handler.SavesDiscoveryWork(ctx)
			require.NoError(t, err)
			work[0].GrantSessionID = peer
			require.Equal(t, work, next)
		})
	}
}

func TestDiscoveryNonceAfterRefreshRemainsRetryable(t *testing.T) {
	ctx := t.Context()
	f := newSavesFixture(t)
	resource := refreshingResource{refreshScope: "atproto " + savesScope, refreshedWith: "rotated"}
	resource.install(f)
	inner := f.server.Config.Handler
	calls := make(chan string, 4)
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/xrpc/") {
			inner.ServeHTTP(w, r)
			return
		}
		calls <- r.Header.Get("Authorization")
		switch len(calls) {
		case 1:
			w.Header().Set("WWW-Authenticate", `DPoP error="use_dpop_nonce"`)
			w.Header().Set("DPoP-Nonce", "first")
		case 2:
			w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
		case 3:
			w.Header().Set("WWW-Authenticate", `DPoP error="use_dpop_nonce"`)
			w.Header().Set("DPoP-Nonce", "final")
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	web := f.Session(savesOwnerDID, "web", true)
	grant := discoveryGrant(t, f, web, "web-access")
	work, err := f.Handler.SavesDiscoveryWork(ctx)
	require.NoError(t, err)
	require.Len(t, work, 1)
	err = f.Handler.WithSavesGrant(ctx, work[0], discoveryGetSpaceThrough)
	require.Len(t, calls, 3)
	require.Equal(t, []string{"DPoP web-access", "DPoP web-access", "DPoP rotated"}, []string{<-calls, <-calls, <-calls})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrSavesNotAuthorized)
	next, err := f.Handler.SavesDiscoveryWork(ctx)
	require.NoError(t, err)
	assert.Equal(t, work, next)
	saved, err := f.Private.GetSession(ctx, web.DID, grant)
	require.NoError(t, err)
	assert.Equal(t, "final", saved.DPoPHostNonce)
}

func TestDiscoveryShortBudgetDoesNotRotate(t *testing.T) {
	f := newSavesFixture(t)
	inner := f.server.Config.Handler
	rotated := make(chan struct{}, 4)
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/xrpc/") {
			w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.FormValue("grant_type") == "refresh_token" {
			rotated <- struct{}{}
		}
		inner.ServeHTTP(w, r)
	})
	discoveryGrant(t, f, f.Session(savesOwnerDID, "web", true), "web-access")
	work, err := f.Handler.SavesDiscoveryWork(t.Context())
	require.NoError(t, err)
	require.Len(t, work, 1)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_ = f.Handler.WithSavesGrant(ctx, work[0], discoveryGetSpaceThrough)
	require.Empty(t, rotated)
	_ = f.Handler.WithSavesGrant(t.Context(), work[0], discoveryGetSpaceThrough)
	require.NotEmpty(t, rotated)
}

// Scheduled work reaches a resource only through its own current grant on
// this instance. Stale work is refused without any resource request, even
// while a healthy peer grant exists; background selection picks that peer
// as separate work instead.
func TestDiscoveryGrantWorkReachesResourcesOnlyThroughItsOwnCurrentGrant(t *testing.T) {
	type alternative struct {
		runner        *OAuthHandler
		grant, access string
	}
	cases := []struct {
		name  string
		stale func(t *testing.T, f *savesFixture, web *savesCaller, webGrant, peerGrant string) alternative
	}{
		{"approved work with its own grant", nil},
		{"disconnected, then the session reconnects", func(t *testing.T, f *savesFixture, web *savesCaller, _, _ string) alternative {
			f.Private.revoke(web.DID, savesOrigin)
			return alternative{f.Handler, discoveryGrant(t, f, web, "reconnected-access"), "reconnected-access"}
		}},
		{"grant deleted by logout", func(t *testing.T, f *savesFixture, web *savesCaller, _, peerGrant string) alternative {
			require.NoError(t, f.Private.LogoutSession(context.Background(), web.DID, web.SessionID))
			return alternative{f.Handler, peerGrant, "peer-access"}
		}},
		{"grant unauthorized by its latest check", func(t *testing.T, f *savesFixture, web *savesCaller, webGrant, peerGrant string) alternative {
			records, err := f.Private.ListSavesAuthorizations(context.Background(), web.DID)
			require.NoError(t, err)
			index := slices.IndexFunc(records, func(a SavesAuthorization) bool { return a.GrantSessionID == webGrant })
			require.GreaterOrEqual(t, index, 0)
			require.NoError(t, f.Private.RecordSavesCheck(context.Background(), records[index].State, 0))
			return alternative{f.Handler, peerGrant, "peer-access"}
		}},
		{"run by another origin", func(t *testing.T, f *savesFixture, _ *savesCaller, _, _ string) alternative {
			_, other := f.newHandler(withPublicURL("https://other.example"))
			return alternative{runner: other}
		}},
		{"run before startup verification", func(t *testing.T, f *savesFixture, _ *savesCaller, _, _ string) alternative {
			_, restarted := f.newHandler()
			return alternative{runner: restarted}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newSavesFixture(t)
			resource := installDiscoveryResource(f, false)
			web := f.Session(savesOwnerDID, "web", true)
			peer := f.Session(savesOwnerDID, "peer", true)
			webGrant := discoveryGrant(t, f, web, "web-access")
			works, err := f.Handler.SavesDiscoveryWork(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{savesOwnerDID + "|" + webGrant}, discoveryWorkGrants(works), "activation schedules work on the active grant")
			work := works[0]
			peerGrant := discoveryGrant(t, f, peer, "peer-access")

			runner := alternative{runner: f.Handler}
			if tc.stale != nil {
				runner = tc.stale(t, f, web, webGrant, peerGrant)
			}
			err = runner.runner.WithSavesGrant(ctx, work, discoveryGetSpaceThrough)
			if tc.stale == nil {
				require.NoError(t, err)
				assert.Equal(t, []string{"DPoP web-access"}, resource.calls(), "approved work uses its own grant")
				return
			}
			assert.ErrorIs(t, err, ErrSavesNotAuthorized)
			assert.Empty(t, resource.calls(), "stale work reaches no resource through any grant")

			selected, err := runner.runner.SavesDiscoveryWork(ctx)
			require.NoError(t, err)
			if runner.grant == "" {
				assert.Empty(t, selected, "no grant is usable for background work here")
				return
			}
			require.Equal(t, []string{savesOwnerDID + "|" + runner.grant}, discoveryWorkGrants(selected), "background selects the remaining valid grant as new work")
			require.NoError(t, runner.runner.WithSavesGrant(ctx, selected[0], discoveryGetSpaceThrough))
			assert.Equal(t, []string{"DPoP " + runner.access}, resource.calls())
		})
	}
}
