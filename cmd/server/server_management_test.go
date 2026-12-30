package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"Coves/internal/config"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

const serverBanReason = "social.coves.moderation.defs#reasonSpam"

func serverManagementRouter(t *testing.T, db *sql.DB) http.Handler {
	t.Helper()
	config.ClearEnvForTest(t)
	t.Setenv("IS_DEV_ENV", "true")
	t.Setenv("DATABASE_URL", "postgres://unused.invalid/unused")
	t.Setenv("IMAGE_PROXY_ENABLED", "false")
	t.Setenv("TELEGRAM_ALERTS_ENABLED", "")
	t.Setenv("TELEGRAM_ALERT_REASONS", "")
	cfg, err := config.Load()
	require.NoError(t, err)
	cfg.Instance.DID = viewerModerationInstanceDID
	cfg.Moderation.Admins = []string{viewerModerationAdminDID}
	app, err := buildApplication(t.Context(), cfg, db, db, db, db, credentialciphertest.Fixed())
	require.NoError(t, err)
	t.Cleanup(app.Close)
	sessions, store, _ := viewerModerationSessions(viewerModerationAdminDID)
	outsider, otherStore, token := viewerModerationSessions("did:plc:ordinary")
	sessions[token] = outsider[token]
	for key, session := range otherStore.sessions {
		store.sessions[key] = session
	}
	app.instanceAdminAuth = buildInstanceAdminMiddleware(app.moderationAuthority, sessions, store, nil)
	router := chi.NewRouter()
	registerXRPCRoutes(router, app)
	return router
}

func requestServerManagement(router http.Handler, actor, method, body string) *httptest.ResponseRecorder {
	verb := http.MethodGet
	if body != "" {
		verb = http.MethodPost
	}
	request := httptest.NewRequest(verb, "/xrpc/social.coves.moderation."+method, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if actor != "" {
		request.Header.Set("Authorization", "Bearer session-for-"+actor)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func TestServerBanManagementValidation(t *testing.T) {
	connector := &unreachableDatabaseConnector{}
	db := sql.OpenDB(connector)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	router := serverManagementRouter(t, db)
	refuse := func(t *testing.T, actor, method, body string, status int, code string) {
		t.Helper()
		got := requestServerManagement(router, actor, method, body)
		require.Equal(t, status, got.Code, got.Body.String())
		var envelope struct{ Error string }
		require.NoError(t, json.Unmarshal(got.Body.Bytes(), &envelope))
		require.Equal(t, code, envelope.Error)
	}
	for method, body := range map[string]string{"banServer": "{}", "unbanServer": "{}", "listServerBans": ""} {
		t.Run(method, func(t *testing.T) {
			refuse(t, "", method, body, http.StatusUnauthorized, "AuthRequired")
			refuse(t, "did:plc:ordinary", method, body, http.StatusForbidden, "Forbidden")
		})
	}
	for name, body := range map[string]string{
		"protocol-specific ban": `{"kind":"pds","hostname":"peopleandplanet.id","reason":"` + serverBanReason + `"}`,
		"missing reason":        `{"hostname":"peopleandplanet.id"}`,
		"wildcard":              `{"hostname":"*.peopleandplanet.id","reason":"` + serverBanReason + `"}`,
		"missing hostname":      `{"reason":"` + serverBanReason + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			refuse(t, viewerModerationAdminDID, "banServer", body, http.StatusBadRequest, "InvalidRequest")
		})
	}
	t.Run("unsupported reason", func(t *testing.T) {
		refuse(t, viewerModerationAdminDID, "banServer", `{"hostname":"peopleandplanet.id","reason":"not-a-reason"}`, http.StatusBadRequest, "UnsupportedReason")
	})
	t.Run("invalid lift", func(t *testing.T) {
		refuse(t, viewerModerationAdminDID, "unbanServer", `{"kind":"activitypub","hostname":"lemmy.ml"}`, http.StatusBadRequest, "InvalidRequest")
		refuse(t, viewerModerationAdminDID, "unbanServer", `{"hostname":"https://lemmy.ml"}`, http.StatusBadRequest, "InvalidRequest")
	})
	require.Zero(t, connector.attempts.Load())
}
