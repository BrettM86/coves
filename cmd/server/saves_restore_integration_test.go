//go:build integration

package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/config"
	"Coves/tests/testkit"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSavesRestoreStartup(t *testing.T) {
	const owner = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
	a := savesWiringApplication(config.SavesConfig{
		AuthorizationEnabled: true, ConsentVersion: "restore-1",
		CredentialKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	})
	a.db = testkit.DB(t)
	a.sessionCoordinationDB = a.db
	require.NoError(t, a.buildAuth())
	dir := identity.NewMockDirectory()
	dir.Insert(identity.Identity{DID: owner, Handle: "owner.example", Services: map[string]identity.ServiceEndpoint{
		"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: "https://example.com"},
	}})
	a.oauthClient.ClientApp.Dir = dir
	provider := &restorePAR{owner: owner}
	a.oauthClient.ClientApp.Client.Transport = provider
	a.oauthClient.ClientApp.Resolver.Client.Transport = provider
	start := func(admitted bool) *http.Request {
		t.Helper()
		h := oauth.NewOAuthHandler(a.oauthClient, a.oauthStore, a.savesAuthorizationOptions()...)
		assert.Equal(t, admitted, h.SavesDiscoveryWake() != nil)
		login := httptest.NewRecorder()
		h.HandleLogin(login, httptest.NewRequest(http.MethodGet, "/oauth/login?handle=owner.example&redirect=/saved", nil))
		require.Equal(t, http.StatusFound, login.Code)
		require.Contains(t, login.Header().Get("Location"), "https://example.com/authorize?")
		require.NotEmpty(t, provider.state)
		var pending int
		require.NoError(t, a.db.QueryRowContext(t.Context(), `SELECT count(*) FROM saves_login_requests`).Scan(&pending))
		if !admitted {
			assert.ElementsMatch(t, oauthScopes(), strings.Fields(provider.scope))
			assert.Zero(t, pending)
			return nil
		}
		assert.ElementsMatch(t, append(oauthScopes(), wiringSavesScope), strings.Fields(provider.scope))
		assert.Equal(t, oauthScopes(), a.oauthClient.ClientApp.Config.Scopes)
		assert.Equal(t, 1, pending)
		callback := httptest.NewRequest(http.MethodGet, "/oauth/callback?code=fixture&iss=https://example.com&state="+url.QueryEscape(provider.state), nil)
		for _, cookie := range login.Result().Cookies() {
			callback.AddCookie(cookie)
		}
		return callback
	}
	start(false) // clean restore; external enabled config survived
	_, err := a.db.ExecContext(t.Context(), `
		INSERT INTO saves_stream_checkpoints VALUES ('https://other.example','foreign',7), ('https://coves.example','old',3);
		UPDATE saves_archive_admissions SET backfill_verified=true;
		UPDATE saves_stream_checkpoints SET archive_id='fresh',cursor=0 WHERE origin='https://coves.example'`)
	require.NoError(t, err)
	start(false) // neither another origin nor a prior archive is evidence
	_, err = a.db.ExecContext(t.Context(), `UPDATE saves_archive_admissions SET backfill_verified=true WHERE archive_id='fresh'`)
	require.NoError(t, err)
	finish := func(callback *http.Request) error {
		t.Helper()
		h := oauth.NewOAuthHandler(a.oauthClient, a.oauthStore, a.savesAuthorizationOptions()...)
		w := httptest.NewRecorder()
		h.HandleCallback(w, callback)
		require.Equal(t, "/saved", w.Header().Get("Location"))
		session, err := a.oauthStore.GetSession(t.Context(), owner, provider.state)
		require.NoError(t, err)
		require.Equal(t, owner, session.AccountDID.String())
		return h.CheckSavesPermission(t.Context(), owner, session.SessionID)
	}
	stale := start(true)
	a.cfg.Saves.ConsentVersion = "restore-2"
	require.ErrorIs(t, finish(stale), oauth.ErrSavesNotAuthorized)
	var active int
	require.NoError(t, a.db.QueryRowContext(t.Context(), `SELECT count(*) FROM saves_authorizations WHERE phase='active'`).Scan(&active))
	assert.Zero(t, active, "a superseded login offer cannot activate sync")
	require.NoError(t, finish(start(true)))
	for _, enabled := range []bool{false, true} {
		a.cfg.Saves.AuthorizationEnabled = enabled
		_, err := a.db.ExecContext(t.Context(), `UPDATE saves_archive_admissions SET backfill_verified=false`)
		require.NoError(t, err)
		require.NoError(t, a.buildAuth())
		a.oauthClient.ClientApp.Dir = dir
		a.oauthClient.ClientApp.Client.Transport = provider
		a.oauthClient.ClientApp.Resolver.Client.Transport = provider
		h := oauth.NewOAuthHandler(a.oauthClient, a.oauthStore, a.savesAuthorizationOptions()...)
		require.Nil(t, h.SavesDiscoveryWake())
		require.NoError(t, oauth.RunSessionOperation(t.Context(), a.oauthClient.ClientApp, owner, provider.state, func(session *indigooauth.ClientSession) error {
			_, err := session.RefreshTokens(t.Context())
			return err
		}))
		require.NoError(t, a.db.QueryRowContext(t.Context(), `SELECT count(*) FROM saves_authorizations WHERE phase='active'`).Scan(&active))
		require.Equal(t, 1, active)
		if enabled {
			sealed, err := a.oauthClient.SealSession(owner, provider.state, time.Hour)
			require.NoError(t, err)
			r := httptest.NewRequest(http.MethodPost, "/oauth/logout", nil)
			r.Header.Set("Authorization", "Bearer "+sealed)
			w := httptest.NewRecorder()
			h.HandleLogout(w, r)
			require.Equal(t, http.StatusOK, w.Code)
		}
	}
}

