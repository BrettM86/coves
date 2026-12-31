//go:build integration

package oauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	coreerrors "Coves/internal/core/errors"
	"Coves/internal/crypto/credentialcipher"
	"Coves/tests/testkit"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var loginBase = strings.Join(covesOrdinaryScopes, " ")

type pendingLogin struct {
	state   string
	cookies []*http.Cookie
}

// Read state at the provider, not from either store. No incremental endpoints.
func (in *savesCycleInstance) beginLogin(t *testing.T, mobile bool) pendingLogin {
	t.Helper()
	var start *httptest.ResponseRecorder
	if mobile {
		start = startMobileChallengeLogin(in.Handler, savesOwnerHandle, loginSavesChallenge())
	} else {
		start = httptest.NewRecorder()
		in.Handler.HandleLogin(start, httptest.NewRequest(http.MethodGet, savesOrigin+"/oauth/login?handle="+savesOwnerHandle+"&redirect=/saved", nil))
	}
	require.Equal(t, http.StatusFound, start.Code)
	require.Contains(t, start.Header().Get("Location"), "https://example.com/authorize?")
	in.f.mu.Lock()
	state := in.f.parState
	in.f.mu.Unlock()
	require.NotEmpty(t, state)
	return pendingLogin{state, start.Result().Cookies()}
}

func (in *savesCycleInstance) finishWeb(t *testing.T, p pendingLogin) *savesCaller {
	t.Helper()
	response := in.f.Callback(in.Handler, p.state, nil, p.cookies)
	require.Equal(t, "/saved", response.Header().Get("Location"), "ordinary sign-in must complete without a Saves step")
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "coves_session" {
			sealed, err := in.Client.UnsealSession(cookie.Value)
			require.NoError(t, err)
			return &savesCaller{DID: withdrawalOwner, SessionID: sealed.SessionID, Token: cookie.Value, Cookie: true, Origin: savesOrigin}
		}
	}
	t.Fatal("no ordinary session cookie")
	return nil
}

func (in *savesCycleInstance) ordinaryLogin(t *testing.T, caller *savesCaller) *indigooauth.ClientSessionData {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/oauth/session", nil)
	caller.apply(r)
	session, err := in.Handler.GetSessionFromRequest(r)
	require.NoError(t, err)
	require.Equal(t, caller.DID, session.AccountDID)
	require.Equal(t, caller.SessionID, session.SessionID)
	return session
}

func (in *savesCycleInstance) noEnrollment(t *testing.T, session string) {
	t.Helper()
	require.Error(t, in.Handler.CheckSavesPermission(t.Context(), withdrawalOwner, session))
	require.Empty(t, discoveryDue(t, in))
	checks, err := in.Private.SavesGrantChecks(t.Context(), savesOrigin)
	require.NoError(t, err)
	require.Empty(t, checks, "no background refresh authority")
}

