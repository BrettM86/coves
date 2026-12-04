package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBridgedVotePollConfigDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv("IS_DEV_ENV", "true")

	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, 5*time.Minute, cfg.Instance.BridgedVotePollInterval)
	require.Zero(t, cfg.Instance.BridgedVotePollLookback,
		"zero delegates the lookback default to the poller")
	require.Zero(t, cfg.Instance.BridgedVotePollSweepCap,
		"zero delegates the sweep-cap default to the poller")
}

func TestBridgedVotePollConfigParsesExplicitValues(t *testing.T) {
	clearEnv(t)
	t.Setenv("IS_DEV_ENV", "true")
	t.Setenv("BRIDGED_VOTE_POLL_INTERVAL", "17s")
	t.Setenv("BRIDGED_VOTE_POLL_LOOKBACK", "72h")
	t.Setenv("BRIDGED_VOTE_POLL_SWEEP_CAP", "321")

	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, 17*time.Second, cfg.Instance.BridgedVotePollInterval)
	require.Equal(t, 72*time.Hour, cfg.Instance.BridgedVotePollLookback)
	require.Equal(t, 321, cfg.Instance.BridgedVotePollSweepCap)
}

func TestBridgedVotePollConfigRejectsInvalidInterval(t *testing.T) {
	clearEnv(t)
	t.Setenv("IS_DEV_ENV", "true")
	t.Setenv("BRIDGED_VOTE_POLL_INTERVAL", "not-a-duration")

	_, err := Load()
	require.Error(t, err)
	require.Contains(t, err.Error(), "BRIDGED_VOTE_POLL_INTERVAL")
}

func TestBridgedVotePollConfigRejectsNonPositiveInterval(t *testing.T) {
	for _, value := range []string{"0s", "-5m"} {
		t.Run(value, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("IS_DEV_ENV", "true")
			t.Setenv("TRUSTED_BRIDGE_PDS_HOSTS", "https://tdpl.io")
			t.Setenv("BRIDGED_VOTE_POLL_INTERVAL", value)

			_, err := Load()
			require.Error(t, err, "zero is not a disable switch for this job; a typo must fail the boot")
			require.Contains(t, err.Error(), "BRIDGED_VOTE_POLL_INTERVAL")
		})
	}
}

func TestBridgedVotePollConfigRejectsNegativeTuning(t *testing.T) {
	t.Run("lookback", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("IS_DEV_ENV", "true")
		t.Setenv("BRIDGED_VOTE_POLL_LOOKBACK", "-1h")

		_, err := Load()
		require.Error(t, err)
		require.Contains(t, err.Error(), "BRIDGED_VOTE_POLL_LOOKBACK")
	})
	t.Run("sweep cap", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("IS_DEV_ENV", "true")
		t.Setenv("BRIDGED_VOTE_POLL_SWEEP_CAP", "-1")

		_, err := Load()
		require.Error(t, err)
		require.Contains(t, err.Error(), "BRIDGED_VOTE_POLL_SWEEP_CAP")
	})
}

func TestTrustedBridgePDSHostsValidatedAtLoad(t *testing.T) {
	t.Run("scheme and host accepted", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("IS_DEV_ENV", "true")
		t.Setenv("TRUSTED_BRIDGE_PDS_HOSTS", "https://tdpl.io, https://bridge.example:8443/")

		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, []string{"https://tdpl.io", "https://bridge.example:8443/"}, cfg.Instance.TrustedBridgePDSHosts)
	})

	invalid := map[string]string{
		"schemeless (BridgeTrust used to tolerate it)": "tdpl.io",
		"path":                          "https://tdpl.io/pds",
		"credentials":                   "https://user:secret@tdpl.io",
		"one bad entry among good ones": "https://tdpl.io,ftp://bridge.example",
	}
	for name, value := range invalid {
		t.Run(name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("IS_DEV_ENV", "true")
			t.Setenv("TRUSTED_BRIDGE_PDS_HOSTS", value)

			_, err := Load()
			require.Error(t, err, "the same list gates bridgedStats provenance, so a value one consumer would refuse must fail as config")
			require.Contains(t, err.Error(), "TRUSTED_BRIDGE_PDS_HOSTS")
		})
	}
}

func TestBridgeHostConfigErrorsNeverEchoCredentials(t *testing.T) {
	values := map[string]string{
		"credentials":                     "https://user:s3cret@tdpl.io",
		"credentials and path":            "https://user:s3cret@tdpl.io/path",
		"credentials that fail url.Parse": "https://user:s3cret@tdpl.io:%zz",
	}
	for _, variable := range []string{"TRUSTED_BRIDGE_PDS_HOSTS", "HOSTED_COMMUNITY_VOTE_BRIDGE_HOST"} {
		for name, value := range values {
			t.Run(variable+"/"+name, func(t *testing.T) {
				clearEnv(t)
				t.Setenv("IS_DEV_ENV", "true")
				t.Setenv(variable, value)

				_, err := Load()
				require.Error(t, err)
				require.Contains(t, err.Error(), variable)
				require.NotContains(t, err.Error(), "s3cret", "a startup config error must not carry a credential")
			})
		}
	}
}

func TestBridgedVotePollIntervalIsNotValidatedWithoutTrustedHosts(t *testing.T) {
	clearEnv(t)
	t.Setenv("IS_DEV_ENV", "true")
	t.Setenv("BRIDGED_VOTE_POLL_INTERVAL", "0s")

	_, err := Load()
	require.NoError(t, err, "with no trust list there is no poller to misconfigure")
}

func TestHostedCommunityVoteBridgeHostLoaded(t *testing.T) {
	clearEnv(t)
	t.Setenv("IS_DEV_ENV", "true")
	t.Setenv("HOSTED_COMMUNITY_VOTE_BRIDGE_HOST", "https://bridge.example:8443")

	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "https://bridge.example:8443", cfg.Instance.HostedCommunityVoteBridgeHost)
}

func TestHostedCommunityVoteBridgeHostRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "path", value: "https://bridge.example/pds"},
		{name: "query", value: "https://bridge.example?x=1"},
		{name: "no scheme", value: "bridge.example"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("IS_DEV_ENV", "true")
			t.Setenv("HOSTED_COMMUNITY_VOTE_BRIDGE_HOST", test.value)

			_, err := Load()
			require.Error(t, err, "the hosted bridge host is a dial target and must be scheme + host only")
			require.Contains(t, err.Error(), "HOSTED_COMMUNITY_VOTE_BRIDGE_HOST")
		})
	}
}

func TestBridgedVotePollIntervalValidatedWithOnlyHostedHost(t *testing.T) {
	for _, value := range []string{"0s", "-5m"} {
		t.Run(value, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("IS_DEV_ENV", "true")
			t.Setenv("HOSTED_COMMUNITY_VOTE_BRIDGE_HOST", "https://bridge.example")
			t.Setenv("BRIDGED_VOTE_POLL_INTERVAL", value)

			_, err := Load()
			require.Error(t, err, "the hosted setting alone runs the poller, so its interval must be positive")
			require.Contains(t, err.Error(), "BRIDGED_VOTE_POLL_INTERVAL")
		})
	}
}

func TestClearEnvClearsHostedCommunityVoteBridgeHost(t *testing.T) {
	t.Setenv("HOSTED_COMMUNITY_VOTE_BRIDGE_HOST", "https://bridge.example")
	clearEnv(t)
	t.Setenv("IS_DEV_ENV", "true")

	cfg, err := Load()
	require.NoError(t, err)
	require.Empty(t, cfg.Instance.HostedCommunityVoteBridgeHost,
		"a value in the process environment must not leak into tests that clear it")
}
