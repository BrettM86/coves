package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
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

func bookmarkLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous); log.SetOutput(writer); log.SetFlags(flags) })
	return &logs
}

func TestCreateBookmarkEnabledWiring(t *testing.T) {
	a, handler := savesWiredHandler(t, config.SavesConfig{
		AuthorizationEnabled: true, ConsentVersion: "saves-consent-draft-1",
		CredentialKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	})
	a.oauthHandler = handler
	a.postRepo = postgres.NewPostRepository(a.db)
	create := a.createBookmarkHandler()
	service, ok := create.Service.(*saves.SaveService)
	require.True(t, ok, "route needs a shared SaveService for per-owner subject locking")
	require.NotNil(t, service)
	require.NotZero(t, service.Tokens)
	require.Equal(t, a.savedTokens(), service.Tokens)
	require.Same(t, handler, service.Provisioner.Access)
	require.NotNil(t, service.Provisioner.Discovery)
	require.Same(t, handler, service.Provisioner.Discovery("browser").Catalogue)
	require.NotNil(t, service.Provisioner.Visible)
	require.NotNil(t, service.Provisioner.Create)
	require.NotNil(t, service.Observe)
	require.NotNil(t, service.Create)
	require.NotNil(t, service.Verify)
	require.NotNil(t, service.Indexed)
	require.NotNil(t, service.KeyHistory)
	require.NotNil(t, service.SyncIssue)
	logs := bookmarkLogs(t)
	service.SyncIssue(t.Context(), saves.GrantWork{
		OwnerDID: "did:plc:privateowner", GrantSessionID: "private-grant",
		Origin: "https://private.example", Incarnation: "private-incarnation", Generation: 795317,
	})
	require.NotEmpty(t, logs.String(), "projection disagreement must signal sync trouble")
	assertLogOmits(t, logs, "privateowner", "private-grant", "private.example", "private-incarnation", "795317")
}

type bookmarkProvider struct {
	*oauth.OAuthHandler
	work saves.GrantWork
	send func(string, *http.Request) (*http.Response, error)
}

func (p bookmarkProvider) SavesReadGrant(context.Context, syntax.DID, string) (saves.GrantWork, error) {
	return p.work, nil
}

func (p bookmarkProvider) SavesReadState(context.Context, saves.GrantWork) (bool, saves.Progress, error) {
	return false, saves.Progress{}, nil
}

func (p bookmarkProvider) RecordSavesSpace(context.Context, saves.GrantWork, string) error {
	return nil
}

func (p bookmarkProvider) WithSavesBookmark(ctx context.Context, w saves.GrantWork, session string, op func(context.Context, string, oauth.SavesResourceRequest) error) error {
	return p.dispatch(ctx, w, session, "bookmark", op)
}

func (p bookmarkProvider) WithSavesDiscovery(ctx context.Context, w saves.GrantWork, session string, op func(context.Context, string, oauth.SavesResourceRequest) error) error {
	return p.dispatch(ctx, w, session, "discovery", op)
}

func (p bookmarkProvider) WithSavesProvision(ctx context.Context, w saves.GrantWork, session string, op func(context.Context, string, oauth.SavesResourceRequest) error) error {
	return p.dispatch(ctx, w, session, "provision", op)
}

func (p bookmarkProvider) dispatch(ctx context.Context, w saves.GrantWork, session, scope string, op func(context.Context, string, oauth.SavesResourceRequest) error) error {
	if w != p.work || session != "browser" {
		return oauth.ErrSavesNotAuthorized
	}
	return op(ctx, "https://provider.test", func(req *http.Request) (*http.Response, error) {
		return p.send(scope, req)
	})
}

