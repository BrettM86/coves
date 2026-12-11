//go:build e2e

package e2e

import (
	"context"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCommunityCreatePublishesTheHostingRecordInTheServerRepo is the production
// wiring of the hosting record: community.create writes
// social.coves.community.hosting into the server account's repo (SERVER_DID,
// did:web:coves.social, logged in with SERVER_HANDLE / SERVER_REPO_PASSWORD),
// keyed by the community DID, so other servers can see which server hosts the
// community.
func TestCommunityCreatePublishesTheHostingRecordInTheServerRepo(t *testing.T) {
	p := newPipeline(t)
	creator := p.IndexedAccount(t, "hrc")
	creatorClient := p.AppView.As(p.AppView.SignIn(t, creator))
	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	var created struct {
		DID string `json:"did"`
	}
	require.NoError(t, creatorClient.Procedure(ctx, "social.coves.community.create", map[string]any{
		"name": testkit.UniqueIDWithPrefix(t, "hr"), "description": "a community with a hosting record",
	}, &created))
	require.NotEmpty(t, created.DID)

	var record struct {
		URI   string         `json:"uri"`
		Value map[string]any `json:"value"`
	}
	p.Await(t, "the hosting record for "+created.DID+" to exist in the "+communityInstanceDID+" repo", func() (bool, error) {
		readCtx, readCancel := context.WithTimeout(context.Background(), contractBudget)
		defer readCancel()
		params := url.Values{
			"repo": {communityInstanceDID}, "collection": {"social.coves.community.hosting"}, "rkey": {created.DID},
		}
		return testkit.PendingIfNotFound(p.PDS.Anon.Query(readCtx, "com.atproto.repo.getRecord", params, &record))
	})
	assert.Equal(t, "at://did:web:coves.social/social.coves.community.hosting/"+created.DID, record.URI)
	assert.Equal(t, created.DID, record.Value["community"])
}
