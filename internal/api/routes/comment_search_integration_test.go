//go:build integration

package routes_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"Coves/internal/api/routes"
	"Coves/internal/core/comments"
	"Coves/internal/core/communities"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures/commentfeedfixture"
	"Coves/tests/testkit"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

// commentSearchInstanceDomain is the instance host the comment search
// resolver is configured with; the content label fixture's community handles
// end in it, so !name@coves.social is this instance's scoped form.
const commentSearchInstanceDomain = "coves.social"

// mountCommentSearch registers social.coves.feed.searchComments on mux as
// production wires it: the real comment service with the real comment search
// repository and a real community service as the community resolver.
func mountCommentSearch(f contentLabelRouteFixture, mux chi.Router, opts ...routes.ViewerModerationRouteOption) {
	restriction := postgres.WithAccountRestrictionAuthority(f.instanceDID)
	communityRepo := postgres.NewCommunityRepository(f.db, credentialciphertest.Fixed(), restriction)
	resolver := communities.NewCommunityServiceWithPDSFactory(
		communityRepo, "", f.instanceDID, commentSearchInstanceDomain, nil, nil, nil, nil,
		communities.PrivateHostOptions(true)...,
	)
	commentService := comments.NewCommentService(postgres.NewCommentRepository(f.db, restriction), postgres.NewUserRepository(f.db),
		postgres.NewPostRepository(f.db, restriction), communityRepo, nil, nil, nil,
		comments.WithInstanceDID(f.instanceDID),
		comments.WithBlockChecker(postgres.NewUserBlockRepository(f.db)),
		comments.WithFeedRegistry(commentfeedfixture.Registry(f.db)),
		comments.WithCommentSearch(
			postgres.NewCommentSearchRepository(f.db, "comment-search-route-cursor-secret", restriction),
			resolver,
		))
	routes.RegisterCommentSearchRoute(mux, commentService, nil, nil, f.optionalAuth, f.authority, f.instanceDID, opts...)
}

// commentSearchResults reads the comment and root post URIs of every result.
func commentSearchResults(t *testing.T, body map[string]any) (commentURIs, postURIs []string) {
	t.Helper()
	for _, entry := range moderationAcceptanceArray(t, body["comments"]) {
		result := moderationAcceptanceObject(t, entry)
		commentURI, ok := moderationAcceptanceObject(t, result["comment"])["uri"].(string)
		require.True(t, ok, "every result carries the comment's uri")
		postURI, ok := moderationAcceptanceObject(t, result["post"])["uri"].(string)
		require.True(t, ok, "every result carries the root post's uri")
		commentURIs = append(commentURIs, commentURI)
		postURIs = append(postURIs, postURI)
	}
	return commentURIs, postURIs
}

// The community parameter is resolved by the real community service: an
// identifier naming no community is 404 CommunityNotFound, and a resolvable
// handle scopes results to comments whose root post is in that community.
func TestCommentSearchRouteResolvesCommunity(t *testing.T) {
	f := newContentLabelRouteFixture(t)
	ctx := t.Context()

	const otherCommunityDID = "did:plc:oooooooooooooooooooooooo"
	otherName := testkit.UniqueIDWithPrefix(t, "othersearch")
	_, err := f.db.ExecContext(ctx, `
		INSERT INTO communities (did, name, owner_did, created_by_did, hosted_by_did, handle, created_at)
		VALUES ($1, $2, $1, $1, $3, $4, NOW())
	`, otherCommunityDID, otherName, f.instanceDID, otherName+"."+commentSearchInstanceDomain)
	require.NoError(t, err)
	var communityHandle string
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT handle FROM communities WHERE did = $1`, f.communityDID).Scan(&communityHandle))

	inPost := f.insertPost("post in the searched community")
	otherPost := f.insertPostIn(otherCommunityDID, f.authorDID, "post in another community")
	inComment := moderationAcceptanceInsertComment(t, f.db, f.authorDID, inPost, f.postCID, inPost, f.postCID,
		"bafyreicommentsearchincommunity", "a pangolin sighting in the searched community")
	otherComment := moderationAcceptanceInsertComment(t, f.db, f.authorDID, otherPost, f.postCID, otherPost, f.postCID,
		"bafyreicommentsearchothercommunity", "a pangolin sighting in another community")

	mux := chi.NewRouter()
	mountCommentSearch(f, mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	search := func(values url.Values) subjectStateHTTPResponse {
		t.Helper()
		return moderationAcceptanceRequest(t, server.Client(), http.MethodGet,
			server.URL+"/xrpc/social.coves.feed.searchComments?"+values.Encode(), "", nil)
	}

	for _, unknown := range []struct{ name, community string }{
		{name: "unknown DID", community: "did:plc:zzzzzzzzzzzzzzzzzzzzzzzz"},
		{name: "unknown handle", community: "nosuchcommunity." + commentSearchInstanceDomain},
		{name: "unknown scoped name on this instance", community: "!nosuchcommunity@" + commentSearchInstanceDomain},
	} {
		t.Run(unknown.name, func(t *testing.T) {
			requireXRPCError(t, search(url.Values{"q": {"pangolin"}, "community": {unknown.community}}),
				http.StatusNotFound, "CommunityNotFound")
		})
	}

	unscopedComments, _ := commentSearchResults(t, moderationAcceptanceBody(t, search(url.Values{"q": {"pangolin"}})))
	require.ElementsMatch(t, []string{inComment, otherComment}, unscopedComments,
		"precondition: without a community both matching comments are found")

	scopedComments, scopedPosts := commentSearchResults(t, moderationAcceptanceBody(t,
		search(url.Values{"q": {"pangolin"}, "community": {communityHandle}})))
	require.Equal(t, []string{inComment}, scopedComments,
		"a community given by handle keeps only comments whose root post is in that community")
	require.Equal(t, []string{inPost}, scopedPosts)
}
