package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"

	"Coves/internal/api/handlers/feed"
	"Coves/internal/api/middleware"
	"Coves/internal/atproto/oauth"
	"Coves/internal/config"
	"Coves/internal/core/saves"
	"Coves/internal/db/postgres"
)

const deleteBookmarkPath = "/xrpc/social.coves.feed.bookmark.delete"

func bookmarkRouteAuth() *middleware.OAuthAuthMiddleware {
	return middleware.NewOAuthAuthMiddleware(wiringSessionUnsealer{
		"private-token":  {DID: "did:web:owner.test", SessionID: "browser"},
		"private-switch": {DID: "did:web:owner.test", SessionID: "other"},
	}, &wiringOAuthStore{sessions: map[string]*indigooauth.ClientSessionData{
		"did:web:owner.test:browser": {AccountDID: "did:web:owner.test", SessionID: "browser"},
		"did:web:owner.test:other":   {AccountDID: "did:web:peer.test", SessionID: "other"},
	}})
}

func TestDeleteBookmarkSharedService(t *testing.T) {
	const subject = "at://did:web:author.test/social.coves.community.postv2/one"
	const space = "at:space/did:web:owner.test/social.coves.feed.saves/self"
	const key = "3l2rf77f6ww22"
	provider := bookmarkProvider{work: saves.GrantWork{OwnerDID: "did:web:owner.test", GrantSessionID: "grant"}}
	var removed, checked []string
	provider.send = func(scope string, req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/xrpc/com.atproto.space.getSpace":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"space":"` + space + `","policy":{"$type":"com.atproto.personalspace.policy"}}`))}, nil
		case "/xrpc/com.atproto.space.deleteRecord":
			require.Equal(t, "bookmark", scope)
			require.Equal(t, "POST", req.Method)
			var deletion oauth.BookmarkDelete
			require.NoError(t, json.NewDecoder(req.Body).Decode(&deletion))
			require.Equal(t, space, deletion.Space)
			require.Equal(t, "did:web:owner.test", deletion.Repo)
			removed = append(removed, deletion.Key)
			return nil, context.DeadlineExceeded
		case "/xrpc/com.atproto.space.getRecord":
			require.Equal(t, "bookmark", scope)
			require.Equal(t, "GET", req.Method)
			require.Equal(t, space, req.URL.Query().Get("space"))
			checked = append(checked, req.URL.Query().Get("rkey"))
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"RecordNotFound"}`))}, nil
		default:
			t.Fatalf("unexpected operation: %s", req.URL.Path)
			return nil, nil
		}
	}
	a := &application{postRepo: postgres.NewPostRepository(nil)}
	service := a.newSaveService(saves.PageTokens{1}, provider)
	visible := true
	service.Provisioner.Visible = func(context.Context, string, string) (bool, error) { return visible, nil }
	service.Observe = func(context.Context, saves.GrantWork, string, string) (saves.Group, error) {
		return saves.Group{Identities: []saves.Identity{{Key: key, CID: "private-cid"}}}, nil
	}
	service.KeyHistory = func(context.Context, saves.GrantWork, []saves.Identity) (map[string]bool, error) { return nil, nil }
	service.Indexed = func(context.Context, saves.GrantWork, []string) (map[string][]saves.Identity, error) { return nil, nil }
	router, _ := newAccessLogCapturedRouter(t)
	registerCreateBookmarkRoute(router, bookmarkRouteAuth(), feed.CreateBookmarkHandler{Service: service})
	post := func(path, body string) string {
		t.Helper()
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer private-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		require.Equal(t, []string{"private, no-store"}, rec.Result().Header.Values("Cache-Control"))
		return rec.Body.String()
	}
	confirmed := post("/xrpc/social.coves.feed.bookmark.create", `{"subject":"`+subject+`"}`)
	visible = false
	require.JSONEq(t, confirmed, post(deleteBookmarkPath, confirmed))
	require.Equal(t, []string{key}, removed)
	require.Equal(t, []string{key}, checked)
}

func (d *bookmarkDispatch) Unsave(_ context.Context, owner syntax.DID, session, subject, version string) (saves.PageItem, error) {
	d.removals = append(d.removals, [4]string{owner.String(), session, subject, version})
	item := saves.PageItem{Subject: subject, SaveVersion: version}
	if d.err != nil {
		return item, fmt.Errorf("private-key: %w", d.err)
	}
	return item, nil
}

func TestDeleteBookmarkPrivateRoute(t *testing.T) {
	const subject = "at://did:web:author.test/social.coves.community.post/legacy"
	const prefix = `{"subject":"` + subject + `","saveVersion":`
	const valid = prefix + `"private-version"}`
	maximum := strings.Repeat("v", 4096)
	for _, tc := range []struct {
		name, body              string
		status                  int
		code, dispatchedVersion string
		err                     error
	}{
		{"legacy", valid, 200, "", "private-version", nil},
		{"maximum", prefix + `"` + maximum + `"}`, 200, "", maximum, nil},
		{"oversize", prefix + `"` + maximum + `v"}`, 400, "InvalidRequest", "", nil},
		{"missing subject", `{"saveVersion":"private-version"}`, 400, "InvalidRequest", "", nil},
		{"missing version", `{"subject":"` + subject + `"}`, 400, "InvalidRequest", "", nil},
		{"empty", prefix + `""}`, 400, "InvalidRequest", "", nil},
		{"wrong type", prefix + `42}`, 400, "InvalidRequest", "", nil},
		{"duplicate", `{"saveVersion":"other",` + valid[1:], 400, "InvalidRequest", "", nil},
		{"case", strings.Replace(valid, "saveVersion", "SaveVersion", 1), 400, "InvalidRequest", "", nil},
		{"trailing", valid + `{}`, 400, "InvalidRequest", "", nil},
		{"owner", `{"owner":"did:web:peer.test",` + valid[1:], 400, "InvalidRequest", "", nil},
		{"key", `{"rkey":"private-key",` + valid[1:], 400, "InvalidRequest", "", nil},
		{"query", valid, 400, "InvalidRequest", "", nil},
		{"media type", valid, 400, "InvalidRequest", "", nil},
		{"anonymous", valid, 401, "AuthenticationRequired", "", nil},
		{"switched", valid, 401, "AuthenticationRequired", "", nil},
		{"method", valid, 405, "", "", nil},
		{"limited", valid, 429, "", "", nil},
		{"disabled", valid, 403, "ConsentRequired", "", nil},
		{"withdrawn", valid, 403, "ConsentRequired", "private-version", oauth.ErrSavesNotAuthorized},
		{"unsupported", valid, 400, "UnsupportedProvider", "private-version", saves.ErrSpacesUnsupported},
		{"invalid", valid, 400, "InvalidSubject", "private-version", saves.ErrInvalidSubject},
		{"foreign or forged", valid, 409, "StaleVersion", "private-version", saves.ErrStaleVersion},
		{"uncertain", valid, 503, "OutcomeUnknown", "private-version", saves.ErrOutcomeUnknown},
		{"rejected", valid, 503, "TemporarilyUnavailable", "private-version", saves.ErrScopeRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := bookmarkLogs(t)
			router, access := newAccessLogCapturedRouter(t)
			d := &bookmarkDispatch{err: tc.err}
			handler := feed.CreateBookmarkHandler{Service: d}
			if tc.name == "disabled" {
				handler = (&application{cfg: &config.Config{}}).createBookmarkHandler()
			}
			registerCreateBookmarkRoute(router, bookmarkRouteAuth(), handler)
			req := httptest.NewRequest("POST", deleteBookmarkPath, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer private-token")
			switch tc.name {
			case "media type":
				req.Header.Set("Content-Type", "text/plain")
			case "query":
				req.URL.RawQuery = "rkey=private-key"
				req.RequestURI = req.URL.RequestURI()
			case "anonymous":
				req.Header.Del("Authorization")
			case "switched":
				req.Header.Set("Authorization", "Bearer private-switch")
			case "method":
				req.Method = "GET"
			case "limited":
				router.Get("/unrelated", http.NotFound)
				for range globalRateLimit {
					serveAccessLogRequest(router, "/unrelated")
				}
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, []string{"private, no-store"}, rec.Result().Header.Values("Cache-Control"))
			require.Empty(t, d.requests, "Unsave must not create a bookmark")
			if tc.dispatchedVersion == "" {
				require.Empty(t, d.removals)
			} else {
				require.Equal(t, [][4]string{{"did:web:owner.test", "browser", subject, tc.dispatchedVersion}}, d.removals)
			}
			assertLogOmits(t, logs, "private-", "owner.test", "author.test", "peer.test")
			assertLogOmits(t, access, "private-", "owner.test", "author.test", "peer.test")
			if tc.status == 200 {
				require.JSONEq(t, tc.body, rec.Body.String())
				return
			}
			assertLogOmits(t, rec.Body, "private-", "owner.test", "author.test", "peer.test")
			if tc.code != "" {
				var body map[string]string
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				require.Equal(t, tc.code, body["error"])
				delete(body, "error")
				delete(body, "message")
				require.Empty(t, body)
			}
		})
	}
}