// A restored, verified checkpoint is not enough when a live daemon is
// configured: its current archive must be the one the operator admitted.
// Only the daemon status connection uses HTTP; OAuth stays on restorePAR.
func TestSavesRestoreStartupLiveArchiveAdmission(t *testing.T) {
	const owner = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		verified bool
		admitted bool
	}{
		{"matching verified archive", http.StatusOK, `{"archiveId":"restored"}`, true, true},
		{"replacement archive", http.StatusOK, `{"archiveId":"replacement"}`, true, false},
		{"status unavailable", http.StatusServiceUnavailable, `{"archiveId":"restored"}`, true, false},
		{"malformed status", http.StatusOK, `{"archiveId":`, true, false},
		{"missing archive ID", http.StatusOK, `{}`, true, false},
		{"blank archive ID", http.StatusOK, `{"archiveId":" "}`, true, false},
		{"matching unverified archive", http.StatusOK, `{"archiveId":"restored"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var statusRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/xrpc/network.bsky.jetstream.spaces.getStatus", r.URL.Path)
				statusRequests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			a := savesWiringApplication(config.SavesConfig{
				AuthorizationEnabled: true, ConsentVersion: "restore-live-1",
				CredentialKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
				BrokerURL:     server.URL,
			})
			a.db = testkit.DB(t)
			a.sessionCoordinationDB = a.db
			_, err := a.db.ExecContext(t.Context(), `INSERT INTO saves_stream_checkpoints VALUES ('https://coves.example','restored',7)`)
			require.NoError(t, err)
			_, err = a.db.ExecContext(t.Context(), `UPDATE saves_archive_admissions SET backfill_verified=$1 WHERE archive_id='restored'`, tc.verified)
			require.NoError(t, err)
			require.NoError(t, a.buildAuth())
			dir := identity.NewMockDirectory()
			dir.Insert(identity.Identity{DID: owner, Handle: "owner.example", Services: map[string]identity.ServiceEndpoint{
				"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: "https://example.com"},
			}})
			a.oauthClient.ClientApp.Dir = dir
			provider := &restorePAR{owner: owner}
			a.oauthClient.ClientApp.Client.Transport = provider
			a.oauthClient.ClientApp.Resolver.Client.Transport = provider

			h := oauth.NewOAuthHandler(a.oauthClient, a.oauthStore, a.savesAuthorizationOptions()...)
			assert.Equal(t, tc.admitted, h.SavesDiscoveryWake() != nil)
			login := httptest.NewRecorder()
			h.HandleLogin(login, httptest.NewRequest(http.MethodGet, "/oauth/login?handle=owner.example&redirect=/saved", nil))
			require.Equal(t, http.StatusFound, login.Code, login.Body.String())
			require.Contains(t, login.Header().Get("Location"), "https://example.com/authorize?")
			require.NotEmpty(t, provider.state)
			wantScopes := oauthScopes()
			wantPending := 0
			if tc.admitted {
				wantScopes = append(wantScopes, wiringSavesScope)
				wantPending = 1
			}
			assert.ElementsMatch(t, wantScopes, strings.Fields(provider.scope))
			assert.Equal(t, oauthScopes(), a.oauthClient.ClientApp.Config.Scopes)
			var pending int
			require.NoError(t, a.db.QueryRowContext(t.Context(), `SELECT count(*) FROM saves_login_requests`).Scan(&pending))
			assert.Equal(t, wantPending, pending, "unadmitted live archives must not create combined-login offers")
			if tc.verified {
				assert.Positive(t, statusRequests.Load(), "startup must check the configured daemon, not just the restored DB")
			}
		})
	}
}

// Observe the scopes sent to the provider and grant exactly those scopes.
type restorePAR struct{ owner, state, scope string }

func (p *restorePAR) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/.well-known/oauth-protected-resource":
		_, _ = io.WriteString(w, `{"resource":"https://example.com","authorization_servers":["https://example.com"]}`)
	case "/.well-known/oauth-authorization-server":
		_, _ = io.WriteString(w, `{"issuer":"https://example.com","authorization_endpoint":"https://example.com/authorize",
			"token_endpoint":"https://example.com/token","pushed_authorization_request_endpoint":"https://example.com/par",
			"response_types_supported":["code"],"grant_types_supported":["authorization_code","refresh_token"],
			"code_challenge_methods_supported":["S256"],"token_endpoint_auth_methods_supported":["none","private_key_jwt"],
			"token_endpoint_auth_signing_alg_values_supported":["ES256"],"scopes_supported":["atproto"],
			"authorization_response_iss_parameter_supported":true,"require_pushed_authorization_requests":true,
			"dpop_signing_alg_values_supported":["ES256"],"client_id_metadata_document_supported":true}`)
	case "/par":
		p.state, p.scope = r.FormValue("state"), r.FormValue("scope")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"request_uri":"urn:ietf:params:oauth:request_uri:test","expires_in":60}`)
	case "/token":
		scope := strings.Replace(p.scope, "authority=self", "authority="+p.owner, 1)
		_, _ = fmt.Fprintf(w, `{"access_token":"fixture-access","refresh_token":"fixture-refresh","token_type":"DPoP","expires_in":3600,"scope":%q,"sub":%q}`, scope, p.owner)
	default:
		http.NotFound(w, r)
	}
	return w.Result(), nil
}
