//go:build e2e

package e2e

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"Coves/tests/testkit"
)

func TestCreateBookmarkRequiresConsent(t *testing.T) {
	p := newPipeline(t)
	author := p.IndexedAccount(t, "bka")
	community := indexedCommunity(t, p, "bkc", author.DID)
	post := indexedPost(t, p, community, author, "public bookmark target")
	owner := p.IndexedAccount(t, "bko")
	client := p.AppView.As(p.AppView.SignIn(t, owner))
	ctx, cancel := context.WithTimeout(t.Context(), contractBudget)
	defer cancel()
	err := client.Procedure(ctx, "social.coves.feed.bookmark.create", map[string]string{"subject": post.URI}, nil)
	var status *testkit.StatusError
	require.ErrorAs(t, err, &status)
	require.Equal(t, 403, status.StatusCode)
	require.Equal(t, "ConsentRequired", status.XRPCError)
	require.Equal(t, []string{"private, no-store"}, status.Header.Values("Cache-Control"))
	require.NotContains(t, status.Body, post.URI)
	require.NotContains(t, status.Body, owner.DID)
}
