//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// TestCommunityCreatorIsSubscribed is the production wiring of the creator
// auto-subscribe: a community created through social.coves.community.create
// lists its creator as a subscriber without the creator ever calling
// social.coves.community.subscribe. The subscription is written to the
// creator's repo with their own OAuth session and indexed from the firehose, so
// the creator's community.get is polled until it reports it.
func TestCommunityCreatorIsSubscribed(t *testing.T) {
	p := newPipeline(t)
	creator := p.IndexedAccount(t, "acs")
	creatorClient := p.AppView.As(p.AppView.SignIn(t, creator))
	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	var created struct {
		DID string `json:"did"`
	}
	require.NoError(t, creatorClient.Procedure(ctx, "social.coves.community.create", map[string]any{
		"name": testkit.UniqueIDWithPrefix(t, "as"), "description": "a community its creator follows",
	}, &created))
	require.NotEmpty(t, created.DID)

	// p.Community reads anonymously and so carries no viewer state; the
	// creator's own client is what makes viewer.subscribed meaningful.
	type creatorView struct {
		SubscriberCount int `json:"subscriberCount"`
		Viewer          struct {
			Subscribed *bool `json:"subscribed"`
		} `json:"viewer"`
	}
	var last creatorView
	p.Await(t, fmt.Sprintf("the creator's community.get of %s to show them subscribed with subscriberCount 1", created.DID),
		func() (bool, error) {
			var view creatorView
			if err := creatorClient.Query(ctx, "social.coves.community.get",
				url.Values{"community": {created.DID}}, &view); err != nil {
				return false, err
			}
			last = view
			return view.Viewer.Subscribed != nil && *view.Viewer.Subscribed && view.SubscriberCount == 1, nil
		},
		testkit.WithDiagnostics(func() string {
			subscribed := "absent"
			if last.Viewer.Subscribed != nil {
				subscribed = fmt.Sprint(*last.Viewer.Subscribed)
			}
			return fmt.Sprintf("last read: viewer.subscribed=%s subscriberCount=%d", subscribed, last.SubscriberCount)
		}))
}
