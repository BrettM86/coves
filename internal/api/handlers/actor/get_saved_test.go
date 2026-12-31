package actor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"

	"Coves/internal/api/middleware"
	"Coves/internal/atproto/oauth"
	"Coves/internal/core/comments"
	"Coves/internal/core/saves"
)

type savedAccess struct {
	grant    saves.GrantWork
	err      error
	progress saves.Progress
}

func (a *savedAccess) SavesReadGrant(_ context.Context, did syntax.DID, session string) (saves.GrantWork, error) {
	if did != likesViewerDID || session != "browser" {
		return saves.GrantWork{}, oauth.ErrSavesNotAuthorized
	}
	return a.grant, a.err
}

func (a *savedAccess) SavesReadState(context.Context, saves.GrantWork) (bool, saves.Progress, error) {
	return true, a.progress, nil
}

func savedQuery(t *testing.T) (GetSavedHandler, *savedAccess) {
	t.Helper()
	f := newSavedFixture(t)
	f.work.GrantSessionID = "private-grant"
	a := &savedAccess{grant: f.work, progress: saves.Progress{Authorized: true, Backfilled: true, Applied: true, Verification: 7}}
	f.ReadState = a.SavesReadState
	pages := saves.PageService{Tokens: f.Tokens, Access: a}
	pages.Groups = func(_ context.Context, w saves.GrantWork, _ string, _ int, pos saves.Position) ([]saves.Group, saves.Position, error) {
		require.Equal(t, f.work, w)
		if pos.Key == "3l2rf77f6ww22" {
			return nil, saves.Position{}, nil
		}
		var groups []saves.Group
		for _, item := range f.page.Items {
			groups = append(groups, saves.Group{Subject: item.Subject, SavedAt: item.SavedAt, Identities: []saves.Identity{{Key: "private-key", CID: "private-cid"}}})
		}
		return groups, saves.Position{SavedAt: f.page.Items[2].SavedAt, Key: "3l2rf77f6ww22"}, nil
	}
	return GetSavedHandler{Pages: pages, Hydrator: f.SavedHydrator}, a
}

func serveSaved(h GetSavedHandler, session, query string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getSaved?"+query, nil)
	ctx := middleware.SetTestUserDID(r.Context(), likesViewerDID)
	if session != "" {
		ctx = middleware.SetTestOAuthSession(ctx, &indigooauth.ClientSessionData{AccountDID: likesViewerDID, SessionID: session})
	}
	rec := httptest.NewRecorder()
	h.HandleGetSaved(rec, r.WithContext(ctx))
	return rec
}

func requireSavedError(t *testing.T, rec *httptest.ResponseRecorder, code string) {
	t.Helper()
	if code == "TemporarilyUnavailable" {
		require.Equal(t, 503, rec.Code)
	} else {
		require.Equal(t, 4, rec.Code/100)
	}
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, code, body["error"])
	delete(body, "error")
	delete(body, "message")
	require.Empty(t, body)
	for _, secret := range []string{"private-", savedReply, likesViewerDID, "edited reply"} {
		require.NotContains(t, rec.Body.String(), secret)
	}
}

func TestGetSavedQuery(t *testing.T) {
	for _, query := range []string{"actor=did:plc:liker", "actor=", "filter=likes", "filter=", "limit=abc", "limit=0", "limit=101", "limit=", "limit=%zz"} {
		t.Run(query, func(t *testing.T) {
			h, _ := savedQuery(t)
			requireSavedError(t, serveSaved(h, "browser", query), "InvalidRequest")
		})
	}
	for _, tc := range []struct {
		query, filter string
		limit         int
	}{
		{"", "all", 50}, {"filter=all&limit=27", "all", 27}, {"filter=posts&limit=1", "posts", 1}, {"filter=comments&limit=100", "comments", 100},
	} {
		t.Run("ready/"+tc.filter+"/"+tc.query, func(t *testing.T) {
			h, _ := savedQuery(t)
			h.Pages.Groups = func(_ context.Context, _ saves.GrantWork, filter string, limit int, _ saves.Position) ([]saves.Group, saves.Position, error) {
				require.Equal(t, tc.filter, filter)
				require.Equal(t, tc.limit, limit)
				return nil, saves.Position{}, nil
			}
			rec := serveSaved(h, "browser", tc.query)
			require.Equal(t, 200, rec.Code)
			require.JSONEq(t, `{"items":[],"syncState":"ready"}`, rec.Body.String())
		})
	}
}

func TestGetSavedPage(t *testing.T) {
	h, a := savedQuery(t)
	a.progress = saves.Progress{Authorized: true, PreviouslyComplete: true, Verification: 7}
	rec := serveSaved(h, "browser", "")
	require.Equal(t, 200, rec.Code)
	var page savedWirePage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Len(t, page.Items, 3)
	require.Equal(t, "delayed", page.SyncState)
	require.Equal(t, "provider-unavailable", page.Reason)
	require.True(t, page.Retryable)
	require.NotEmpty(t, page.Cursor)
	for i, subject := range []string{savedReply, savedLegacy, likesPostURI} {
		require.Equal(t, subject, page.Items[i].Subject)
		require.NotEmpty(t, page.Items[i].SaveVersion)
	}
	require.Equal(t, "2026-01-02T03:04:05Z", page.Items[0].SavedAt)
	require.Equal(t, "social.coves.actor.getSaved#savedComment", page.Items[0].View.Type)
	require.Equal(t, savedReply, page.Items[0].View.Comment.URI)
	require.Equal(t, savedRoot, page.Items[0].View.Root.URI)
	require.Equal(t, "social.coves.actor.getSaved#savedPost", page.Items[2].View.Type)
	require.Equal(t, likesPostURI, page.Items[2].View.Post.URI)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fields))
	require.Len(t, fields, 5)
	var items []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(fields["items"], &items))
	require.JSONEq(t, `{"$type":"social.coves.actor.getSaved#unavailableItem"}`, string(items[1]["view"]))
	require.NotContains(t, rec.Body.String(), "private-")
	a.progress = saves.Progress{Authorized: true, Applied: true, Backfilled: true, Verification: 7}
	next := serveSaved(h, "browser", "cursor="+page.Cursor)
	require.Equal(t, 200, next.Code)
	require.JSONEq(t, `{"items":[],"syncState":"ready"}`, next.Body.String())
}

