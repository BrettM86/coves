//go:build e2e

package e2e

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"Coves/tests/testkit"
)

func TestDeleteBookmarkRequiresConsent(t *testing.T) {
	p := newPipeline(t)
	owner := p.IndexedAccount(t, "dbo")
	client := p.AppView.As(p.AppView.SignIn(t, owner))
	ctx, cancel := context.WithTimeout(t.Context(), contractBudget)
	defer cancel()
	const subject = "at://did:web:author.test/social.coves.community.postv2/unavailable"
	err := client.Procedure(ctx, "social.coves.feed.bookmark.delete", map[string]string{
		"subject": subject, "saveVersion": "private-version",
	}, nil)
	var status *testkit.StatusError
	require.ErrorAs(t, err, &status)
	require.Equal(t, 403, status.StatusCode)
	require.Equal(t, "ConsentRequired", status.XRPCError)
	require.Equal(t, []string{"private, no-store"}, status.Header.Values("Cache-Control"))
	require.NotContains(t, status.Body, subject)
	require.NotContains(t, status.Body, "private-version")
	require.NotContains(t, status.Body, owner.DID)
}
