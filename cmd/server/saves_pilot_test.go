package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/config"

	indigo "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSavesDefaultWiring(t *testing.T) {
	const did = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
	config.ClearEnvForTest(t)
	t.Setenv("IS_DEV_ENV", "true")
	t.Setenv("DATABASE_URL", "postgres://unused.invalid/unused")
	t.Setenv("SAVES_CREDENTIAL_KEY", "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	path := filepath.Join(t.TempDir(), "control")
	require.NoError(t, os.WriteFile(path, []byte("on"), 0o600))
	for _, tc := range []struct{ name, enabled, file string }{
		{"default", "", ""},
		{"disabled", "false", ""},
		{"emergency control", "", path},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SAVES_AUTHORIZATION_ENABLED", tc.enabled)
			t.Setenv("SAVES_PILOT_FILE", tc.file)
			cfg, err := config.Load()
			require.NoError(t, err)
			a := savesWiringApplication(cfg.Saves)
			require.NoError(t, a.buildAuth())
			a.oauthClient.ClientApp.Dir = identity.NewMockDirectory()
			ordinary := indigo.NewMemStore()
			require.NoError(t, ordinary.SaveSession(t.Context(), indigo.ClientSessionData{AccountDID: did, SessionID: "phone", Scopes: []string{"atproto"}}))
			h := oauth.NewOAuthHandler(a.oauthClient, ordinary, a.savesAuthorizationOptions()...)
			token, err := a.oauthClient.SealSession(did, "phone", time.Hour)
			require.NoError(t, err)
			disclose := func(enabled bool) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, "/oauth/authorize?purpose=saves", nil)
				r.Header.Set("Authorization", "Bearer "+token)
				response := httptest.NewRecorder()
				h.HandleAuthorizationDisclosure(response, r)
				var body map[string]any
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
				assert.NotContains(t, body, "csrf_token")
				assert.NotContains(t, body, "enable_label")
				assert.NotContains(t, body, "cancel_label")
				if enabled {
					require.Equal(t, http.StatusOK, response.Code)
					assert.Equal(t, "saves", body["purpose"])
					assert.Equal(t, did, body["account"])
					assert.Equal(t, "coves.example", body["instance"])
					assert.Equal(t, cfg.Saves.ConsentVersion, body["consent_version"])
					assert.Equal(t, "/oauth/authorize/retention", body["retention_url"])
				} else {
					assert.Equal(t, http.StatusNotFound, response.Code)
					assert.Equal(t, "not_found", body["error"])
					assert.Len(t, body, 1, "only the error is available")
				}
			}
			disclose(tc.enabled != "false")
			if tc.file != "" {
				require.NoError(t, os.WriteFile(path, []byte("off"), 0o600))
				disclose(false)
				require.NoError(t, os.Remove(path))
				disclose(false)
			}
		})
	}
}

type pilotQueue struct {
	withdrawalErasureQueue
	err error
}

func (q *pilotQueue) SavesHealth(context.Context) (oauth.SavesHealth, error) {
	return oauth.SavesHealth{PendingReplayGap: 34, ImportBacklog: 5, FailedGrants: 3, Rejected: 11}, q.err
}

func TestSavesPilotHealth(t *testing.T) {
	// main passes the metadata-only store to the same cycle as the fixture.
	var store savesErasureQueue = oauth.NewPostgresSavesAuthorizationStore(nil, nil)
	_, reports := store.(interface {
		SavesHealth(context.Context) (oauth.SavesHealth, error)
	})
	assert.True(t, reports, "the production erasure queue must supply health samples")
	log := withdrawalLogs(t)
	q := &pilotQueue{}
	now := time.Unix(1800000000, 0)
	runSavesErasureCycle(t.Context(), q, now)
	var sample map[string]any
	require.NotEmpty(t, log.String(), "no aggregate health emitted by the private maintenance cycle")
	require.NoError(t, json.Unmarshal(log.Bytes(), &sample))
	assert.Equal(t, float64(34), sample["pending_replay_gap"])
	assert.Equal(t, float64(5), sample["import_backlog"])
	assert.Equal(t, float64(3), sample["failed_grants"])
	assert.Equal(t, float64(11), sample["rejected"])
	log.Reset()
	q.err = errors.New("private-error did:plc:private at://subject rkey-1 cid-2 version-3 token-4 callback-5")
	q.pending = append(q.pending, withdrawalErasure(now.Add(-25*time.Hour)))
	q.failing = true
	runSavesErasureCycle(t.Context(), q, now)
	assert.NotContains(t, log.String(), "pending_replay_gap", "discard failed samples")
	assert.Len(t, withdrawalOverdueAlerts(log.String()), 1)
	for _, value := range []string{withdrawalErasureOwner, withdrawalErasureID, "private-error", "did:plc:", "at://", "rkey-1", "cid-2", "version-3", "token-4", "callback-5"} {
		assert.NotContains(t, log.String(), value)
	}
}
