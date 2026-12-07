//go:build integration

package moderation_test

import (
	"context"
	"testing"
	"time"

	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An open ban intent whose actor, moderator M, is erased before the intent
// completes: the erasure's scrub of moderatorDid finds no row yet, so the
// completion must not name M. The firehose copy (B2) and the expired-intent
// sweep (B4) each complete M's intent after M's erasure and write the banned
// account's row with the reason and expiry but no moderatorDid.
func TestCommunityBanNotificationDB_CompletionAfterTheModeratorsErasure(t *testing.T) {
	t.Parallel()
	expiry := banDBFarExpiry
	for _, row := range []struct {
		name     string
		complete func(t *testing.T, f *communityBanDBFixture)
	}{
		{name: "firehose copy (B2)", complete: func(t *testing.T, f *communityBanDBFixture) {
			f.deliverBan(t, rosterCommunity, "create", rosterHeadOneRev, banLocalBodyCID,
				moderatorBanRecordBody(rosterModerator, banReason, &expiry, banLocalCreatedAt))
		}},
		{name: "expired-intent sweep (B4)", complete: func(t *testing.T, f *communityBanDBFixture) {
			f.clock.Set(rosterClockStart.Add(8 * 24 * time.Hour))
			_, err := f.service.SweepExpiredIntents(context.Background())
			require.NoError(t, err, "the sweep completes the intent")
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newBanNotificationFixture(t)
			f.setBanWriteCID(banLocalBodyCID)
			f.loseNextResponse()
			_, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
			require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the ban's response is lost")
			require.Equal(t, 1, f.openBanIntents(t), "fixture: the intent is open")
			f.eraseAccount(t, rosterModerator, "rostermod.test")
			require.Equal(t, 1, f.openBanIntents(t), "fixture: the erasure leaves M's intent open")

			row.complete(t, f)

			assert.Equal(t, 0, f.openBanIntents(t), "the intent completes")
			actions := f.banActions(t, banSubject)
			require.Len(t, actions, 1, "the completion's remove")
			assert.Equal(t, []storedModerationNotification{rosterBanNotification("communityBanned", actions[0].ID,
				map[string]any{"banReason": "Spamming invite links", "banExpiresAt": "2099-01-01T00:00:00Z"})},
				f.banNotifications(t, banSubject), "the row names no erased moderator")
		})
	}
}
