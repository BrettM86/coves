package oauth

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/url"
	"strings"
	"testing"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/require"
)

// Run Indigo's callback and refresh through ordinary SQL persistence, recording
// even transient writes before mirroring successful saves into the fixture.
type ordinaryWriteRecorder struct {
	indigooauth.ClientAuthStore
	sessionDatabase
	writes int
}

func (r *ordinaryWriteRecorder) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	r.writes++
	return driver.RowsAffected(1), nil
}

func (r *ordinaryWriteRecorder) SaveSession(ctx context.Context, data indigooauth.ClientSessionData) error {
	if err := (&PostgresOAuthStore{}).saveSession(ctx, r, data); err != nil {
		return err
	}
	return r.ClientAuthStore.SaveSession(ctx, data)
}

func TestPrivateSavesOrdinaryPersistenceRejectsSpace(t *testing.T) {
	ordinary := strings.Join(covesOrdinaryScopes, " ")
	union := ordinary + " " + savesNormalizedScope
	for _, tc := range []struct{ name, login, refresh string }{
		{"ordinary", ordinary, ordinary},
		{"union at login", union, ""},
		{"union at refresh", ordinary, union},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Exercise unsolicited Space authority on an ordinary-only client,
			// not the authorized combined login path.
			f := newSavesFixture(t, func(options *savesHandlerOptions) { options.disabled = true })
			f.TokenScope = tc.login
			startScopeWebLogin(t, &scopeLoginFixture{Handler: f.Handler}, savesOwnerHandle)
			app := f.Client.ClientApp
			store := &ordinaryWriteRecorder{ClientAuthStore: app.Store}
			app.Store = store
			ctx := t.Context()
			session, err := app.ProcessCallback(ctx, url.Values{"state": {f.Ordinary.states[0]}, "code": {"fixture-code"}, "iss": {"https://example.com"}})
			if tc.login == union {
				require.Zero(t, store.writes)
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, store.writes)
			f.TokenScope = tc.refresh
			err = RunSessionOperation(ctx, app, session.AccountDID, session.SessionID, func(s *indigooauth.ClientSession) error {
				_, err := s.RefreshTokens(ctx)
				return err
			})
			require.Equal(t, 2, f.TokenRequests())
			if tc.refresh == union {
				require.Equal(t, 1, store.writes)
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 2, store.writes)
		})
	}
}

func TestPrivateSavesCredentialsAfterRefresh(t *testing.T) {
	for name, fields := range map[string]string{
		"retain refresh": `"access_token":"new",`,
		"missing access": `"refresh_token":"new",`,
		"blank refresh":  `"access_token":"new","refresh_token":"  ",`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newSavesFixture(t)
			caller := f.Session(savesOwnerDID, "web", true)
			_, id, _ := strings.Cut(grantFor(t, f, caller), "|")
			f.tokenFields = fields
			ctx := t.Context()
			err := RunSessionOperation(ctx, f.Handler.savesClientApp(f.Private), caller.DID, id, func(s *indigooauth.ClientSession) error {
				_, err := s.RefreshTokens(ctx)
				return err
			})
			if name != "retain refresh" {
				require.ErrorIs(t, err, ErrSavesNotAuthorized)
				require.ErrorIs(t, f.Handler.CheckSavesPermission(ctx, caller.DID, caller.SessionID), ErrSavesNotAuthorized)
				return
			}
			require.NoError(t, err)
			grant, err := f.Private.GetSession(ctx, caller.DID, id)
			require.NoError(t, err)
			require.Equal(t, "new", grant.AccessToken)
			require.Equal(t, "saves-fixture-refresh", grant.RefreshToken)
			require.NoError(t, f.Handler.CheckSavesPermission(ctx, caller.DID, caller.SessionID))
			grant.AccessToken, grant.RefreshToken = "", ""
			require.NoError(t, f.Private.SaveSession(ctx, *grant))
			require.ErrorIs(t, f.Handler.CheckSavesPermission(ctx, caller.DID, caller.SessionID), ErrSavesNotAuthorized)
		})
	}
}