// scripts/pg-backup.sh retains ordinary tables. Check their actual values,
// including the pending snapshot taken before callback consumes the request.
func ordinaryOAuthRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	var snapshot string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT coalesce(string_agg(data,''),'') FROM (
		SELECT row_to_json(r)::text AS data FROM oauth_requests r UNION ALL
		SELECT row_to_json(s)::text FROM oauth_sessions s) rows`).Scan(&snapshot))
	return snapshot
}

func assertLoginSecretsAbsent(t *testing.T, snapshot string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		require.NotEmpty(t, secret)
		require.False(t, strings.Contains(snapshot, secret), "raw combined credential in ordinary backup")
	}
}

func TestSavesLoginWeb(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	in := newSavesCycleInstance(t, f, db)
	p := in.beginLogin(t, false)
	pending := ordinaryOAuthRows(t, db)
	web := in.finishWeb(t, p)
	data := in.ordinaryLogin(t, web)
	require.NoError(t, in.Handler.CheckSavesPermission(t.Context(), web.DID, web.SessionID))
	require.Len(t, discoveryDue(t, in), 1)
	f.mu.Lock()
	verifier := f.verifier
	f.mu.Unlock()
	assertLoginSecretsAbsent(t, pending, verifier, data.DPoPPrivateKeyMultibase)
	assertLoginSecretsAbsent(t, ordinaryOAuthRows(t, db), "saves-fixture-access", "saves-fixture-refresh", data.DPoPPrivateKeyMultibase)
}

func TestSavesLoginCredentialKeyRecovery(t *testing.T) {
	for _, path := range []string{"startup", "ordinary"} {
		t.Run(path, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			f := newSavesFixture(t)
			f.TokenScope = loginBase + " " + savesNormalizedScope
			installSavesCycleProvider(t, f).combinedScope = f.TokenScope
			in := newSavesCycleInstance(t, f, db)
			web := in.finishWeb(t, in.beginLogin(t, false))
			require.NoError(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))

			wrong := newSavesCycleInstance(t, f, db)
			otherKey, err := credentialcipher.New([]byte("saves-other-credential-key-00000"))
			require.NoError(t, err)
			wrong.Private.cipher = otherKey
			before := f.TokenRequests()
			if path == "startup" {
				complete, err := wrong.Handler.CheckSavesGrantCoverage(ctx)
				assert.Error(t, err)
				assert.False(t, complete)
			} else {
				require.Error(t, wrong.refreshLogin(t, web))
			}
			require.Error(t, wrong.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
			require.Equal(t, before, f.TokenRequests())

			restored := newSavesCycleInstance(t, f, db)
			complete, err := restored.Handler.CheckSavesGrantCoverage(ctx)
			require.NoError(t, err)
			require.True(t, complete)
			assert.NoError(t, restored.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
			restored.ordinaryLogin(t, web)
		})
	}
}

func TestSavesLoginExpiredCandidate(t *testing.T) {
	for _, history := range []string{"first", "active", "logged out", "withdrawn"} {
		t.Run(history, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			f := newSavesFixture(t)
			f.TokenScope = loginBase + " " + savesNormalizedScope
			in := newSavesCycleInstance(t, f, db)
			var prior *savesCaller
			var expiry time.Time
			if history != "first" {
				prior = in.finishWeb(t, in.beginLogin(t, false))
				require.NoError(t, in.Handler.CheckSavesPermission(ctx, prior.DID, prior.SessionID))
				expiry = loginExpiry(t, db, prior)
				switch history {
				case "logged out":
					require.NoError(t, in.Private.LogoutSession(ctx, prior.DID, prior.SessionID))
				case "withdrawn":
					require.NoError(t, withdrawalConfirm(ctx, in))
				}
			}
			// Fail only the second transaction of completeLogin, after the
			// ordinary login and its candidate have committed.
			_, err := db.ExecContext(ctx, `ALTER TABLE saves_authorizations ADD CONSTRAINT fail_activation CHECK (phase <> 'active') NOT VALID`)
			require.NoError(t, err)
			web := in.finishWeb(t, in.beginLogin(t, false))
			_, err = db.ExecContext(ctx, `ALTER TABLE saves_authorizations DROP CONSTRAINT fail_activation`)
			require.NoError(t, err)
			var grant string
			require.NoError(t, db.QueryRowContext(ctx, `UPDATE saves_authorizations SET expires_at=now()-interval '1 minute'
				WHERE state=$1 AND phase='candidate' RETURNING grant_session_id`, web.SessionID).Scan(&grant))
			before, err := in.Private.SavesFence(ctx, web.DID, savesOrigin, web.SessionID)
			require.NoError(t, err)
			require.NotEmpty(t, before.incarnation)
			_, err = in.Private.CleanupExpiredSavesAuthorizations(ctx, time.Hour)
			require.NoError(t, err)
			in.ordinaryLogin(t, web)
			require.Error(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
			_, err = in.Private.GetSession(ctx, web.DID, grant)
			require.ErrorIs(t, err, ErrSessionNotFound)
			after, err := in.Private.SavesFence(ctx, web.DID, savesOrigin, web.SessionID)
			require.NoError(t, err)
			if history == "first" {
				assert.Empty(t, after.incarnation, "no enrollment ever activated")
				var remains bool
				require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM saves_authorizations WHERE state=$1)
					OR EXISTS(SELECT FROM saves_session_fences WHERE session_id=$1)`, web.SessionID).Scan(&remains))
				assert.False(t, remains, "no abandoned authorization or session fence")
				return
			}
			require.Equal(t, before, after, "cleanup cannot reset an existing enrollment fence")
			if history == "active" {
				require.NoError(t, in.Handler.CheckSavesPermission(ctx, prior.DID, prior.SessionID))
			}
			if history == "logged out" {
				var deadline time.Time
				require.NoError(t, db.QueryRowContext(ctx, `SELECT expires_at FROM saves_authorizations WHERE state=$1 AND lost_at IS NOT NULL`, prior.SessionID).Scan(&deadline))
				require.Equal(t, expiry, deadline)
			}
		})
	}
}

