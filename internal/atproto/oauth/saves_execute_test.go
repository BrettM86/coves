package oauth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/saves"
)

const (
	executeSpace = "at:space/" + savesOwnerDID + "/social.coves.feed.saves/self"
	executePost  = `{"space":"` + executeSpace + `","repo":"` + savesOwnerDID + `","collection":"social.coves.feed.bookmark","rkey":"3l2rf77f6ww22","record":{"$type":"social.coves.feed.bookmark","subject":"` + savesSubject + `","createdAt":"2025-01-01T00:00:00Z"}}`
)

func executeRequest(t *testing.T, path, body string) func(context.Context, string, SavesResourceRequest) error {
	t.Helper()
	return func(ctx context.Context, host string, send SavesResourceRequest) error {
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		req, err := http.NewRequestWithContext(ctx, method, host+"/xrpc/com.atproto."+path, strings.NewReader(body))
		require.NoError(t, err)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := send(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
}

func TestExecutePrivateDispatch(t *testing.T) {
	ctx := t.Context()
	f := newSavesFixture(t)
	resource := installDiscoveryResource(f, false)
	web := f.Session(savesOwnerDID, "web", true)
	discoveryGrant(t, f, web, "fixture")
	h := f.Handler
	work, err := h.SavesReadGrant(ctx, web.DID, web.SessionID)
	require.NoError(t, err)
	q := url.Values{"space": {executeSpace}, "repo": {savesOwnerDID}, "collection": {"social.coves.feed.bookmark"}}
	list := "space.listRecords?" + q.Encode() + "&limit=1000&cursor=next"
	get := "space.getRecord?" + q.Encode() + "&rkey=3l2rf77f6ww22"
	const create = "space.createRecord"
	for _, tc := range []struct{ path, body string }{{list, ""}, {get, ""}, {create, executePost}} {
		require.NoError(t, h.WithSavesBookmark(ctx, work, "web", executeRequest(t, tc.path, tc.body)))
	}
	require.Equal(t, []string{"DPoP fixture", "DPoP fixture", "DPoP fixture"}, resource.calls())
	for _, tc := range []struct{ path, body string }{
		{"repo.createRecord", executePost},
		{"space.putRecord", executePost},
		{create, strings.Replace(executePost, executeSpace, "at:space/did:web:other.example/social.coves.feed.saves/self", 1)},
		{create, strings.Replace(executePost, `"repo":"`+savesOwnerDID+`"`, `"repo":"did:web:other.example"`, 1)},
		{list + "&repo=did:web:other.example", ""},
		{strings.Replace(get, "social.coves.feed.bookmark", "social.coves.feed.vote", 1), ""},
	} {
		require.ErrorIs(t, h.WithSavesBookmark(ctx, work, "web", executeRequest(t, tc.path, tc.body)), ErrSavesNotAuthorized)
	}
	require.ErrorIs(t, h.WithSavesBookmark(ctx, work, "other", executeRequest(t, create, executePost)), ErrSavesNotAuthorized)
	require.Len(t, resource.calls(), 3, "unauthorized request escaped")
}

type nonceFailureStore struct{ SavesAuthorizationStore }

func (nonceFailureStore) SaveSession(context.Context, indigooauth.ClientSessionData) error {
	return errors.New("nonce store unavailable")
}

func TestExecutePostOutcome(t *testing.T) {
	for _, scenario := range []string{"accepted then outage", "repeated nonce", "lost after challenge", "nonce persistence failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			f := newSavesFixture(t)
			web := f.Session(savesOwnerDID, "web", true)
			var sent atomic.Int32
			inner := f.server.Config.Handler
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/xrpc/com.atproto.space.createRecord" {
					inner.ServeHTTP(w, r)
					return
				}
				n := sent.Add(1)
				if scenario == "accepted then outage" {
					return
				}
				if scenario == "lost after challenge" && n == 2 {
					panic(http.ErrAbortHandler)
				}
				w.Header().Set("WWW-Authenticate", `DPoP error="use_dpop_nonce"`)
				w.Header().Set("DPoP-Nonce", "first")
				w.WriteHeader(http.StatusUnauthorized)
			})
			discoveryGrant(t, f, web, "fixture")
			h := f.Handler
			work, err := h.SavesReadGrant(ctx, web.DID, web.SessionID)
			require.NoError(t, err)
			store := &provisionRereadStore{SavesAuthorizationStore: h.saves.store}
			h.saves.store = store
			if scenario == "nonce persistence failure" {
				h.saves.store = nonceFailureStore{store}
			}
			err = h.WithSavesBookmark(ctx, work, web.SessionID, func(ctx context.Context, host string, send SavesResourceRequest) error {
				err := executeRequest(t, "space.createRecord", executePost)(ctx, host, send)
				if scenario == "nonce persistence failure" {
					assert.ErrorIs(t, err, saves.ErrScopeRetry)
				}
				if scenario == "accepted then outage" {
					require.NoError(t, err)
					store.fail = true
				}
				return err
			})
			if scenario == "accepted then outage" {
				require.Equal(t, int32(1), sent.Load())
				require.ErrorIs(t, err, saves.ErrOutcomeUnknown)
				return
			}
			if scenario == "nonce persistence failure" {
				require.Equal(t, int32(1), sent.Load())
				require.ErrorIs(t, err, saves.ErrScopeRetry)
				require.NotErrorIs(t, err, saves.ErrOutcomeUnknown)
				return
			}
			require.Equal(t, int32(2), sent.Load())
			if scenario == "repeated nonce" {
				require.ErrorIs(t, err, ErrSavesResourceDenied)
			} else {
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrSavesNotAuthorized)
				require.NotErrorIs(t, err, saves.ErrScopeRetry)
			}
		})
	}
}

