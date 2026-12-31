package oauth

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"Coves/internal/atproto/spaces"
	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fixturePilot(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "control")
	require.NoError(t, os.WriteFile(path, []byte("on\n"), 0o600))
	return path
}

func pilotSession(t *testing.T) (*savesFixture, *savesCaller, func(string)) {
	t.Helper()
	f := newSavesFixture(t)
	path := fixturePilot(t)
	f.Handler = NewOAuthHandler(f.Client, f.Handler.store, WithSavesAuthorization(SavesAuthorizationConfig{
		Scopes: []string{"atproto", savesScope}, ConsentVersion: savesVersion, Store: f.Private, PilotFile: path,
	}))
	return f, f.Session(savesOwnerDID, "web", true), func(contents string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path+".new", []byte(contents), 0o600))
		require.NoError(t, os.Rename(path+".new", path))
	}
}

func TestSavesPilotEnrollment(t *testing.T) {
	for _, tc := range []struct{ name, control string }{
		{"empty", ""},
		{"unexpected owner", "on " + savesOwnerDID},
		{"wildcard", "on *"},
		{"unknown mode", "general"},
		{"pause", "delayed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, caller, change := pilotSession(t)
			response, _ := f.Disclosure(caller)
			require.Equal(t, http.StatusOK, response.Code)
			change(tc.control)
			startScopeWebLogin(t, &scopeLoginFixture{Handler: f.Handler}, savesOwnerHandle)
			par, _ := f.PARs()
			require.Len(t, par, 1)
			assert.ElementsMatch(t, covesOrdinaryScopes, par[0])
			assert.True(t, f.signInUsable(caller))
		})
	}
}

type pilotCutoffStore struct {
	SavesAuthorizationStore
	cutoff func()
}

func (s pilotCutoffStore) lockDispatch(ctx context.Context, owner syntax.DID, session string) (SavesAuthorization, func(), error) {
	defer s.cutoff()
	return s.SavesAuthorizationStore.lockDispatch(ctx, owner, session)
}

func TestSavesPilotReadLockCutoff(t *testing.T) {
	f, web, change := pilotSession(t)
	discoveryGrant(t, f, web, "fixture")
	f.Handler.saves.store = pilotCutoffStore{f.Private, func() { change("off") }}
	w, err := f.Handler.SavesReadGrant(t.Context(), web.DID, web.SessionID)
	require.Zero(t, w)
	require.ErrorIs(t, err, ErrSavesPilotOff)
}

func TestSavesPilotCutoff(t *testing.T) {
	f, web, change := pilotSession(t)
	resource := installDiscoveryResource(f, false)
	discoveryGrant(t, f, web, "fixture")
	ctx := t.Context()
	change("delayed")
	w, err := f.Handler.SavesReadGrant(ctx, web.DID, web.SessionID)
	require.NoError(t, err)
	change("on")
	err = f.Handler.WithSavesBookmark(ctx, w, web.SessionID, func(ctx context.Context, host string, send SavesResourceRequest) error {
		change("off")
		return executeRequest(t, "space.createRecord", executePost)(ctx, host, send)
	})
	assert.Error(t, err)
	// The final grant check shared by the library, viewer lookup and mutations.
	pages := saves.PageService{Access: f.Handler}
	assert.Error(t, pages.RecheckGrant(ctx, w, web.SessionID, nil))
	change("delayed " + savesOwnerDID)
	_, err = f.Handler.SavesReadGrant(ctx, web.DID, web.SessionID)
	assert.ErrorIs(t, err, ErrSavesPilotOff, "a legacy list cannot reopen private reads")
	change("off")
	assert.True(t, f.signInUsable(web))
	response := f.serve(f.Handler, (*OAuthHandler).HandleLogout, http.MethodPost, "/oauth/logout", web, nil)
	assert.Equal(t, http.StatusOK, response.Code)
	assert.Empty(t, f.Private.liveSessions())
	assert.Zero(t, len(resource.calls()), "no late create or provider deletion")
}

func TestSavesPilotLateDelegation(t *testing.T) {
	f, web, change := pilotSession(t)
	key, err := atcrypto.GeneratePrivateKeyP256()
	require.NoError(t, err)
	require.NoError(t, f.Client.ClientApp.Config.SetClientSecret(key, "test-key"))
	discoveryGrant(t, f, web, "fixture")
	var sent bool
	delegate := func(cutoff bool) error {
		return f.Handler.AuthorizeSavesSpace(t.Context(), executeSpace, nil, func(context.Context, string, syntax.DID, SavesResourceRequest) (string, error) {
			if cutoff {
				change("off")
			}
			return "private-proof", nil
		}, func(spaces.Proof) error { sent = true; return nil })
	}
	require.NoError(t, delegate(false))
	require.True(t, sent)
	sent = false
	assert.Error(t, delegate(true))
	assert.False(t, sent)
}
