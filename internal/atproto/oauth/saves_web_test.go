package oauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errSavesFixtureOutage = errors.New("saves fixture store unavailable")

type blockedSavesLookup struct {
	*fakeSavesStore
	called bool
}

func (s *blockedSavesLookup) GetSavesAuthorization(ctx context.Context, _ string) (*SavesAuthorization, error) {
	s.called = true
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
	return nil, errSavesFixtureOutage
}

// savesGrantFailingStore is a private store whose grant sessions cannot be read.
type savesGrantFailingStore struct{ *fakeSavesStore }

func (s savesGrantFailingStore) GetSession(context.Context, syntax.DID, string) (*indigooauth.ClientSessionData, error) {
	return nil, errSavesFixtureOutage
}

// ordinarySessionFailingStore is an ordinary store whose session reads are down.
type ordinarySessionFailingStore struct{ indigooauth.ClientAuthStore }

func (s ordinarySessionFailingStore) GetSession(context.Context, syntax.DID, string) (*indigooauth.ClientSessionData, error) {
	return nil, errSavesFixtureOutage
}

// A private-table outage must not block a known ordinary sign-in, and an
// unknown state still fails closed.
func TestPrivateSavesCallbackDispatchSurvivesPrivateStoreOutage(t *testing.T) {
	t.Run("known ordinary state signs in", func(t *testing.T) {
		f := newSavesFixture(t)
		blocked := &blockedSavesLookup{fakeSavesStore: f.Private}
		f.Handler.saves.store = blocked
		login := httptest.NewRecorder()
		f.Handler.HandleLogin(login, httptest.NewRequest(http.MethodGet, "/oauth/login?"+url.Values{"handle": {savesOwnerHandle}, "redirect": {"/"}}.Encode(), nil))
		require.Equal(t, http.StatusFound, login.Code, login.Body.String())
		require.Len(t, f.Ordinary.states, 1)
		response := f.Callback(f.Handler, f.Ordinary.states[0], nil, login.Result().Cookies())
		assert.False(t, blocked.called)
		assert.Equal(t, 1, f.Ordinary.claims, "the ordinary binding is claimed: %s", response.Header().Get("Location"))
		assert.NotContains(t, response.Header().Get("Location"), "server_error")
	})

	t.Run("unknown state fails closed", func(t *testing.T) {
		f := newSavesFixture(t)
		blocked := &blockedSavesLookup{fakeSavesStore: f.Private}
		f.Handler.saves.store = blocked
		response := f.Callback(f.Handler, "unknown-state", nil, []*http.Cookie{{Name: webOAuthCookieName, Value: "binding"}})
		assert.False(t, blocked.called, "unknown states must not dispatch to incremental authorization")
		assert.Contains(t, response.Header().Get("Location"), "/login?error=invalid_request")
		assertNoLoginSideEffects(t, f, response)
		assert.Zero(t, f.Ordinary.claims)
		assert.Zero(t, f.TokenRequests())
	})
}

func TestPrivateSavesStoreOutagesAreUnavailableNotUnauthorized(t *testing.T) {
	t.Run("ordinary session store down", func(t *testing.T) {
		f := newSavesFixture(t)
		caller := f.Session(savesOwnerDID, "ordinary", false)
		f.Handler.store = ordinarySessionFailingStore{f.Handler.store}
		response, _ := f.Disclosure(caller)
		assert.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
		assert.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
		assert.NotContains(t, response.Body.String(), errSavesFixtureOutage.Error())
	})

	t.Run("grant lookup failure keeps its cause", func(t *testing.T) {
		f := newSavesFixture(t)
		caller := f.Session(savesOwnerDID, "ordinary", true)
		grantFor(t, f, caller)
		f.Handler.saves.store = savesGrantFailingStore{f.Private}
		err := f.Handler.CheckSavesPermission(context.Background(), caller.DID, caller.SessionID)
		assert.ErrorIs(t, err, ErrSavesNotAuthorized)
		assert.ErrorIs(t, err, errSavesFixtureOutage, "a lookup failure must not look like lost credentials")
	})
}

func TestPrivateSavesScopeRuleRejectsBroaderGrant(t *testing.T) {
	required := []string{"atproto", savesScope}
	owner := syntax.DID(savesOwnerDID)
	for name, extra := range map[string]string{
		"second foreign Space":  strings.Replace(savesNormalizedScope, savesOwnerDID, savesModeratorDID, 1),
		"unrelated repo scope":  "repo:app.bsky.feed.post?action=create",
		"ordinary blob scope":   "blob:*/*",
		"transitional umbrella": "transition:generic",
	} {
		t.Run(name, func(t *testing.T) {
			assert.False(t, savesScopeSatisfied(required, []string{"atproto", savesNormalizedScope, extra}, owner))
		})
	}
}
