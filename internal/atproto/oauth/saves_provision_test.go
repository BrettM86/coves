package oauth

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/saves"
)

type provisionRereadStore struct {
	SavesAuthorizationStore
	fail    bool
	lockErr error
}

func (s *provisionRereadStore) lockDispatch(ctx context.Context, did syntax.DID, id string) (SavesAuthorization, func(), error) {
	if err := s.lockErr; err != nil {
		s.lockErr = nil
		return SavesAuthorization{}, nil, err
	}
	return s.SavesAuthorizationStore.lockDispatch(ctx, did, id)
}

func (s *provisionRereadStore) GetSavesAuthorization(ctx context.Context, state string) (*SavesAuthorization, error) {
	if s.fail {
		s.fail = false
		return nil, context.DeadlineExceeded
	}
	return s.SavesAuthorizationStore.GetSavesAuthorization(ctx, state)
}

func TestSaveDiscoveryExpiresDuringChallenge(t *testing.T) {
	ctx := t.Context()
	f := newSavesFixture(t)
	web := f.Session(savesOwnerDID, "web", true)
	var calls atomic.Int32
	inner := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/xrpc/com.atproto.space.getSpace" {
			inner.ServeHTTP(w, r)
			return
		}
		if calls.Add(1) == 1 {
			assert.NoError(t, f.Ordinary.DeleteSession(ctx, web.DID, web.SessionID))
			w.Header().Set("WWW-Authenticate", `DPoP error="use_dpop_nonce"`)
			w.Header().Set("DPoP-Nonce", "first")
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	discoveryGrant(t, f, web, "fixture")
	work, err := f.Handler.SavesReadGrant(ctx, web.DID, web.SessionID)
	require.NoError(t, err)
	err = f.Handler.WithSavesDiscovery(ctx, work, web.SessionID, discoveryGetSpaceThrough)
	assert.ErrorIs(t, err, ErrSavesNotAuthorized)
	assert.Equal(t, int32(1), calls.Load())
	// Background discovery still has a valid private grant.
	require.NoError(t, f.Handler.WithSavesGrant(ctx, work, discoveryGetSpaceThrough))
	require.Equal(t, int32(2), calls.Load())
}