func TestSavesLoginMobile(t *testing.T) {
	t.Run("legacy without verifier", func(t *testing.T) {
		f := newSavesFixture(t)
		f.TokenScope = loginBase
		in := newSavesCycleInstance(t, f, testkit.DB(t))
		start := startMobileChallengeLogin(in.Handler, savesOwnerHandle, nil)
		require.Equal(t, http.StatusFound, start.Code)
		f.mu.Lock()
		state := f.parState
		f.mu.Unlock()
		link := renderedDeepLink(t, f.Callback(in.Handler, state, nil, start.Result().Cookies())).Query()
		in.ordinaryLogin(t, &savesCaller{DID: withdrawalOwner, SessionID: link.Get("session_id"), Token: link.Get("token")})
		in.noEnrollment(t, link.Get("session_id"))
		par, _ := f.PARs()
		require.Len(t, par, 1)
		require.ElementsMatch(t, covesOrdinaryScopes, par[0])
	})
	for _, mode := range []string{"redeem", "restart", "bad verifier", "abandoned", "unbound"} {
		t.Run(mode, func(t *testing.T) {
			f := newSavesFixture(t)
			f.TokenScope = loginBase + " " + savesNormalizedScope
			in := newSavesCycleInstance(t, f, testkit.DB(t))
			p := in.beginLogin(t, true)
			if mode == "unbound" {
				p.cookies = nil
			}
			response := f.Callback(in.Handler, p.state, nil, p.cookies)
			in.noEnrollment(t, p.state)
			if mode == "unbound" {
				require.False(t, strings.Contains(response.Body.String(), "code="))
				return
			}
			require.Equal(t, http.StatusOK, response.Code, "combined login must render the ordinary mobile completion page")
			code := renderedDeepLink(t, response).Query().Get("code")
			require.NotEmpty(t, code, "combined login must issue the ordinary mobile code")
			if mode == "abandoned" {
				assertLoginSecretsAbsent(t, ordinaryOAuthRows(t, in.Private.db), "saves-fixture-access", "saves-fixture-refresh")
				return
			}
			verifier := savesMobileVerifier
			if mode == "bad verifier" {
				verifier += "x"
			}
			if mode == "restart" {
				in = newSavesCycleInstance(t, f, in.Private.db)
			}
			token := postMobileToken(in.Handler, "application/json", tokenBody(code, verifier))
			if mode == "bad verifier" {
				require.Equal(t, http.StatusBadRequest, token.Code)
				in.noEnrollment(t, p.state)
				return
			}
			require.Equal(t, http.StatusOK, token.Code)
			var result mobileTokenResponse
			require.NoError(t, json.Unmarshal(token.Body.Bytes(), &result))
			in.ordinaryLogin(t, &savesCaller{DID: withdrawalOwner, SessionID: result.SessionID, Token: result.SealedToken})
			if mode == "restart" {
				require.Error(t, in.Handler.CheckSavesPermission(t.Context(), withdrawalOwner, result.SessionID))
				require.NoError(t, in.Handler.CheckDueSavesGrants(t.Context()))
			}
			require.NoError(t, in.Handler.CheckSavesPermission(t.Context(), withdrawalOwner, result.SessionID))
			require.Len(t, discoveryDue(t, in), 1)
		})
	}
}

