package main

import (
	"context"
	"database/sql"
	"testing"

	"Coves/internal/config"
	"Coves/internal/core/communities"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The production community service must enforce the configured creation limits
// and exempt the same instance admins the create handler lets through. A
// service built without either would enforce no limits, or refuse admins.
func TestBuildApplicationCommunityServiceCarriesCreationLimits(t *testing.T) {
	config.ClearEnvForTest(t)
	t.Setenv("IS_DEV_ENV", "true")
	t.Setenv("DATABASE_URL", "postgres://unused.invalid/unused")
	t.Setenv("IMAGE_PROXY_ENABLED", "false")
	t.Setenv("TELEGRAM_ALERTS_ENABLED", "")
	t.Setenv("TELEGRAM_ALERT_REASONS", "")
	cfg, err := config.Load()
	require.NoError(t, err)
	cfg.Instance.CommunityCreationLimits = communities.CreationLimits{PerAccountPerWeek: 7, InstancePerHour: 41}
	cfg.Moderation.Admins = []string{"did:plc:creationlimitadmin"}

	connector := &unreachableDatabaseConnector{}
	db := sql.OpenDB(connector)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })

	app, err := buildApplication(context.Background(), cfg, db, db, db, db, credentialciphertest.Fixed())
	require.NoError(t, err)
	t.Cleanup(app.Close)

	communityService, ok := app.communityService.(interface {
		CreationLimits() communities.CreationLimits
		CreationLimitExemption() communities.InstanceAdminChecker
	})
	require.True(t, ok, "community service %T does not expose its creation limits", app.communityService)
	assert.Equal(t, communities.CreationLimits{PerAccountPerWeek: 7, InstancePerHour: 41}, communityService.CreationLimits())

	exemption := communityService.CreationLimitExemption()
	require.NotNil(t, exemption, "the community service must exempt instance admins from the creation limits")
	assert.Equal(t, app.moderationAuthority, exemption, "the exemption must be the authority the create handler uses")
	assert.True(t, exemption.IsInstanceAdmin("did:plc:creationlimitadmin"))
	assert.False(t, exemption.IsInstanceAdmin("did:plc:notaninstanceadmin"))
}
