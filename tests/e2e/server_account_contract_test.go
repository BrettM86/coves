//go:build e2e

package e2e

import (
	"context"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// The server account contract: in the hermetic stack the instance's server
// account lives under SERVER_DID (did:web:coves.social) itself, as it does in
// production, so the built-in feed generator records the AppView publishes at
// boot are in the did:web repo and their at-uris are the feed URIs clients use.
// The relay indexing the account is what lets those records federate.

// relayURL is the hermetic stack's relay (BigSky). testkit.Endpoints names no
// relay, and the runner shares the stack's network namespace, where the relay
// listens on :2470 (docker-compose.ci.yml, scripts/lib/runner-ready.sh).
const relayURL = "http://localhost:2470" // coves:allow-host-literal: the relay has no testkit endpoint; this is the CI stack's fixed relay address

// builtinGeneratorRKeys are the record keys of the seven built-in generators
// the AppView publishes (cmd/server/wiring.go productionBuiltins), spelled out
// as wire identifiers.
var builtinGeneratorRKeys = []string{
	"hot", "new", "top", "discover-hot", "comments-hot", "comments-top", "comments-new",
}

func TestServerAccountContract_BuiltinGeneratorsLiveInTheServerDIDRepoAndTheRelayIndexesIt(t *testing.T) {
	p := newPipeline(t)

	for _, rkey := range builtinGeneratorRKeys {
		var record struct {
			URI string `json:"uri"`
		}
		p.Await(t, "the "+rkey+" generator record to exist in the "+communityInstanceDID+" repo", func() (bool, error) {
			ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
			defer cancel()
			params := url.Values{"repo": {communityInstanceDID}, "collection": {generatorCollection}, "rkey": {rkey}}
			return testkit.PendingIfNotFound(p.PDS.Anon.Query(ctx, "com.atproto.repo.getRecord", params, &record))
		})
		require.Equal(t, "at://did:web:coves.social/social.coves.feed.generator/"+rkey, record.URI,
			"the %s generator record must be stored under the server DID itself, so its at-uri is the feed URI", rkey)
	}

	relay := testkit.NewXRPCClient(relayURL)
	var latest struct {
		Rev string `json:"rev"`
	}
	p.Await(t, "the relay to index "+communityInstanceDID+" as an active repo", func() (bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
		defer cancel()
		// The pinned BigSky (bigsky-0a2d4173, bgs/handlers.go) answers
		// getLatestCommit for an uncrawled DID with 404 {"error":"user not
		// found"} and for a deactivated or taken-down one with a bare 500, so
		// its errors cannot tell "not crawled yet" from a broken relay.
		// listRepos can: it lists only repos that are not tombstoned, taken
		// down, deactivated or suspended. Not listed, listed inactive, or
		// listed before a commit is stored is "not yet"; once the repo is listed
		// with a head, getLatestCommit must succeed.
		listed, err := relayListsActiveRepoWithHead(ctx, relay, communityInstanceDID)
		if err != nil || !listed {
			return false, err
		}
		if err := relay.Query(ctx, "com.atproto.sync.getLatestCommit", url.Values{"did": {communityInstanceDID}}, &latest); err != nil {
			return false, err
		}
		return true, nil
	})
	require.NotEmpty(t, latest.Rev, "the relay's getLatestCommit for %s must carry the repo's rev", communityInstanceDID)
}

// relayListsActiveRepoWithHead pages through the relay's
// com.atproto.sync.listRepos and reports whether did is listed as active with
// a stored commit. The pinned BigSky never sets active or status (it filters
// inactive repos out instead); the active check follows the lexicon for a
// relay that does. A repo row with no commit yet carries the undefined CID,
// whose string form is "b".
func relayListsActiveRepoWithHead(ctx context.Context, relay *testkit.XRPCClient, did string) (bool, error) {
	cursor := ""
	for {
		params := url.Values{"limit": {"1000"}}
		if cursor != "" {
			params.Set("cursor", cursor)
		}
		var page struct {
			Cursor string `json:"cursor"`
			Repos  []struct {
				DID    string `json:"did"`
				Head   string `json:"head"`
				Active *bool  `json:"active"`
			} `json:"repos"`
		}
		if err := relay.Query(ctx, "com.atproto.sync.listRepos", params, &page); err != nil {
			return false, err
		}
		for _, repo := range page.Repos {
			if repo.DID != did {
				continue
			}
			if repo.Active != nil && !*repo.Active {
				return false, nil
			}
			return repo.Head != "" && repo.Head != "b", nil
		}
		if page.Cursor == "" {
			return false, nil
		}
		cursor = page.Cursor
	}
}