func TestSavesLoginNoConsent(t *testing.T) {
	t.Run("base also rejected", func(t *testing.T) {
		f := newSavesFixture(t)
		f.rejectScope = "atproto"
		in := newSavesCycleInstance(t, f, testkit.DB(t))
		response := httptest.NewRecorder()
		in.Handler.HandleLogin(response, httptest.NewRequest(http.MethodGet, savesOrigin+"/oauth/login?handle="+savesOwnerHandle, nil))
		require.Contains(t, response.Header().Get("Location"), "/login?error=")
		par, _ := f.PARs()
		require.Len(t, par, 2, "base rejection must end fallback")
		require.Contains(t, par[0], savesScope)
		require.ElementsMatch(t, covesOrdinaryScopes, par[1])
	})
	for _, tc := range []struct{ name, scope string }{
		{"base", loginBase},
		{"unsupported", loginBase},
		{"broader", loginBase + " " + savesNormalizedScope + " repo:app.bsky.feed.post?action=create"},
		{"reduced", loginBase + " " + strings.Replace(savesNormalizedScope, "action=delete&", "", 1)},
		{"foreign", loginBase + " " + strings.Replace(savesNormalizedScope, savesOwnerDID, savesModeratorDID, 1)},
		{"pilot cutoff", loginBase + " " + savesNormalizedScope},
		{"reinstatement failed", loginBase + " " + savesNormalizedScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSavesFixture(t)
			f.TokenScope = tc.scope
			if tc.name == "unsupported" {
				f.rejectScope = "space:"
			}
			in := newSavesCycleInstance(t, f, testkit.DB(t))
			p := in.beginLogin(t, false)
			if tc.name == "pilot cutoff" {
				require.NoError(t, os.WriteFile(in.Handler.saves.pilotFile, []byte("off"), 0o600))
			}
			if tc.name == "reinstatement failed" {
				indexer := &stubIndexer{err: coreerrors.ErrReinstateFailed}
				in.Handler.userIndexer = indexer
				response := f.Callback(in.Handler, p.state, nil, p.cookies)
				require.Positive(t, indexer.calls, "combined callback must reach normal identity checks")
				require.NotEqual(t, "/saved", response.Header().Get("Location"))
				in.noEnrollment(t, p.state)
				return
			}
			web := in.finishWeb(t, p)
			in.ordinaryLogin(t, web)
			if tc.name == "pilot cutoff" {
				setPilot(t, in.Handler, "on")
			}
			in.noEnrollment(t, web.SessionID)
			par, _ := f.PARs()
			if tc.name == "unsupported" {
				require.Len(t, par, 2, "invalid_scope retries once with only ordinary scopes")
				require.ElementsMatch(t, covesOrdinaryScopes, par[1])
			} else {
				require.Len(t, par, 1)
			}
			require.Contains(t, par[0], savesScope)
		})
	}
}

func (in *savesCycleInstance) refreshLogin(t *testing.T, web *savesCaller) error {
	ctx := t.Context()
	return RunSessionOperation(ctx, in.Client.ClientApp, web.DID, web.SessionID, func(s *indigooauth.ClientSession) error {
		_, err := s.RefreshTokens(ctx)
		return err
	})
}