func TestCreateBookmarkProviderOperations(t *testing.T) {
	const owner = "did:web:owner.test"
	const subject = "at://did:web:author.test/social.coves.community.postv2/one"
	const space = "at:space/did:web:owner.test/social.coves.feed.saves/self"
	for _, tc := range []struct{ firstSave, failedObservation bool }{
		{}, {failedObservation: true}, {firstSave: true},
	} {
		spaceExists := !tc.firstSave
		var calls []string
		var create oauth.BookmarkCreate
		provider := bookmarkProvider{work: saves.GrantWork{OwnerDID: owner, GrantSessionID: "grant"}}
		provider.send = func(scope string, req *http.Request) (*http.Response, error) {
			method := strings.TrimPrefix(req.URL.Path, "/xrpc/com.atproto.space.")
			calls = append(calls, scope+" "+req.Method+" "+method)
			var body string
			switch method {
			case "getSpace":
				if !spaceExists {
					return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"SpaceNotFound"}`))}, nil
				}
				body = `{"space":"` + space + `","policy":{"$type":"com.atproto.personalspace.policy"}}`
			case "createSpace":
				spaceExists = true
				body = `{"space":"` + space + `"}`
			case "listRecords":
				if tc.failedObservation {
					return nil, context.DeadlineExceeded
				}
				body = `{"records":[]}`
			case "createRecord":
				require.NoError(t, json.NewDecoder(req.Body).Decode(&create))
				require.NotEmpty(t, create.Key)
				require.Equal(t, subject, create.Record["subject"])
				return nil, context.DeadlineExceeded
			case "getRecord":
				q := req.URL.Query()
				require.Equal(t, create.Key, q.Get("rkey"))
				require.Equal(t, owner, q.Get("repo"))
				require.Equal(t, space, q.Get("space"))
				require.Equal(t, saves.BookmarkCollection, q.Get("collection"))
				return nil, context.DeadlineExceeded
			default:
				t.Fatalf("unexpected operation: %s", method)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		a := &application{postRepo: postgres.NewPostRepository(nil)}
		service := a.newSaveService(saves.PageTokens{1}, provider)
		service.Provisioner.Visible = func(context.Context, string, string) (bool, error) { return true, nil }
		_, err := service.Save(t.Context(), owner, "browser", subject)
		want := []string{"discovery GET getSpace"}
		if tc.firstSave {
			want = append(want, "provision POST createSpace", "discovery GET getSpace")
		}
		want = append(want, "bookmark GET listRecords")
		if tc.failedObservation {
			require.ErrorIs(t, err, saves.ErrScopeRetry)
		} else {
			require.ErrorIs(t, err, saves.ErrOutcomeUnknown)
			want = append(want, "bookmark POST createRecord", "bookmark GET getRecord")
		}
		require.Equal(t, want, calls)
	}
}

type bookmarkDispatch struct {
	requests [][3]string
	removals [][4]string
	err      error
}

func (d *bookmarkDispatch) Save(_ context.Context, did syntax.DID, session, subject string) (saves.PageItem, error) {
	d.requests = append(d.requests, [3]string{did.String(), session, subject})
	// Even if a late result accompanies a grant error, it must never escape.
	item := saves.PageItem{Subject: subject, SaveVersion: "private-version"}
	if d.err != nil {
		return item, fmt.Errorf("private-diagnostic: %w", d.err)
	}
	return item, nil
}

type lostBookmarkReply struct {
	http.ResponseWriter
	attempted bool
}

func (w *lostBookmarkReply) Write([]byte) (int, error) {
	w.attempted = true
	return 0, errors.New("private-write-failure")
}

func TestCreateBookmarkPrivateRoute(t *testing.T) {
	const path = "/xrpc/social.coves.feed.bookmark.create"
	const owner = "did:plc:privateowner"
	const subject = "at://did:plc:privateauthor/social.coves.community.postv2/3l2rf77f6ww24"
	const valid = `{"subject":"` + subject + `"}`
	const bearer = "private-token"
	auth := middleware.NewOAuthAuthMiddleware(wiringSessionUnsealer{
		bearer:             {DID: owner, SessionID: "private-browser"},
		"private-switched": {DID: owner, SessionID: "other"},
	}, &wiringOAuthStore{sessions: map[string]*indigooauth.ClientSessionData{
		owner + ":private-browser": {AccountDID: owner, SessionID: "private-browser"},
		owner + ":other":           {AccountDID: "did:plc:privatepeer", SessionID: "other"},
	}})
	for _, tc := range []struct {
		name, body, query string
		status            int
		code              string
		dispatch          bool
		err               error
	}{
		{"confirmed", valid, "", 200, "", true, nil},
		{"lost reply after redemption", valid, "", 200, "", true, nil},
		{"lost error reply", valid, "", 503, "", true, saves.ErrOutcomeUnknown},
		{"anonymous", valid, "", 401, "AuthenticationRequired", false, nil},
		{"switched", valid, "", 401, "AuthenticationRequired", false, nil},
		{"unknown token", valid, "", 401, "AuthenticationRequired", false, nil},
		{"method", valid, "", 405, "", false, nil},
		{"limited", valid, "", 429, "", false, nil},
		{"default off", valid, "", 403, "ConsentRequired", false, nil},
		{"malformed", `{"subject":`, "", 400, "InvalidRequest", false, nil},
		{"missing", `{}`, "", 400, "InvalidRequest", false, nil},
		{"wrong type", `{"subject":42}`, "", 400, "InvalidRequest", false, nil},
		{"trailing", valid + `{}`, "", 400, "InvalidRequest", false, nil},
		{"duplicate", `{"subject":"other",` + valid[1:], "", 400, "InvalidRequest", false, nil},
		{"wrong case", `{"Subject":"` + subject + `"}`, "", 400, "InvalidRequest", false, nil},
		{"owner", `{"owner":"did:plc:privatepeer",` + valid[1:], "", 400, "InvalidRequest", false, nil},
		{"space", `{"space":"private-space",` + valid[1:], "", 400, "InvalidRequest", false, nil},
		{"query override", valid, "?owner=private-peer", 400, "InvalidRequest", false, nil},
		{"obsolete input", `{"requestId":"private-id",` + valid[1:], "", 400, "InvalidRequest", false, nil},
		{"withdrawn", valid, "", 403, "ConsentRequired", true, oauth.ErrSavesNotAuthorized},
		{"reconnect", valid, "", 403, "ConsentRequired", true, oauth.ErrSavesReconnect},
		{"unsupported", valid, "", 400, "UnsupportedProvider", true, saves.ErrSpacesUnsupported},
		{"hidden", valid, "", 400, "InvalidSubject", true, saves.ErrInvalidSubject},
		{"replacement", valid, "", 503, "TemporarilyUnavailable", true, saves.ErrGrantReplaced},
		{"unavailable", valid, "", 503, "TemporarilyUnavailable", true, errors.New("private-error")},
		{"ambiguous", valid, "", 503, "OutcomeUnknown", true, saves.ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := bookmarkLogs(t)
			router, access := newAccessLogCapturedRouter(t)
			d := &bookmarkDispatch{err: tc.err}
			create := feed.CreateBookmarkHandler{Service: d}
			if tc.name == "default off" {
				create = (&application{cfg: &config.Config{}}).createBookmarkHandler()
				require.Nil(t, create.Service, "no provisioning or write path without consent support")
			}
			registerCreateBookmarkRoute(router, auth, create)
			method, token := "POST", bearer
			switch tc.name {
			case "anonymous":
				token = ""
			case "switched":
				token = "private-switched"
			case "unknown token":
				token = "private-unknown"
			case "method":
				method = "GET"
			case "limited":
				router.Get("/unrelated", http.NotFound)
				for range globalRateLimit {
					serveAccessLogRequest(router, "/unrelated")
				}
			}
			req := httptest.NewRequest(method, path+tc.query, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			if tc.name == "lost reply after redemption" || tc.name == "lost error reply" {
				// The client submits only the redeemed subject under the original session.
				req.Header.Del("Authorization")
				req.AddCookie(&http.Cookie{Name: "coves_session", Value: bearer})
				writer := &lostBookmarkReply{ResponseWriter: rec}
				router.ServeHTTP(writer, req)
				require.True(t, writer.attempted)
			} else {
				router.ServeHTTP(rec, req)
			}
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, []string{"private, no-store"}, rec.Result().Header.Values("Cache-Control"))
			if tc.dispatch {
				require.Equal(t, [][3]string{{owner, "private-browser", subject}}, d.requests)
			} else {
				require.Empty(t, d.requests)
			}
			for _, buf := range []*bytes.Buffer{logs, access} {
				assertLogOmits(t, buf, "private-", owner, "privateauthor", "privatepeer", "unknown session")
			}
			if tc.name == "confirmed" {
				require.JSONEq(t, `{"subject":"`+subject+`","saveVersion":"private-version"}`, rec.Body.String())
			} else if tc.code != "" {
				var body map[string]string
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				require.Equal(t, tc.code, body["error"])
				delete(body, "error")
				delete(body, "message")
				require.Empty(t, body)
				assertLogOmits(t, rec.Body, "private-", owner, "privateauthor", "privatepeer")
			}
		})
	}
}
