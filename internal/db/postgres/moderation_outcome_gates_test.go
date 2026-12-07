package postgres

import (
	"testing"

	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A repository that writes moderation outcome notifications cannot be built
// without its recipient gates: a zero ModerationOutcomeGates names no
// instance and no bridge checker.
func TestModerationRepositoriesRefuseZeroOutcomeGates(t *testing.T) {
	assert.Panics(t, func() { NewModerationRepository(nil, notifications.ModerationOutcomeGates{}) },
		"the moderation repository")
	assert.Panics(t, func() { NewAdminReportRepository(nil, notifications.ModerationOutcomeGates{}) },
		"the admin report repository")
}

// The community action store and the ban index write community ban
// notifications, so neither can be built without recipient gates.
func TestCommunityBanRepositoriesRefuseZeroOutcomeGates(t *testing.T) {
	assert.Panics(t, func() { NewCommunityActionRepository(nil, nil, notifications.ModerationOutcomeGates{}) },
		"the community action repository")
	assert.Panics(t, func() { NewCommunityBanRepository(nil, notifications.ModerationOutcomeGates{}) },
		"the community ban repository")
}

// The admission repository writes content removal notifications when it
// completes or indexes a removal or restore, so it cannot be built without
// recipient gates.
func TestAdmissionRepositoryRefusesZeroOutcomeGates(t *testing.T) {
	require.Panics(t, func() { NewAdmissionRepository(nil, notifications.ModerationOutcomeGates{}) },
		"the admission repository")
}

// The comment removal repository writes content removal notifications when
// it applies or retracts a community comment removal, so it cannot be built
// without recipient gates.
func TestCommunityCommentRemovalRepositoryRefusesZeroOutcomeGates(t *testing.T) {
	require.Panics(t, func() { NewCommunityCommentRemovalRepository(nil, notifications.ModerationOutcomeGates{}) },
		"the community comment removal repository")
}

// A moderation transaction built without gates writes no moderation outcome
// notification: both writers refuse zero gates before touching the
// transaction, whether or not the change notifies.
func TestModerationOutcomeWritersRefuseZeroGates(t *testing.T) {
	unwired := &moderationTransaction{}
	assert.Error(t, unwired.NotifyModerationOutcome(t.Context(), notifications.ModerationChange{}),
		"NotifyModerationOutcome without gates")
	assert.Error(t, unwired.WriteModerationNotification(t.Context(), moderation.ModerationNotification{
		Reason: moderation.NotificationReasonAppealResolved, EventID: "1", RecipientDID: "did:plc:appellant",
	}), "WriteModerationNotification without gates")
}

// WriteModerationNotification writes appealResolved only; a contentLabeled
// notification goes through NotifyModerationOutcome (ModerationOutcomeFor).
func TestWriteModerationNotificationRefusesOtherReasons(t *testing.T) {
	gates, err := notifications.NewModerationOutcomeGates("did:plc:instance", notifications.TrustNoBridgeHosts{})
	require.NoError(t, err)
	wired := &moderationTransaction{gates: gates}
	assert.Error(t, wired.WriteModerationNotification(t.Context(), moderation.ModerationNotification{
		Reason: moderation.NotificationReasonContentLabeled, EventID: "1", RecipientDID: "did:plc:author",
	}))
}

// The content label repository writes contentLabeled and community
// appealResolved notifications when it applies a mark or grants an appeal,
// so it cannot be built without recipient gates.
func TestCommunityContentLabelRepositoryRefusesZeroOutcomeGates(t *testing.T) {
	require.Panics(t, func() { NewCommunityContentLabelRepository(nil, notifications.ModerationOutcomeGates{}) },
		"the community content label repository")
}