func TestGetSavedInvalidRecords(t *testing.T) {
	t.Run("no valid records", func(t *testing.T) {
		h, a := savedQuery(t)
		a.progress.Rejected = 2
		h.Pages.Groups = func(context.Context, saves.GrantWork, string, int, saves.Position) ([]saves.Group, saves.Position, error) {
			return nil, saves.Position{}, nil
		}
		rec := serveSaved(h, "browser", "")
		require.Equal(t, 200, rec.Code)
		require.JSONEq(t, `{"items":[],"syncState":"ready","reason":"invalid-records"}`, rec.Body.String())
	})
	for _, tc := range []struct {
		name              string
		delayed, rejected bool
	}{
		{"valid items", false, true},
		{"warning arrives during hydration", false, false},
		{"lag ends with warning during hydration", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, a := savedQuery(t)
			a.progress.Delayed = tc.delayed
			if tc.rejected {
				a.progress.Rejected = 1
			}
			h.Hydrator.Identities = func(context.Context, saves.GrantWork, []string) (map[string][]saves.Identity, error) {
				a.progress.Delayed = false
				a.progress.Rejected = 1
				return nil, nil
			}
			rec := serveSaved(h, "browser", "")
			require.Equal(t, 200, rec.Code)
			var page savedWirePage
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
			require.Len(t, page.Items, 3)
			require.Equal(t, savedReply, page.Items[0].View.Comment.URI)
			viewer := page.Items[0].View.Root.Viewer
			if tc.delayed {
				require.Equal(t, "delayed", page.SyncState)
				require.Equal(t, "provider-unavailable", page.Reason)
				require.True(t, page.Retryable)
				require.NotContains(t, viewer, "saved")
				return
			}
			require.Equal(t, "ready", page.SyncState)
			require.Equal(t, "invalid-records", page.Reason)
			require.False(t, page.Retryable)
			require.Equal(t, false, viewer["saved"])
		})
	}
}

func TestGetSavedImport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failed bool
		want   string
	}{
		{"initial", false, `{"items":[],"syncState":"syncing"}`},
		{"failed", true, `{"items":[],"syncState":"failed","reason":"provider-unavailable","retryable":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, a := savedQuery(t)
			a.progress = saves.Progress{Authorized: true, Failed: tc.failed}
			rec := serveSaved(h, "browser", "")
			require.Equal(t, 200, rec.Code)
			require.JSONEq(t, tc.want, rec.Body.String())
		})
	}
}

func TestGetSavedErrors(t *testing.T) {
	t.Run("DID without session", func(t *testing.T) {
		h, _ := savedQuery(t)
		require.Equal(t, 401, serveSaved(h, "", "").Code)
	})
	t.Run("same DID without permission", func(t *testing.T) {
		h, _ := savedQuery(t)
		requireSavedError(t, serveSaved(h, "mobile", ""), "ConsentRequired")
	})
	t.Run("cursor", func(t *testing.T) {
		h, _ := savedQuery(t)
		requireSavedError(t, serveSaved(h, "browser", "cursor=private-invalid"), "InvalidCursor")
	})
	for _, tc := range []struct {
		err  error
		code string
	}{
		{oauth.ErrSavesReconnect, "ConsentRequired"}, {saves.ErrSpacesUnsupported, "UnsupportedProvider"}, {errors.New("database"), "TemporarilyUnavailable"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			h, a := savedQuery(t)
			a.err = errors.Join(tc.err, errors.New("private-diagnostic"))
			requireSavedError(t, serveSaved(h, "browser", ""), tc.code)
		})
	}
}

func TestGetSavedHydrationFence(t *testing.T) {
	for _, tc := range []struct {
		name          string
		grantErr      error
		replace, fail bool
		code          string
	}{
		{"withdrawn", oauth.ErrSavesNotAuthorized, false, false, "ConsentRequired"},
		{"replacement", nil, true, false, "TemporarilyUnavailable"},
		{"lookup failure", nil, false, true, "TemporarilyUnavailable"},
		{"reconnect on failure", oauth.ErrSavesReconnect, false, true, "ConsentRequired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, a := savedQuery(t)
			load := h.Hydrator.Comments
			h.Hydrator.Comments = func(ctx context.Context, uris []string, viewer string) (map[string]*comments.CommentView, map[string]bool, error) {
				a.err = tc.grantErr
				if tc.replace {
					a.grant.GrantSessionID = "replacement"
				}
				if tc.fail {
					return nil, nil, errors.New("private-lookup")
				}
				return load(ctx, uris, viewer)
			}
			requireSavedError(t, serveSaved(h, "browser", ""), tc.code)
		})
	}
}
