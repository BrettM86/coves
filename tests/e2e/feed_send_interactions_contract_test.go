//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// The sendInteractions contract: a signed-in viewer reports a seen post on the
// built-in discover-hot feed and the AppView acknowledges with exactly 200 and
// an empty object; the same request without a session is refused with 401.
//
// The request is issued here rather than through XRPCClient.Procedure because
// Procedure accepts any 2xx and so cannot pin the exact status. It is built
// with the client's own base URL, synthetic headers, bearer and transport.

// sendInteractionsResponse is the raw status and body of one sendInteractions
// call.
type sendInteractionsResponse struct {
	status int
	body   string
}

func postSendInteractions(ctx context.Context, t *testing.T, client *testkit.XRPCClient, input any) sendInteractionsResponse {
	t.Helper()

	payload, err := json.Marshal(input)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		client.BaseURL+"/xrpc/social.coves.feed.sendInteractions", bytes.NewReader(payload))
	require.NoError(t, err)
	for name, values := range client.Headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	if client.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+client.Bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.HTTP.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	require.NoError(t, err)
	return sendInteractionsResponse{status: resp.StatusCode, body: strings.TrimSpace(string(body))}
}

// describedDiscoverHotURI returns the discover-hot generator's at-uri as
// describeFeedGenerator lists it.
func describedDiscoverHotURI(ctx context.Context, t *testing.T, viewer *testkit.AppView) string {
	t.Helper()

	var described struct {
		Feeds []struct {
			URI string `json:"uri"`
		} `json:"feeds"`
	}
	require.NoError(t, viewer.Query(ctx, "social.coves.feed.describeFeedGenerator", nil, &described))
	discoverHotURI := ""
	for _, feed := range described.Feeds {
		if strings.HasSuffix(feed.URI, "/"+generatorCollection+"/discover-hot") {
			discoverHotURI = feed.URI
		}
	}
	require.NotEmpty(t, discoverHotURI, "describeFeedGenerator must list the discover-hot generator: %+v", described.Feeds)
	return discoverHotURI
}

// TestFeedSendInteractionsContract_SeenOnDiscoverHot: a signed-in viewer's
// seen report for an indexed post on discover-hot answers exactly 200 {}, and
// the same report without a session answers 401.
func TestFeedSendInteractionsContract_SeenOnDiscoverHot(t *testing.T) {
	p := newPipeline(t)

	creator := p.IndexedAccount(t, "sic")
	author := p.IndexedAccount(t, "sia")
	viewerAccount := p.IndexedAccount(t, "siv")
	community := indexedCommunity(t, p, "si", creator.DID)
	post := indexedPost(t, p, community, author, "a post to report as seen "+testkit.UniqueID(t))
	viewer := p.AppView.As(p.AppView.SignIn(t, viewerAccount))

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	discoverHotURI := describedDiscoverHotURI(ctx, t, viewer)

	input := map[string]any{
		"feed": discoverHotURI,
		"interactions": []map[string]string{
			{"item": post.URI, "event": "social.coves.feed.defs#interactionSeen"},
		},
	}

	signedIn := postSendInteractions(ctx, t, viewer.XRPCClient, input)
	require.Equal(t, http.StatusOK, signedIn.status, "signed-in sendInteractions status; body %q", signedIn.body)
	require.JSONEq(t, `{}`, signedIn.body, "signed-in sendInteractions body")

	anonymous := postSendInteractions(ctx, t, p.AppView.XRPCClient, input)
	require.Equal(t, http.StatusUnauthorized, anonymous.status, "anonymous sendInteractions status; body %q", anonymous.body)
}

// discoverHotFirstPageURIs reads a first page (no cursor) of getFeed scope
// all on the discover-hot generator and returns the served post URIs.
func discoverHotFirstPageURIs(ctx context.Context, t *testing.T, viewer *testkit.AppView, feed string) []string {
	t.Helper()

	var page struct {
		Feed []feedItem `json:"feed"`
	}
	params := url.Values{"scope": {"all"}, "feed": {feed}, "limit": {"50"}}
	require.NoError(t, viewer.Query(ctx, "social.coves.feed.getFeed", params, &page))
	uris := make([]string, 0, len(page.Feed))
	for _, item := range page.Feed {
		uris = append(uris, item.Post.URI)
	}
	return uris
}

// TestFeedSendInteractionsContract_SeenPostLeavesDiscoverHotFirstPage: a post
// a signed-in viewer reports seen through sendInteractions is absent from that
// viewer's next discover-hot first page.
func TestFeedSendInteractionsContract_SeenPostLeavesDiscoverHotFirstPage(t *testing.T) {
	p := newPipeline(t)

	creator := p.IndexedAccount(t, "sdc")
	author := p.IndexedAccount(t, "sda")
	viewerAccount := p.IndexedAccount(t, "sdv")
	community := indexedCommunity(t, p, "sd", creator.DID)
	post := indexedPost(t, p, community, author, "a post to drop from discover once seen "+testkit.UniqueID(t))
	viewer := p.AppView.As(p.AppView.SignIn(t, viewerAccount))

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	discoverHotURI := describedDiscoverHotURI(ctx, t, viewer)

	before := discoverHotFirstPageURIs(ctx, t, viewer, discoverHotURI)
	require.NotEmpty(t, before, "the viewer's discover-hot first page must serve at least the seeded post before anything is reported seen")

	// The e2e stack is shared, so the seeded post can rank below the first
	// page; report a post this first page actually served.
	seen := before[0]
	if slices.Contains(before, post.URI) {
		seen = post.URI
	}

	reported := postSendInteractions(ctx, t, viewer.XRPCClient, map[string]any{
		"feed": discoverHotURI,
		"interactions": []map[string]string{
			{"item": seen, "event": "social.coves.feed.defs#interactionSeen"},
		},
	})
	require.Equal(t, http.StatusOK, reported.status, "sendInteractions status; body %q", reported.body)

	after := discoverHotFirstPageURIs(ctx, t, viewer, discoverHotURI)
	require.NotContains(t, after, seen, "a post the viewer reported seen must be absent from their next discover-hot first page")
}