func TestExecuteResourceChallenges(t *testing.T) {
	for _, short := range []bool{true, false} {
		t.Run(map[bool]string{true: "blocked refresh", false: "advancing final nonce"}[short], func(t *testing.T) {
			f := newSavesFixture(t)
			resource := refreshingResource{refreshScope: "atproto " + savesScope, refreshedWith: "rotated"}
			resource.install(f)
			inner := f.server.Config.Handler
			var posts atomic.Int32
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/xrpc/com.atproto.space.createRecord" {
					inner.ServeHTTP(w, r)
					return
				}
				n := posts.Add(1)
				if short || n == 2 {
					w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
				} else {
					w.Header().Set("WWW-Authenticate", `DPoP error="use_dpop_nonce"`)
					w.Header().Set("DPoP-Nonce", map[int32]string{1: "first", 3: "final"}[n])
				}
				w.WriteHeader(http.StatusUnauthorized)
			})
			web := f.Session(savesOwnerDID, "web", true)
			grant := discoveryGrant(t, f, web, "fixture")
			h := f.Handler
			work, err := h.SavesReadGrant(t.Context(), web.DID, web.SessionID)
			require.NoError(t, err)
			ctx := t.Context()
			if short {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			err = h.WithSavesBookmark(ctx, work, web.SessionID, executeRequest(t, "space.createRecord", executePost))
			assert.ErrorIs(t, err, saves.ErrScopeRetry)
			assert.NotErrorIs(t, err, ErrSavesResourceDenied)
			assert.NotErrorIs(t, err, saves.ErrOutcomeUnknown)
			_, err = h.SavesReadGrant(t.Context(), web.DID, web.SessionID)
			assert.NoError(t, err)
			resource.mu.Lock()
			defer resource.mu.Unlock()
			if short {
				require.Equal(t, int32(1), posts.Load())
				require.Zero(t, resource.refreshes)
				return
			}
			require.Equal(t, int32(3), posts.Load())
			require.Equal(t, 1, resource.refreshes)
			saved, err := f.Private.GetSession(ctx, web.DID, grant)
			require.NoError(t, err)
			require.Equal(t, "rotated", saved.AccessToken)
			require.Equal(t, "final", saved.DPoPHostNonce)
		})
	}
}

func TestExecuteNonceRetirement(t *testing.T) {
	ctx := t.Context()
	f := newSavesFixture(t)
	web := f.Session(savesOwnerDID, "web", true)
	var sent atomic.Int32
	inner := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/xrpc/com.atproto.space.createRecord" {
			inner.ServeHTTP(w, r)
			return
		}
		if sent.Add(1) == 1 {
			assert.NoError(t, f.Ordinary.DeleteSession(ctx, web.DID, web.SessionID))
			w.Header().Set("WWW-Authenticate", `DPoP error="use_dpop_nonce"`)
			w.Header().Set("DPoP-Nonce", "first")
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	discoveryGrant(t, f, web, "fixture")
	work, err := f.Handler.SavesReadGrant(ctx, web.DID, web.SessionID)
	require.NoError(t, err)
	err = f.Handler.WithSavesBookmark(ctx, work, web.SessionID, executeRequest(t, "space.createRecord", executePost))
	require.ErrorIs(t, err, ErrSavesNotAuthorized)
	require.Equal(t, int32(1), sent.Load(), "no new dispatch after retirement")
}