func TestProvisionDispatchBoundary(t *testing.T) {
	const create = "/xrpc/com.atproto.space.createSpace"
	const personal = `{"spaceType":"social.coves.feed.saves","skey":"self","policy":{"$type":"com.atproto.personalspace.policy"}}`
	for _, tc := range []struct {
		name                                                string
		expireBefore, expireOnChallenge, failReread, outage bool
		lockErr                                             error
		posts                                               int32
		want                                                error
	}{
		{name: "expired before send", expireBefore: true, want: ErrSavesNotAuthorized},
		{name: "ordinary store unavailable at dispatch", outage: true, want: saves.ErrScopeRetry},
		{name: "dispatch lock unavailable", lockErr: errSavesFixtureOutage, want: saves.ErrScopeRetry},
		{name: "grant gone at dispatch", lockErr: errSavesGrantGone, want: ErrSavesNotAuthorized},
		{name: "expired during challenge", expireOnChallenge: true, posts: 1, want: ErrSavesNotAuthorized},
		{name: "nonce retry", posts: 2},
		{name: "successful create then reread failure", failReread: true, posts: 1, want: saves.ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newSavesFixture(t)
			web := f.Session(savesOwnerDID, "web", true)
			var posts atomic.Int32
			inner := f.server.Config.Handler
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/xrpc/") {
					inner.ServeHTTP(w, r)
					return
				}
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, create, r.URL.RequestURI())
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, personal, string(body))
				if posts.Add(1) == 1 && !tc.failReread {
					if tc.expireOnChallenge {
						assert.NoError(t, f.Ordinary.DeleteSession(ctx, web.DID, web.SessionID))
					}
					w.Header().Set("WWW-Authenticate", `DPoP error="use_dpop_nonce"`)
					w.Header().Set("DPoP-Nonce", "first")
					w.WriteHeader(http.StatusUnauthorized)
				}
			})
			discoveryGrant(t, f, web, "fixture")
			h := f.Handler
			work, err := h.SavesReadGrant(ctx, web.DID, web.SessionID)
			require.NoError(t, err)
			store := &provisionRereadStore{SavesAuthorizationStore: h.saves.store}
			h.saves.store = store
			err = h.WithSavesProvision(ctx, work, web.SessionID, func(ctx context.Context, host string, send SavesResourceRequest) error {
				if tc.expireBefore {
					require.NoError(t, f.Ordinary.DeleteSession(ctx, web.DID, web.SessionID))
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+create, strings.NewReader(personal))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				if tc.outage {
					ordinary := h.store
					h.store = ordinarySessionFailingStore{ordinary}
					defer func() { h.store = ordinary }()
				}
				store.lockErr = tc.lockErr
				resp, err := send(req)
				if err != nil {
					return err
				}
				_ = resp.Body.Close()
				require.Equal(t, http.StatusOK, resp.StatusCode)
				store.fail = tc.failReread
				return nil
			})
			assert.Equal(t, tc.posts, posts.Load())
			assert.ErrorIs(t, err, tc.want)
			if tc.want == saves.ErrScopeRetry {
				require.NotErrorIs(t, err, ErrSavesNotAuthorized)
			}
			if tc.want == ErrSavesNotAuthorized {
				require.NotErrorIs(t, err, saves.ErrScopeRetry)
			}
			active, err := h.SavesDiscoveryWork(ctx)
			require.NoError(t, err)
			require.Contains(t, active, work)
			if tc.failReread || tc.outage {
				require.False(t, store.fail)
				current, err := h.SavesReadGrant(ctx, web.DID, web.SessionID)
				require.NoError(t, err)
				require.Equal(t, work, current)
			}
		})
	}
}

func TestProvisionPrivateDispatch(t *testing.T) {
	f := newSavesFixture(t)
	resource := installDiscoveryResource(f, false)
	discoveryGrant(t, f, f.Session(savesOwnerDID, "web", true), "fixture")
	ctx := t.Context()
	work, err := f.Handler.SavesDiscoveryWork(ctx)
	require.NoError(t, err)
	require.Len(t, work, 1)
	const create = "/xrpc/com.atproto.space.createSpace"
	const personal = `{"spaceType":"social.coves.feed.saves","skey":"self","policy":{"$type":"com.atproto.personalspace.policy"}}`
	post := func(path, body string) func(context.Context, string, SavesResourceRequest) error {
		return func(ctx context.Context, host string, send SavesResourceRequest) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+path, strings.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := send(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			return err
		}
	}
	h := f.Handler
	peer := f.Session(savesOwnerDID, "peer", true)
	discoveryGrant(t, f, peer, "other")
	require.ErrorIs(t, h.WithSavesProvision(ctx, work[0], peer.SessionID, post(create, personal)), ErrSavesNotAuthorized)
	require.NoError(t, h.WithSavesProvision(ctx, work[0], "web", post(create, personal)))
	require.Equal(t, []string{"DPoP fixture"}, resource.calls(), "private grant must reach provider")
	for _, purpose := range []string{"discovery", "inventory", "delegation"} {
		require.ErrorIs(t, h.withSavesResource(ctx, work[0], purpose, "", post(create, personal)), ErrSavesNotAuthorized)
	}
	require.ErrorIs(t, h.WithSavesProvision(ctx, work[0], "web", post("/xrpc/com.atproto.repo.createRecord", personal)), ErrSavesNotAuthorized)
	require.ErrorIs(t, h.WithSavesProvision(ctx, work[0], "web", post(create, strings.Replace(personal, "self", "other", 1))), ErrSavesNotAuthorized)
	require.Len(t, resource.calls(), 1, "no other requests may reach the provider")
}
