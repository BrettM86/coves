package main

import (
	"testing"
	"time"

	"Coves/internal/config"
	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The production community action service must carry the configured ban and
// content label limits and the ban lister. checkBanLimits and
// checkLabelLimits allow everything when both limits are zero, and
// ListCommunityBans answers unavailable without a lister, so a config built
// without any of them would turn a limit off or break the ban list in
// production with no other test noticing.
func TestCommunityActionConfig_WiresBanLimitsAndLister(t *testing.T) {
	a := &application{cfg: &config.Config{Moderation: config.ModerationConfig{
		IdempotencyRetention:        time.Hour,
		CommunityBansPerModerator:   60,
		CommunityBansPerCommunity:   300,
		CommunityLabelsPerModerator: 45,
		CommunityLabelsPerCommunity: 210,
	}}}

	cfg := a.communityActionConfig(nil)

	assert.Equal(t, moderation.CommunityRemovalLimits{
		PerModerator: 60,
		PerCommunity: 300,
		Window:       communityBanLimitWindow,
	}, cfg.BanLimits, "the ban limits must come from the moderation settings")
	assert.Equal(t, moderation.CommunityRemovalLimits{
		PerModerator: 45,
		PerCommunity: 210,
		Window:       time.Hour,
	}, cfg.LabelLimits, "the content label limits must come from the moderation settings, counted per hour")
	require.NotNil(t, cfg.Bans, "the ban lister must be wired for ListCommunityBans")
}