func TestSavesLoginRotation(t *testing.T) {
	ctx := t.Context()
	db := testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	provider := installSavesCycleProvider(t, f)
	provider.combinedScope = f.TokenScope
	provider.narrowAt = 3
	resource := installDiscoveryResource(f, false)
	first, second := newSavesCycleInstance(t, f, db), newSavesCycleInstance(t, f, db)
	web := first.finishWeb(t, first.beginLogin(t, false))
	due := discoveryDue(t, first)
	require.Len(t, due, 1)
	// A private validation rotates the family while a second replica tries
	// an ordinary refresh. The provider rejects reuse of any refresh token.
	provider.holdNextRefresh()
	defer provider.releaseRefresh()
	validated := make(chan error, 1)
	go func() { validated <- first.Handler.RevalidateSavesGrants(ctx) }()
	provider.awaitHeldRefresh(t)
	done := make(chan struct{})
	var ordinaryErr error
	go func() { defer close(done); ordinaryErr = second.refreshLogin(t, web) }()
	waited := awaitSavesLockWaiters(t, db, 1, done)
	provider.releaseRefresh()
	<-done
	require.NoError(t, <-validated)
	require.NoError(t, ordinaryErr)
	require.True(t, waited, "ordinary refresh must wait for the private rotation")
	require.NoError(t, first.Handler.WithSavesGrant(ctx, due[0], discoveryGetSpaceThrough))
	calls := resource.calls()
	require.Len(t, calls, 1)
	require.True(t, calls[0] == "DPoP saves-refreshed-access-2", "private dispatch must see the ordinary rotation")
	assertLoginSecretsAbsent(t, ordinaryOAuthRows(t, db), "saves-refreshed-access-2", "saves-refreshed-refresh-2")

	// The issuer drops Saves while leaving ordinary scopes intact.
	require.NoError(t, second.refreshLogin(t, web))
	first.noEnrollment(t, web.SessionID)
	require.Error(t, first.Handler.WithSavesGrant(ctx, due[0], discoveryGetSpaceThrough))
	require.Len(t, resource.calls(), 1, "no private dispatch with the narrowed token")
	require.NoError(t, first.refreshLogin(t, web))
	first.ordinaryLogin(t, web)
}

func TestSavesLoginEnd(t *testing.T) {
	for _, reason := range []string{"rejected", "expired"} {
		t.Run(reason, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			f := newSavesFixture(t)
			f.TokenScope = loginBase + " " + savesNormalizedScope
			provider := installSavesCycleProvider(t, f)
			provider.combinedScope = f.TokenScope
			in := newSavesCycleInstance(t, f, db)
			peer := in.finishWeb(t, in.beginLogin(t, false))
			f.mu.Lock()
			f.tokenFields = `"access_token":"other-access","refresh_token":"other-refresh",`
			f.mu.Unlock()
			web := in.finishWeb(t, in.beginLogin(t, false))
			if reason == "expired" {
				_, err := db.ExecContext(ctx, `UPDATE oauth_sessions SET expires_at=now()-interval '1 minute' WHERE session_id=$1`, web.SessionID)
				require.NoError(t, err)
				n, err := in.Ordinary.CleanupExpiredSessions(ctx)
				require.NoError(t, err)
				require.EqualValues(t, 1, n)
			} else {
				require.ErrorIs(t, in.refreshLogin(t, web), ErrRefreshRejected)
				provider.mu.Lock()
				provider.refreshes = 0 // peer starts its own rotating family
				provider.mu.Unlock()
			}
			_, err := in.Ordinary.GetSession(ctx, web.DID, web.SessionID)
			require.ErrorIs(t, err, ErrSessionNotFound)
			restart := newSavesCycleInstance(t, f, db)
			complete, err := restart.Handler.CheckSavesGrantCoverage(ctx)
			require.NoError(t, err)
			require.True(t, complete)
			require.NoError(t, restart.Handler.CheckSavesPermission(ctx, peer.DID, peer.SessionID))
			var lost bool
			require.NoError(t, db.QueryRowContext(ctx, `SELECT lost_at IS NOT NULL AND NOT EXISTS
				(SELECT FROM saves_grant_sessions WHERE session_id=grant_session_id) FROM saves_authorizations WHERE state=$1`, web.SessionID).Scan(&lost))
			require.True(t, lost)
		})
	}
}

