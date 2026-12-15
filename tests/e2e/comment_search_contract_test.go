//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

const commentSearchEndpoint = "social.coves.feed.searchComments"

// commentSearchPage is the slice of social.coves.feed.searchComments the
// contract observes: each result's comment and its hydrated root post.
type commentSearchPage struct {
	Comments []struct {
		Comment struct {
			URI string `json:"uri"`
		} `json:"comment"`
		Post postView `json:"post"`
	} `json:"comments"`
	Cursor *string `json:"cursor"`
}

// TestCommentSearchContract: two commenters write comments sharing a unique
// word straight to their PDS on a post accepted in a community. Once
// Jetstream has indexed them, social.coves.feed.searchComments finds both for
// an anonymous and a signed-in caller, each with its root post hydrated
// (title, community); the response validates against the searchComments
// lexicon; and sort=new&limit=1 pages through distinct comments until a page
// carries no cursor.
func TestCommentSearchContract(t *testing.T) {
	p := newPipeline(t)

	author := p.IndexedAccount(t, "csa")
	firstCommenter := p.IndexedAccount(t, "csb")
	secondCommenter := p.IndexedAccount(t, "csc")
	community := indexedCommunity(t, p, "cs", author.DID)
	title := "a post comments are searched under " + testkit.UniqueID(t)
	post := indexedPost(t, p, community, author, title)

	needle := "needle" + testkit.UniqueID(t)
	firstRKey := testkit.TID()
	firstCommenter.PutRecord(t, commentCollection, firstRKey, commentRecord(post, post, "first "+needle+" comment"))
	secondRKey := testkit.TID()
	secondCommenter.PutRecord(t, commentCollection, secondRKey, commentRecord(post, post, "second "+needle+" comment"))
	want := []string{commentURI(firstCommenter.DID, firstRKey), commentURI(secondCommenter.DID, secondRKey)}

	search := func(client *testkit.AppView, values url.Values) (commentSearchPage, json.RawMessage, error) {
		var raw json.RawMessage
		if err := client.Query(context.Background(), commentSearchEndpoint, values, &raw); err != nil {
			return commentSearchPage{}, nil, err
		}
		var page commentSearchPage
		if err := json.Unmarshal(raw, &page); err != nil {
			return commentSearchPage{}, nil, err
		}
		return page, raw, nil
	}
	resultURIs := func(page commentSearchPage) []string {
		uris := make([]string, 0, len(page.Comments))
		for _, result := range page.Comments {
			uris = append(uris, result.Comment.URI)
		}
		return uris
	}

	p.Await(t, "comment search to find both indexed comments", func() (bool, error) {
		page, _, err := search(p.AppView, url.Values{"q": {needle}})
		if err != nil {
			return false, err
		}
		return len(page.Comments) == len(want), nil
	}, withReadCadence())

	signedIn := p.AppView.As(p.AppView.SignIn(t, firstCommenter))
	for _, caller := range []struct {
		name   string
		client *testkit.AppView
	}{
		{name: "anonymous", client: p.AppView},
		{name: "signed in", client: signedIn},
	} {
		page, raw, err := search(caller.client, url.Values{"q": {needle}})
		require.NoErrorf(t, err, "%s comment search", caller.name)
		require.ElementsMatchf(t, want, resultURIs(page), "%s comment search returns exactly the two comments with the word", caller.name)
		for _, result := range page.Comments {
			require.Equalf(t, post.URI, result.Post.URI, "%s: each result carries its thread's root post", caller.name)
			require.Equalf(t, title, result.Post.Record["title"], "%s: the root post is hydrated with its title", caller.name)
			require.Equalf(t, community.DID, result.Post.Community.DID, "%s: the root post is hydrated with its community", caller.name)
		}
		requireClassificationLexiconOutput(t, raw, commentSearchEndpoint)
	}

	var paged []string
	values := url.Values{"q": {needle}, "sort": {"new"}, "limit": {"1"}}
	for pages := 0; ; pages++ {
		require.Lessf(t, pages, len(want)+1, "paging must end with a page carrying no cursor; collected %v", paged)
		page, _, err := search(p.AppView, values)
		require.NoError(t, err, "a sort=new&limit=1 comment search page")
		require.LessOrEqual(t, len(page.Comments), 1, "limit=1 serves at most one comment per page")
		for _, uri := range resultURIs(page) {
			require.NotContainsf(t, paged, uri, "a comment repeated across pages")
			paged = append(paged, uri)
		}
		if page.Cursor == nil {
			break
		}
		values.Set("cursor", *page.Cursor)
	}
	require.ElementsMatch(t, want, paged, "paging by one serves each matching comment exactly once")
}
