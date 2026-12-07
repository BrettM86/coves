//go:build e2e

package e2e

import (
	"context"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// communityLabelNotificationRow is the part of a listNotifications row a
// community contentLabeled notification carries.
type communityLabelNotificationRow struct {
	Reason     string `json:"reason"`
	LabelScope string `json:"labelScope"`
	Subject    struct {
		URI string `json:"uri"`
	} `json:"subject"`
	Community struct {
		DID string `json:"did"`
	} `json:"community"`
	Moderator struct {
		DID string `json:"did"`
	} `json:"moderator"`
}

// TestCommunityLabelNotificationContract is the production wiring of a
// community mark's notification (PRD_COMMUNITY_MODERATOR_NSFW § 4.9). The
// owner creates a community through community.create and puts a moderator on
// its roster; an author's post is accepted. The moderator marks the post
// nsfw through labelContent: the author's listNotifications serves one
// contentLabeled row about the post with labelScope community, naming the
// community and the moderator, and getUnreadCount counts it.
func TestCommunityLabelNotificationContract(t *testing.T) {
	p := newPipeline(t)
	owner := p.IndexedAccount(t, "clno")
	moderator := p.IndexedAccount(t, "clnm")
	author := p.IndexedAccount(t, "clna")
	ownerClient := p.AppView.As(p.AppView.SignIn(t, owner))
	moderatorClient := p.AppView.As(p.AppView.SignIn(t, moderator))
	authorClient := p.AppView.As(p.AppView.SignIn(t, author))
	ctx, cancel := context.WithTimeout(context.Background(), 6*contractBudget)
	defer cancel()

	var created struct {
		DID string `json:"did"`
	}
	require.NoError(t, ownerClient.Procedure(ctx, "social.coves.community.create", map[string]any{
		"name": testkit.UniqueIDWithPrefix(t, "cln"), "description": "a community whose moderator marks a post nsfw",
	}, &created), "the owner creates a community through the AppView, which hosts it")
	require.NotEmpty(t, created.DID)
	communityDID := created.DID
	putOnRoster(t, ctx, ownerClient, moderatorClient, communityDID, moderator.DID)

	var post strongRef
	require.NoError(t, authorClient.Procedure(ctx, "social.coves.community.post.create", map[string]any{
		"community": communityDID,
		"title":     "a post a moderator will mark nsfw " + testkit.UniqueID(t),
		"content":   "a post in a hosted community",
	}, &post), "the author posts in the hosted community")
	require.NotEmpty(t, post.URI)
	require.NotEmpty(t, post.CID)
	awaitStatus(t, p, post.URI, communityDID, "accepted", "the hosted community to accept the author's post")
	p.Await(t, "the author's post to be served", func() (bool, error) {
		view, err := p.Post(context.Background(), post.URI)
		if err != nil {
			return false, err
		}
		return view.URI == post.URI && view.CID == post.CID && view.Record != nil, nil
	}, withReadCadence())

	var state struct {
		Version int64 `json:"version"`
	}
	require.NoError(t, moderatorClient.Query(ctx, "social.coves.moderation.getCommunityState",
		url.Values{"subject": {post.URI}, "community": {communityDID}}, &state))
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.labelContent", map[string]any{
		"subject": post.URI, "cid": post.CID, "labelValue": "nsfw",
		"expectedVersion": state.Version, "idempotencyKey": testkit.UniqueID(t),
	}, nil), "the moderator marks the author's post nsfw")

	var found communityLabelNotificationRow
	p.Await(t, "the author's contentLabeled notification", func() (bool, error) {
		var page struct {
			Notifications []communityLabelNotificationRow `json:"notifications"`
		}
		if err := authorClient.Query(context.Background(), "social.coves.notification.listNotifications",
			url.Values{"limit": {"100"}}, &page); err != nil {
			return false, err
		}
		for _, row := range page.Notifications {
			if row.Reason == "contentLabeled" {
				found = row
				return true, nil
			}
		}
		return false, nil
	})

	require.Equal(t, post.URI, found.Subject.URI, "the row is about the author's post")
	require.Equal(t, "community", found.LabelScope, "the row is a community mark")
	require.Equal(t, communityDID, found.Community.DID, "the row names the community")
	require.Equal(t, moderator.DID, found.Moderator.DID, "and the moderator who marked the post")
	unread, err := notificationContractUnread(authorClient)
	require.NoError(t, err)
	require.Equal(t, 1, unread, "getUnreadCount counts the contentLabeled notification")
}
