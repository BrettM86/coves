//go:build e2e

package e2e

import (
	"context"
	"net/url"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// communityBanNotificationRow is the part of a listNotifications row a
// communityBanned notification carries.
type communityBanNotificationRow struct {
	Reason    string `json:"reason"`
	Community struct {
		DID string `json:"did"`
	} `json:"community"`
	BanReason    string `json:"banReason"`
	BanExpiresAt string `json:"banExpiresAt"`
	Moderator    struct {
		DID string `json:"did"`
	} `json:"moderator"`
}

// TestCommunityBanNotificationContract is the production wiring of a
// community ban notification. The owner creates a community through
// community.create and invites a second account as moderator, who accepts.
// The moderator bans a third account through banAccount with a reason and an
// expiry: the banned account's listNotifications serves one communityBanned
// row naming the community, the reason, the expiry and the moderator, and
// getUnreadCount counts it.
func TestCommunityBanNotificationContract(t *testing.T) {
	p := newPipeline(t)
	owner := p.IndexedAccount(t, "cbno")
	moderator := p.IndexedAccount(t, "cbnm")
	banned := p.IndexedAccount(t, "cbnb")
	ownerClient := p.AppView.As(p.AppView.SignIn(t, owner))
	moderatorClient := p.AppView.As(p.AppView.SignIn(t, moderator))
	bannedClient := p.AppView.As(p.AppView.SignIn(t, banned))
	ctx, cancel := context.WithTimeout(context.Background(), 6*contractBudget)
	defer cancel()

	var created struct {
		DID string `json:"did"`
	}
	require.NoError(t, ownerClient.Procedure(ctx, "social.coves.community.create", map[string]any{
		"name": testkit.UniqueIDWithPrefix(t, "cbn"), "description": "a community whose moderator bans an account",
	}, &created), "the owner creates a community through the AppView, which hosts it")
	require.NotEmpty(t, created.DID)
	communityDID := created.DID

	var state struct {
		Version int64 `json:"version"`
	}
	require.NoError(t, ownerClient.Query(ctx, "social.coves.moderation.getCommunityState",
		url.Values{"subject": {communityDID}, "community": {communityDID}}, &state))
	var invited struct {
		Invitation struct {
			ID string `json:"id"`
		} `json:"invitation"`
	}
	require.NoError(t, ownerClient.Procedure(ctx, "social.coves.community.inviteModerator", map[string]any{
		"community": communityDID, "subject": moderator.DID,
		"expectedVersion": state.Version, "idempotencyKey": testkit.UniqueID(t),
	}, &invited), "the owner invites the moderator")
	var inbox struct {
		Invitations []struct {
			Invitation struct {
				ID string `json:"id"`
			} `json:"invitation"`
			RosterVersion int64 `json:"rosterVersion"`
		} `json:"invitations"`
	}
	require.NoError(t, moderatorClient.Query(ctx, "social.coves.community.listViewerInvitations", url.Values{}, &inbox))
	require.Len(t, inbox.Invitations, 1, "the moderator's inbox holds the invitation")
	require.Equal(t, invited.Invitation.ID, inbox.Invitations[0].Invitation.ID)
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.acceptInvitation", map[string]any{
		"invitation": invited.Invitation.ID, "expectedVersion": inbox.Invitations[0].RosterVersion,
		"idempotencyKey": testkit.UniqueID(t),
	}, nil), "the moderator accepts the invitation")

	const banReason = "Posting invite spam in every thread"
	expiresAt := time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second)
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.banAccount", map[string]any{
		"community": communityDID, "subject": banned.DID, "reason": banReason,
		"expiresAt": expiresAt.Format(time.RFC3339), "expectedVersion": 0, "idempotencyKey": testkit.UniqueID(t),
	}, nil), "the moderator bans the account with a reason and an expiry")

	var found communityBanNotificationRow
	p.Await(t, "the banned account's communityBanned notification", func() (bool, error) {
		var page struct {
			Notifications []communityBanNotificationRow `json:"notifications"`
		}
		if err := bannedClient.Query(context.Background(), "social.coves.notification.listNotifications",
			url.Values{"limit": {"100"}}, &page); err != nil {
			return false, err
		}
		for _, row := range page.Notifications {
			if row.Reason == "communityBanned" {
				found = row
				return true, nil
			}
		}
		return false, nil
	})

	require.Equal(t, communityDID, found.Community.DID, "the row names the community")
	require.Equal(t, banReason, found.BanReason, "with the moderator's reason")
	servedExpiry, err := time.Parse(time.RFC3339Nano, found.BanExpiresAt)
	require.NoErrorf(t, err, "banExpiresAt %q is a datetime", found.BanExpiresAt)
	require.True(t, expiresAt.Equal(servedExpiry), "with the ban's expiry: want %s, served %s",
		expiresAt.Format(time.RFC3339), found.BanExpiresAt)
	require.Equal(t, moderator.DID, found.Moderator.DID, "and the moderator who banned")
	unread, err := notificationContractUnread(bannedClient)
	require.NoError(t, err)
	require.Equal(t, 1, unread, "getUnreadCount counts the ban notification")
}
