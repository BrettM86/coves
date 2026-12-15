//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// TestCommunitySearchSortContract: two communities created through
// social.coves.community.create share a unique search term, one as a name
// prefix and one as a name substring. The substring community gets a second
// subscriber through social.coves.community.subscribe (each creator is
// subscribed to their own community). Over HTTP, community.search with no sort
// (and with sort=relevance) serves the prefix match first, its match tier
// winning; sort=popular serves the better-subscribed substring match first;
// and an unknown sort is 400 InvalidRequest.
func TestCommunitySearchSortContract(t *testing.T) {
	p := newPipeline(t)
	prefixCreator := p.IndexedAccount(t, "cssp")
	substringCreator := p.IndexedAccount(t, "csss")
	subscriber := p.IndexedAccount(t, "cssx")
	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	term := testkit.UniqueIDWithPrefix(t, "so")
	require.LessOrEqual(t, len(term), testkit.MaxIDLength-1, "each community name adds one character to the term")

	create := func(account *testkit.Account, name string) string {
		t.Helper()
		var created struct {
			DID string `json:"did"`
		}
		require.NoError(t, p.AppView.As(p.AppView.SignIn(t, account)).Procedure(ctx, "social.coves.community.create", map[string]any{
			"name": name, "description": "a community for the search sort contract",
		}, &created), "create community %s", name)
		require.NotEmpty(t, created.DID)
		return created.DID
	}
	prefixDID := create(prefixCreator, term+"p")
	substringDID := create(substringCreator, "s"+term)

	require.NoError(t, p.AppView.As(p.AppView.SignIn(t, subscriber)).Procedure(ctx, "social.coves.community.subscribe",
		map[string]string{"community": substringDID}, nil), "the extra subscriber subscribes to the substring community")

	for did, want := range map[string]int{prefixDID: 1, substringDID: 2} {
		p.Await(t, fmt.Sprintf("community %s to be indexed with subscriberCount %d", did, want), func() (bool, error) {
			view, err := p.Community(ctx, did)
			if found, lookupErr := testkit.PendingIfNotFound(err); lookupErr != nil || !found {
				return false, lookupErr
			}
			return view.SubscriberCount == want, nil
		})
	}

	search := func(sort string) ([]string, error) {
		values := url.Values{"q": {term}}
		if sort != "" {
			values.Set("sort", sort)
		}
		var page struct {
			Communities []struct {
				DID string `json:"did"`
			} `json:"communities"`
		}
		if err := p.AppView.Query(ctx, "social.coves.community.search", values, &page); err != nil {
			return nil, err
		}
		dids := make([]string, 0, len(page.Communities))
		for _, community := range page.Communities {
			dids = append(dids, community.DID)
		}
		return dids, nil
	}

	for _, tc := range []struct {
		sort string
		want []string
	}{
		{sort: "", want: []string{prefixDID, substringDID}},
		{sort: "relevance", want: []string{prefixDID, substringDID}},
		{sort: "popular", want: []string{substringDID, prefixDID}},
	} {
		got, err := search(tc.sort)
		require.NoError(t, err, "community.search sort=%q", tc.sort)
		require.Equal(t, tc.want, got, "community.search sort=%q order", tc.sort)
	}

	_, err := search("bogus")
	_ = requireXRPCRefusal(t, err, http.StatusBadRequest, "InvalidRequest", "community.search sort=bogus")
}
