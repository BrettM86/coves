package config

import (
	"os"
	"testing"

	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadCommunityCreationLimits(t *testing.T) {
	for _, test := range []struct {
		name        string
		perAccount  string
		perInstance string
		want        communities.CreationLimits
	}{
		{name: "defaults", want: communities.CreationLimits{PerAccountPerWeek: 4, InstancePerHour: 100}},
		{name: "per-account limit set to 2", perAccount: "2", want: communities.CreationLimits{PerAccountPerWeek: 2, InstancePerHour: 100}},
		{name: "configured limits", perAccount: "7", perInstance: "41", want: communities.CreationLimits{PerAccountPerWeek: 7, InstancePerHour: 41}},
	} {
		t.Run(test.name, func(t *testing.T) {
			clearEnv(t)
			prodEnv(t)
			t.Setenv("COMMUNITY_CREATION_LIMIT_PER_ACCOUNT_WEEK", test.perAccount)
			t.Setenv("COMMUNITY_CREATION_LIMIT_INSTANCE_HOUR", test.perInstance)
			cfg, err := Load()
			require.NoError(t, err)
			require.NoError(t, cfg.Validate())
			assert.Equal(t, test.want, cfg.Instance.CommunityCreationLimits)
		})
	}
}

func TestLoadCommunityCreationLimitsRejectsInvalidSettings(t *testing.T) {
	for _, name := range []string{"COMMUNITY_CREATION_LIMIT_PER_ACCOUNT_WEEK", "COMMUNITY_CREATION_LIMIT_INSTANCE_HOUR"} {
		for _, value := range []string{"0", "-1", "abc"} {
			t.Run(name+"="+value, func(t *testing.T) {
				clearEnv(t)
				prodEnv(t)
				t.Setenv(name, value)
				cfg, err := Load()
				if err == nil {
					err = cfg.Validate()
				}
				require.Error(t, err)
				assert.ErrorContains(t, err, name)
			})
		}
	}
}

func TestClearEnvForTestClearsCommunityCreationLimits(t *testing.T) {
	names := []string{"COMMUNITY_CREATION_LIMIT_PER_ACCOUNT_WEEK", "COMMUNITY_CREATION_LIMIT_INSTANCE_HOUR"}
	for _, name := range names {
		t.Setenv(name, "9")
	}
	ClearEnvForTest(t)
	for _, name := range names {
		assert.Empty(t, os.Getenv(name), "%s must be in loadedEnvVars", name)
	}
	t.Setenv("IS_DEV_ENV", "true")
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, communities.CreationLimits{PerAccountPerWeek: 4, InstancePerHour: 100}, cfg.Instance.CommunityCreationLimits)
}
