package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"

	"Coves/internal/api/handlers/actor"
	"Coves/internal/api/middleware"
	"Coves/internal/config"
	"Coves/internal/core/comments"
	"Coves/internal/core/saves"
	"Coves/internal/db/postgres"
)

type savedRouteAccess struct{ err error }

func (a savedRouteAccess) SavesReadGrant(_ context.Context, did syntax.DID, _ string) (saves.GrantWork, error) {
	return saves.GrantWork{OwnerDID: did, GrantSessionID: "private-grant"}, a.err
}

func (savedRouteAccess) SavesReadState(context.Context, saves.GrantWork) (bool, saves.Progress, error) {
	return true, saves.Progress{Authorized: true}, nil
}

func TestGetSavedEnabledWiring(t *testing.T) {
	a, handler := savesWiredHandler(t, config.SavesConfig{
		AuthorizationEnabled: true, ConsentVersion: "saves-consent-draft-1",
		CredentialKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	})
	a.oauthHandler = handler
	a.postRepo = postgres.NewPostRepository(a.db)
	a.commentService = comments.NewCommentService(nil, nil, a.postRepo, nil, a.oauthClient, a.oauthStore, nil)

	saved := a.savedHandler()
	require.Same(t, handler, saved.Pages.Access)
	require.NotNil(t, saved.Pages.Discovery)
	require.Same(t, handler, saved.Pages.Discovery.Catalogue)
	require.NotNil(t, saved.Pages.Discovery.Lookup)
	require.NotNil(t, saved.Pages.Groups)
	require.NotNil(t, saved.Hydrator.ReadState)
	require.NotNil(t, saved.Hydrator.Targets)
	require.NotNil(t, saved.Hydrator.Identities)
	require.NotNil(t, saved.Hydrator.Posts)
	require.NotNil(t, saved.Hydrator.Comments)
	require.NotZero(t, saved.Pages.Tokens)
	require.Equal(t, saved.Pages.Tokens, saved.Hydrator.Tokens)
}

func TestGetSavedPrivateRoute(t *testing.T) {
	const path = "/xrpc/social.coves.actor.getSaved"
	const did = "did:plc:savedowner"
	const otherDID = "did:plc:otherowner"
	const bearer = "private-bearer"
	unsealer := wiringSessionUnsealer{
		bearer:             {DID: did, SessionID: "browser"},
		"private-expired":  {DID: did, SessionID: "expired"},
		"private-invalid":  {DID: "private-invalid-did", SessionID: "browser"},
		"private-mismatch": {DID: did, SessionID: "mismatch"},
	}
	sessions := &wiringOAuthStore{sessions: map[string]*indigooauth.ClientSessionData{
		did + ":browser":  {AccountDID: did, SessionID: "browser"},
		did + ":mismatch": {AccountDID: otherDID, SessionID: "mismatch"},
	}}
	var logs bytes.Buffer
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous); log.SetOutput(writer); log.SetFlags(flags) })

	for _, tc := range []struct {
		name, method, query, token string
		status                     int
	}{
		{"success", "GET", "", bearer, 200},
		{"anonymous", "GET", "?cursor=private-cursor", "", 401},
		{"missing session", "GET", "", "private-expired", 401},
		{"failed unseal", "GET", "", "private-unknown", 401},
		{"invalid DID", "GET", "", "private-invalid", 401},
		{"mismatched DID", "GET", "", "private-mismatch", 401},
		{"store", "GET", "", bearer, 503},
		{"method", "POST", "", bearer, 405},
		{"invalid", "GET", "?filter=private-filter", bearer, 400},
		{"service", "GET", "", bearer, 503},
		{"default off", "GET", "", bearer, 403},
		{"limited", "GET", "?cursor=private-cursor", bearer, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			router, access := newAccessLogCapturedRouter(t)
			auth := middleware.NewOAuthAuthMiddleware(unsealer, sessions)
			source := savedRouteAccess{}
			switch tc.name {
			case "store":
				auth = middleware.NewOAuthAuthMiddleware(unsealer, unavailableSessionStore{})
			case "service":
				source.err = errors.New("private-diagnostic")
			}
			handler := actor.GetSavedHandler{Pages: saves.PageService{Access: source, Tokens: saves.PageTokens{17}}, Hydrator: actor.SavedHydrator{ReadState: source.SavesReadState}}
			if tc.name == "default off" {
				handler = (&application{cfg: &config.Config{}, authMiddleware: auth}).savedHandler()
			}
			registerSavedRoute(router, auth, handler)
			if tc.name == "limited" {
				router.Get("/unrelated", http.NotFound)
				for range globalRateLimit {
					serveAccessLogRequest(router, "/unrelated")
				}
			}
			req := httptest.NewRequest(tc.method, path+tc.query, nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, []string{"private, no-store"}, rec.Result().Header.Values("Cache-Control"))
			requireOneAccessLine(t, access, path, strconv.Itoa(tc.status))
			for _, buf := range []*bytes.Buffer{access, &logs} {
				assertLogOmits(t, buf, "private-", did, otherDID, "unknown session", "oauth session not found", "session store unavailable")
			}
			if tc.name == "default off" {
				var body map[string]string
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				require.Equal(t, "ConsentRequired", body["error"])
			}
		})
	}
}