func TestSavesLoginLifetime(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	installSavesCycleProvider(t, f).combinedScope = f.TokenScope
	in := newSavesCycleInstance(t, f, db)
	web := in.finishWeb(t, in.beginLogin(t, false))
	for _, mode := range []string{"private", "ordinary", "disconnected"} {
		var before, updated, expiry, after time.Time
		require.NoError(t, db.QueryRowContext(ctx, `UPDATE oauth_sessions SET expires_at=now()+interval '1 minute', updated_at=now()-interval '1 day' WHERE session_id=$1 RETURNING expires_at,updated_at`, web.SessionID).Scan(&before, &updated))
		if mode == "private" {
			require.NoError(t, in.Handler.RevalidateSavesGrants(ctx))
		} else {
			if mode == "disconnected" {
				require.NoError(t, withdrawalConfirm(t.Context(), in))
			}
			require.NoError(t, in.refreshLogin(t, web))
		}
		require.NoError(t, db.QueryRowContext(ctx, `SELECT expires_at,updated_at FROM oauth_sessions WHERE session_id=$1`, web.SessionID).Scan(&expiry, &after))
		if mode == "private" {
			require.Equal(t, before, expiry)
			require.Equal(t, updated, after)
		} else {
			require.True(t, expiry.After(before) && after.After(updated), mode)
		}
	}
}

func TestSavesLoginMove(t *testing.T) {
	for _, mode := range []string{"base", "ordinary narrowing", "private narrowing"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newSavesFixture(t)
			f.TokenScope = loginBase
			if mode != "base" {
				f.TokenScope += " " + savesNormalizedScope
			}
			provider := installSavesCycleProvider(t, f)
			provider.combinedScope, provider.narrowAt = f.TokenScope, 1
			in := newSavesCycleInstance(t, f, testkit.DB(t))
			web := in.finishWeb(t, in.beginLogin(t, false))
			move := func() error {
				return MoveSession(ctx, in.Client.ClientApp, web.DID, web.SessionID, "aggregator", func(context.Context, *indigooauth.ClientSessionData) error { return nil })
			}
			if mode != "base" {
				require.ErrorContains(t, move(), "cannot transfer personal Space")
				if mode == "private narrowing" {
					var before, after time.Time
					require.NoError(t, in.Private.db.QueryRowContext(ctx, `UPDATE oauth_sessions SET expires_at=now()+interval '1 minute' WHERE session_id=$1 RETURNING expires_at`, web.SessionID).Scan(&before))
					require.Error(t, in.Handler.RevalidateSavesGrants(ctx))
					in.noEnrollment(t, web.SessionID)
					require.NoError(t, in.Private.db.QueryRowContext(ctx, `SELECT expires_at FROM oauth_sessions WHERE session_id=$1`, web.SessionID).Scan(&after))
					require.Equal(t, before, after)
				}
				require.NoError(t, in.refreshLogin(t, web))
			}
			in.noEnrollment(t, web.SessionID)
			require.NoError(t, move())
			moved, err := in.Ordinary.GetSession(ctx, web.DID, "aggregator")
			require.NoError(t, err)
			require.ElementsMatch(t, covesOrdinaryScopes, moved.Scopes)
		})
	}
}

func TestSavesLoginNarrowDuringDisconnect(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	provider := installSavesCycleProvider(t, f)
	provider.combinedScope, provider.narrowAt = f.TokenScope, 1
	in := newSavesCycleInstance(t, f, db)
	web := in.finishWeb(t, in.beginLogin(t, false))

	// Pause withdrawal after grant retirement. Rotation must wait for commit.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `LOCK TABLE saves_erasures IN SHARE MODE`)
	require.NoError(t, err)
	status := make(chan error, 1)
	go func() { status <- withdrawalConfirm(ctx, in) }()
	require.True(t, awaitSavesLockWaiters(t, db, 1, ctx.Done()))
	rotated := make(chan error, 1)
	go func() { rotated <- in.refreshLogin(t, web) }()
	require.True(t, awaitSavesLockWaiters(t, db, 2, ctx.Done()))
	require.NoError(t, tx.Rollback())
	rotationErr, withdrawalErr := <-rotated, <-status
	require.NoError(t, withdrawalErr)
	assert.NoError(t, rotationErr)
	in.noEnrollment(t, web.SessionID)
	// The provider accepts only the replacement issued during disconnect.
	require.NoError(t, in.refreshLogin(t, web))
	in.ordinaryLogin(t, web)
}

