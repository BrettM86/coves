//go:build integration

package routes_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"Coves/internal/api/middleware"
	"Coves/internal/api/routes"
	"Coves/internal/core/moderation"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

// Search cursors carry the last row's identity, so their length grows with the
// DID inside it. These tests page through rows owned by a DID of the maximum
// length the handlers accept (2048 bytes, DID Core's ceiling) and require the
// cursor the repository mints to be accepted on the next page.

const maxSearchDIDLength = 2048

// longSearchDID returns a did:web of exactly maxSearchDIDLength bytes that
// starts with a unique label.
func longSearchDID(t *testing.T, prefix string) string {
	t.Helper()
	did := "did:web:" + testkit.UniqueIDWithPrefix(t, prefix) + "."
	did += strings.Repeat("d", maxSearchDIDLength-len(did))
	require.Len(t, did, maxSearchDIDLength)
	return did
}

// searchCursor reads a 200 response's cursor; it fails the test when absent.
func searchCursor(t *testing.T, body map[string]any) string {
	t.Helper()
	cursor, ok := body["cursor"].(string)
	require.Truef(t, ok, "the first page must carry a cursor, got %#v", body["cursor"])
	return cursor
}

// A comment by a commenter with a 2048-byte DID and a 512-byte record key has
// the longest comment URI the index can hold; the cursor minted after it must
// page on.
func TestCommentSearchRoute_LongestCommenterDIDCursorPagesOn(t *testing.T) {
	f := newContentLabelRouteFixture(t)

	commenterDID := longSearchDID(t, "cslongdid")
	fixtures.User(t, f.db, testkit.UniqueIDWithPrefix(t, "cslongdid")+".test", commenterDID)
	rootURI := f.insertPost("root post for the long commenter DID")

	// Two comments, newest first under sort=new, each with a 512-byte rkey.
	insert := func(rkeyLast, content, createdAt string) string {
		t.Helper()
		rkey := strings.Repeat("r", 511) + rkeyLast
		uri := "at://" + commenterDID + "/" + moderation.CommentCollection + "/" + rkey
		_, err := f.db.ExecContext(t.Context(), `
			INSERT INTO comments (uri, cid, rkey, commenter_did, root_uri, root_cid, parent_uri, parent_cid, content, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $5, $6, $7, $8)
		`, uri, "bafyreilongdidcomment"+rkeyLast, rkey, commenterDID, rootURI, f.postCID, content, createdAt)
		require.NoError(t, err)
		return uri
	}
	newer := insert("b", "a quokka with a very long commenter DID", "2026-03-02T00:00:00Z")
	older := insert("a", "another quokka with a very long commenter DID", "2026-03-01T00:00:00Z")

	mux := chi.NewRouter()
	mountCommentSearch(f, mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	search := func(values url.Values) subjectStateHTTPResponse {
		t.Helper()
		return moderationAcceptanceRequest(t, server.Client(), http.MethodGet,
			server.URL+"/xrpc/social.coves.feed.searchComments?"+values.Encode(), "", nil)
	}

	first := moderationAcceptanceBody(t, search(url.Values{"q": {"quokka"}, "sort": {"new"}, "limit": {"1"}}))
	firstComments, _ := commentSearchResults(t, first)
	require.Equal(t, []string{newer}, firstComments)
	cursor := searchCursor(t, first)
	require.Greater(t, len(cursor), 3000, "precondition: the cursor carries the long comment URI")

	second := moderationAcceptanceBody(t, search(url.Values{"q": {"quokka"}, "sort": {"new"}, "limit": {"1"}, "cursor": {cursor}}))
	secondComments, _ := commentSearchResults(t, second)
	require.Equal(t, []string{older}, secondComments, "the minted cursor must page to the next comment")
}

// An indexed account with a 2048-byte DID and a 253-byte handle (the atproto
// maximum) is the longest people-search cursor; it must page on.
func TestActorSearchRoute_LongestDIDAndHandleCursorPagesOn(t *testing.T) {
	db := testkit.DB(t)

	// Both handles share a unique 62-byte prefix in their first label, so the
	// query matches exactly these two accounts in the same tier.
	firstLabelPrefix := testkit.UniqueIDWithPrefix(t, "aslong")
	firstLabelPrefix += strings.Repeat("x", 62-len(firstLabelPrefix))
	rest := "." + strings.Repeat("a", 63) + "." + strings.Repeat("a", 63) + "." + strings.Repeat("b", 61)
	handles := []string{firstLabelPrefix + "a" + rest, firstLabelPrefix + "b" + rest}
	for _, handle := range handles {
		require.Len(t, handle, 253)
		fixtures.User(t, db, handle, longSearchDID(t, "aslongdid"))
	}

	mux := chi.NewRouter()
	routes.RegisterActorSearchRoutes(mux,
		users.NewActorSearchService(postgres.NewUserSearchRepository(db, "actor-search-long-did-cursor-secret",
			postgres.WithAccountRestrictionAuthority(fixtures.InstanceDID()))),
		middleware.NewOAuthAuthMiddleware(nil, nil))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	search := func(values url.Values) map[string]any {
		t.Helper()
		return moderationAcceptanceBody(t, moderationAcceptanceRequest(t, server.Client(), http.MethodGet,
			server.URL+"/xrpc/social.coves.actor.searchActors?"+values.Encode(), "", nil))
	}
	pageHandles := func(body map[string]any) []string {
		t.Helper()
		var page []string
		for _, entry := range moderationAcceptanceArray(t, body["actors"]) {
			handle, ok := moderationAcceptanceObject(t, entry)["handle"].(string)
			require.True(t, ok, "every actor carries a handle")
			page = append(page, handle)
		}
		return page
	}

	first := search(url.Values{"q": {firstLabelPrefix}, "limit": {"1"}})
	firstPage := pageHandles(first)
	require.Len(t, firstPage, 1)
	cursor := searchCursor(t, first)
	require.Greater(t, len(cursor), 3000, "precondition: the cursor carries the long handle and DID")

	second := search(url.Values{"q": {firstLabelPrefix}, "limit": {"1"}, "cursor": {cursor}})
	secondPage := pageHandles(second)
	require.Len(t, secondPage, 1, "the minted cursor must page to the next account")
	require.ElementsMatch(t, handles, append(firstPage, secondPage...))
}
