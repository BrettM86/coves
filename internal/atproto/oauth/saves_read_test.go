package oauth

import (
	"context"
	"testing"
	"time"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/saves"
)

type readDispatchStore struct {
	*fakeSavesStore
	onDispatch func() error
}

func (s readDispatchStore) lockDispatch(ctx context.Context, did syntax.DID, id string) (SavesAuthorization, func(), error) {
	if s.onDispatch != nil {
		return SavesAuthorization{}, nil, s.onDispatch()
	}
	a, release, err := s.fakeSavesStore.lockDispatch(ctx, did, id)
	a.FailedChecks++
	return a, release, err
}

func TestSavedProjectionReadErrors(t *testing.T) {
	ctx := t.Context()
	f := newSavesFixture(t)
	web := f.Session(savesOwnerDID, "web", true)
	discoveryGrant(t, f, web, "web-access")
	h := f.Handler
	t.Run("ordinary lookup", func(t *testing.T) {
		h.store = ordinarySessionFailingStore{f.Ordinary}
		defer func() { h.store = f.Ordinary }()
		got, err := h.SavesReadGrant(ctx, web.DID, web.SessionID)
		require.Zero(t, got)
		require.ErrorIs(t, err, errSavesFixtureOutage)
		require.NotErrorIs(t, err, ErrSavesNotAuthorized)
		require.ErrorIs(t, err, saves.ErrScopeRetry)
	})
	for name, store := range map[string]SavesAuthorizationStore{
		"grant lookup": savesGrantFailingStore{f.Private},
		"dispatch":     readDispatchStore{f.Private, func() error { return errSavesFixtureOutage }},
	} {
		t.Run(name, func(t *testing.T) {
			h.saves.store = store
			got, err := h.SavesReadGrant(ctx, web.DID, web.SessionID)
			require.Zero(t, got)
			require.ErrorIs(t, err, errSavesFixtureOutage)
			require.NotErrorIs(t, err, ErrSavesNotAuthorized)
			require.ErrorIs(t, err, saves.ErrScopeRetry)
		})
	}
	h.saves.store = readDispatchStore{f.Private, nil}
	got, err := h.SavesReadGrant(ctx, web.DID, web.SessionID)
	require.Zero(t, got)
	require.ErrorIs(t, err, ErrSavesReconnect)
}

type readLookupStore struct {
	*fakeSavesStore
	onLookup func()
}

func (s *readLookupStore) GetSession(ctx context.Context, did syntax.DID, id string) (*indigooauth.ClientSessionData, error) {
	if change := s.onLookup; change != nil {
		s.onLookup = nil
		change()
		return nil, ErrSessionNotFound
	}
	return s.fakeSavesStore.GetSession(ctx, did, id)
}

func TestSavedProjectionGrantGone(t *testing.T) {
	for _, phase := range []string{"lookup", "dispatch"} {
		for name, want := range map[string]error{
			"refresh denied": ErrSavesReconnect,
			"replaced":       saves.ErrScopeRetry,
			"withdrawn":      ErrSavesNotAuthorized,
		} {
			t.Run(phase+"/"+name, func(t *testing.T) {
				ctx := t.Context()
				f := newSavesFixture(t)
				web := f.Session(savesOwnerDID, "web", true)
				grant := discoveryGrant(t, f, web, "web-access")
				change := func() {
					switch name {
					case "refresh denied":
						// PostgreSQL records a failed check as part of DeleteSession.
						require.NoError(t, f.Private.RecordSavesCheck(ctx, f.Private.lastState(t), 0))
						require.NoError(t, f.Private.DeleteSession(ctx, web.DID, grant))
					case "replaced":
						discoveryGrant(t, f, web, "replacement")
					case "withdrawn":
						f.Private.revoke(web.DID, savesOrigin)
					}
				}
				if phase == "lookup" {
					f.Handler.saves.store = &readLookupStore{f.Private, change}
				} else {
					f.Handler.saves.store = readDispatchStore{f.Private, func() error {
						change()
						return errSavesGrantGone
					}}
				}
				got, err := f.Handler.SavesReadGrant(ctx, web.DID, web.SessionID)
				require.Zero(t, got)
				require.ErrorIs(t, err, want)
				if name == "replaced" {
					require.ErrorIs(t, err, saves.ErrGrantReplaced)
					require.NotErrorIs(t, err, ErrSavesNotAuthorized)
				}
				if name == "withdrawn" {
					require.NotErrorIs(t, err, ErrSavesReconnect)
				}
			})
		}
	}
}

func TestSavedProjectionSession(t *testing.T) {
	ctx := t.Context()
	f := newSavesFixture(t)
	web := f.Session(savesOwnerDID, "web", true)
	grant := discoveryGrant(t, f, web, "web-access")
	state := f.Private.lastState(t)
	peer := f.Session(savesOwnerDID, "peer", true)
	discoveryGrant(t, f, peer, "peer-access")
	read := func(c *savesCaller) (SavesGrantWork, error) { return f.Handler.SavesReadGrant(ctx, c.DID, c.SessionID) }
	current, err := read(web)
	require.NoError(t, err)
	require.Equal(t, SavesGrantWork{OwnerDID: savesOwnerDID, Origin: savesOrigin, Generation: 1, Incarnation: "test", GrantSessionID: grant}, current)
	denied := func(c *savesCaller, want error) {
		t.Helper()
		got, err := read(c)
		require.ErrorIs(t, err, want)
		require.Zero(t, got)
	}
	denied(f.Session(savesOwnerDID, "plain", true), ErrSavesNotAuthorized)
	denied(f.Session(savesModeratorDID, "web", true), ErrSavesNotAuthorized)
	original := f.Private.records[state]
	for _, change := range []func(*SavesAuthorization){
		func(a *SavesAuthorization) { a.CheckedAt = time.Now().Add(-2 * time.Hour) },
		func(a *SavesAuthorization) { a.verification = 0 },
	} {
		a := original
		change(&a)
		f.Private.records[state] = a
		denied(web, ErrSavesReconnect)
	}
	f.Private.records[state] = original
	data, err := f.Private.GetSession(ctx, web.DID, grant)
	require.NoError(t, err)
	data.Scopes = []string{"atproto"}
	require.NoError(t, f.Private.SaveSession(ctx, *data))
	denied(web, ErrSavesReconnect)
	require.NoError(t, f.Ordinary.DeleteSession(ctx, peer.DID, peer.SessionID))
	denied(peer, ErrSavesNotAuthorized)
	f.Private.revoke(web.DID, savesOrigin)
	_, err = read(web)
	require.ErrorIs(t, err, ErrSavesNotAuthorized)
	require.NotErrorIs(t, err, ErrSavesReconnect)
}