func TestSavesLoginDisconnect(t *testing.T) {
	ctx := t.Context()
	db := testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	resource := installDiscoveryResource(f, false)
	first, second := newSavesCycleInstance(t, f, db), newSavesCycleInstance(t, f, db)
	web := first.finishWeb(t, first.beginLogin(t, false))
	f.mu.Lock()
	f.tokenFields = `"access_token":"peer-access","refresh_token":"peer-refresh",`
	f.mu.Unlock()
	peer := second.finishWeb(t, second.beginLogin(t, false))
	require.NotEqual(t, web.SessionID, peer.SessionID)
	require.NoError(t, first.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
	require.NoError(t, second.Handler.CheckSavesPermission(ctx, peer.DID, peer.SessionID))
	old := discoveryDue(t, first)
	require.Len(t, old, 1)
	late := second.beginLogin(t, false)
	phone := second.beginLogin(t, true)
	f.mu.Lock()
	f.tokenFields = `"access_token":"phone-access","refresh_token":"phone-refresh",`
	f.mu.Unlock()
	code := renderedDeepLink(t, f.Callback(second.Handler, phone.state, nil, phone.cookies)).Query().Get("code")
	require.NotEmpty(t, code)
	require.NoError(t, withdrawalConfirm(t.Context(), first))
	queued, _ := withdrawalPending(t, first.Private)
	require.Equal(t, []withdrawalErasure{{savesOwnerDID, savesOrigin, old[0].Generation}}, queued)
	first.ordinaryLogin(t, web)
	second.ordinaryLogin(t, peer)
	first.noEnrollment(t, web.SessionID)
	second.noEnrollment(t, peer.SessionID)

	// Neither a pending provider callback nor a valid late verifier can
	// undo withdrawal. Both are still legitimate ordinary sign-ins.
	f.mu.Lock()
	f.tokenFields = `"access_token":"late-access","refresh_token":"late-refresh",`
	f.mu.Unlock()
	lateWeb := second.finishWeb(t, late)
	second.ordinaryLogin(t, lateWeb)
	second.noEnrollment(t, lateWeb.SessionID)
	token := postMobileToken(second.Handler, "application/json", tokenBody(code, savesMobileVerifier))
	require.Equal(t, http.StatusOK, token.Code)
	var mobile mobileTokenResponse
	require.NoError(t, json.Unmarshal(token.Body.Bytes(), &mobile))
	second.ordinaryLogin(t, &savesCaller{DID: withdrawalOwner, SessionID: mobile.SessionID, Token: mobile.SealedToken})
	second.noEnrollment(t, mobile.SessionID)
	f.mu.Lock()
	f.tokenFields = `"access_token":"web-rotated-access","refresh_token":"web-rotated-refresh",`
	f.mu.Unlock()
	require.NoError(t, first.refreshLogin(t, web))
	first.noEnrollment(t, web.SessionID)
	assertLoginSecretsAbsent(t, ordinaryOAuthRows(t, db), "late-access", "late-refresh", "peer-access", "peer-refresh", "phone-access", "phone-refresh", "web-rotated-access", "web-rotated-refresh")

	f.mu.Lock()
	f.tokenFields = `"access_token":"fresh-access","refresh_token":"fresh-refresh",`
	f.mu.Unlock()
	fresh := first.finishWeb(t, first.beginLogin(t, false))
	require.NoError(t, first.Handler.CheckSavesPermission(ctx, fresh.DID, fresh.SessionID))
	require.Error(t, first.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
	due := discoveryDue(t, first)
	require.Len(t, due, 1)
	require.Greater(t, due[0].Generation, old[0].Generation)
	require.Error(t, second.Handler.WithSavesGrant(ctx, old[0], discoveryGetSpaceThrough))
	require.Empty(t, resource.calls())
}
