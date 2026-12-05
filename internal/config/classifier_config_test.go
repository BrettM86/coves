package config

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const classifierTestToken = "cf-workers-ai-token-SENTINEL-5b2e"

// classifierEnv blanks every classifier variable so the developer's shell
// cannot leak into a case, then applies the given values.
func classifierEnv(t *testing.T, values map[string]string) {
	t.Helper()
	clearEnv(t)
	t.Setenv("IS_DEV_ENV", "true")
	for _, name := range []string{
		"CLASSIFIER_ENABLED", "CLOUDFLARE_ACCOUNT_ID", "CLOUDFLARE_WORKERS_AI_API_TOKEN",
		"CLASSIFIER_TEXT_MODEL_ID", "CLASSIFIER_IMAGE_MODEL_ID", "CLASSIFIER_DAILY_REQUEST_CAP",
		"CLASSIFIER_WORKER_INTERVAL", "CLASSIFIER_CONCURRENCY", "CLASSIFIER_TEXT_CHAR_LIMIT",
		"CLASSIFIER_ATTEMPT_LIMIT", "CLASSIFIER_RETRY_BASE_DELAY", "CLASSIFIER_PENDING_DEFERRAL",
		"CLASSIFIER_SCORE_ALERTS", "CLASSIFIER_SCORE_ALERT_ATTEMPT_LIMIT", "CLASSIFIER_SCORE_ALERT_RETRY_BASE_DELAY",
		"CLASSIFIER_SCORE_ALERT_SWEEP_INTERVAL", "CLASSIFIER_TEXT_MAX_AGE_DAYS", "CLASSIFIER_IMAGE_MAX_AGE_DAYS",
		"CLASSIFIER_CLOSED_JOB_RETENTION_DAYS",
	} {
		t.Setenv(name, "")
	}
	for name, value := range values {
		t.Setenv(name, value)
	}
}

// TestLoadClassifierConfig pins the classifier settings: credentials are
// required only when enabled, the defaults, and token redaction (B5).
func TestLoadClassifierConfig(t *testing.T) {
	t.Run("enabled without token names the token key", func(t *testing.T) {
		classifierEnv(t, map[string]string{
			"CLASSIFIER_ENABLED":    "true",
			"CLOUDFLARE_ACCOUNT_ID": "acct-123",
		})
		_, err := Load()
		require.Error(t, err)
		assert.ErrorContains(t, err, "CLOUDFLARE_WORKERS_AI_API_TOKEN")
	})

	t.Run("enabled without account ID names the account key", func(t *testing.T) {
		classifierEnv(t, map[string]string{
			"CLASSIFIER_ENABLED":              "true",
			"CLOUDFLARE_WORKERS_AI_API_TOKEN": classifierTestToken,
		})
		_, err := Load()
		require.Error(t, err)
		assert.ErrorContains(t, err, "CLOUDFLARE_ACCOUNT_ID")
		assert.NotContains(t, err.Error(), classifierTestToken)
	})

	t.Run("disabled needs nothing", func(t *testing.T) {
		classifierEnv(t, nil)
		cfg, err := Load()
		require.NoError(t, err)
		assert.False(t, cfg.Classifier.Enabled)
	})

	t.Run("enabled with credentials loads the defaults", func(t *testing.T) {
		classifierEnv(t, map[string]string{
			"CLASSIFIER_ENABLED":              "true",
			"CLOUDFLARE_ACCOUNT_ID":           "acct-123",
			"CLOUDFLARE_WORKERS_AI_API_TOKEN": classifierTestToken,
		})
		cfg, err := Load()
		require.NoError(t, err)
		assert.Equal(t, ClassifierConfig{
			Enabled:         true,
			AccountID:       "acct-123",
			APIToken:        classifierTestToken,
			TextModelID:     "@cf/cloudflare/clef-flash",
			ImageModelID:    "@cf/cloudflare/clef",
			DailyRequestCap: 5000,
			WorkerInterval:  30 * time.Second,
			Concurrency:     2,
			TextCharLimit:   8000,
			AttemptLimit:    5,
			RetryBaseDelay:  time.Minute,
			PendingDeferral: 10 * time.Minute,

			ScoreAlerts:              "sexual_minors:0.3",
			ScoreAlertAttemptLimit:   8,
			ScoreAlertRetryBaseDelay: time.Minute,
			ScoreAlertSweepInterval:  5 * time.Minute,

			TextMaxAgeDays:         7,
			ImageMaxAgeDays:        0,
			ClosedJobRetentionDays: 30,
		}, cfg.Classifier)

		assert.NotContains(t, fmt.Sprintf("%v", cfg), classifierTestToken)
		assert.NotContains(t, fmt.Sprintf("%+v", cfg), classifierTestToken)
	})

	for _, key := range []string{
		"CLASSIFIER_DAILY_REQUEST_CAP",
		"CLASSIFIER_RETRY_BASE_DELAY",
		"CLASSIFIER_PENDING_DEFERRAL",
	} {
		t.Run("enabled with "+key+" set to 0 names the key", func(t *testing.T) {
			zero := "0"
			if key != "CLASSIFIER_DAILY_REQUEST_CAP" {
				zero = "0s"
			}
			classifierEnv(t, map[string]string{
				"CLASSIFIER_ENABLED":              "true",
				"CLOUDFLARE_ACCOUNT_ID":           "acct-123",
				"CLOUDFLARE_WORKERS_AI_API_TOKEN": classifierTestToken,
				key:                               zero,
			})
			_, err := Load()
			require.Error(t, err)
			assert.ErrorContains(t, err, key+" must be greater than 0")
			assert.NotContains(t, err.Error(), classifierTestToken)
		})
	}
}

// classifierEnabledEnv is the enabled classifier with credentials plus values.
func classifierEnabledEnv(t *testing.T, values map[string]string) {
	t.Helper()
	enabled := map[string]string{
		"CLASSIFIER_ENABLED":              "true",
		"CLOUDFLARE_ACCOUNT_ID":           "acct-123",
		"CLOUDFLARE_WORKERS_AI_API_TOKEN": classifierTestToken,
	}
	for name, value := range values {
		enabled[name] = value
	}
	classifierEnv(t, enabled)
}

// TestLoadClassifierAgeLimits pins the enqueue age limits: the text-only limit
// defaults to 7 days and the image limit to 0 (no limit); explicit values,
// including 0 to disable, load with the classifier enabled; a negative value
// fails naming the variable (A2).
func TestLoadClassifierAgeLimits(t *testing.T) {
	cases := []struct {
		name      string
		values    map[string]string
		wantText  int
		wantImage int
	}{
		{"unset loads the defaults", nil, 7, 0},
		{"explicit zeros disable both", map[string]string{
			"CLASSIFIER_TEXT_MAX_AGE_DAYS": "0", "CLASSIFIER_IMAGE_MAX_AGE_DAYS": "0",
		}, 0, 0},
		{"explicit values", map[string]string{
			"CLASSIFIER_TEXT_MAX_AGE_DAYS": "14", "CLASSIFIER_IMAGE_MAX_AGE_DAYS": "30",
		}, 14, 30},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			classifierEnabledEnv(t, tc.values)
			cfg, err := Load()
			require.NoError(t, err)
			assert.Equal(t, tc.wantText, cfg.Classifier.TextMaxAgeDays)
			assert.Equal(t, tc.wantImage, cfg.Classifier.ImageMaxAgeDays)
		})
	}

	for _, key := range []string{"CLASSIFIER_TEXT_MAX_AGE_DAYS", "CLASSIFIER_IMAGE_MAX_AGE_DAYS"} {
		t.Run(key+" negative names the key", func(t *testing.T) {
			classifierEnabledEnv(t, map[string]string{key: "-1"})
			_, err := Load()
			require.Error(t, err)
			assert.ErrorContains(t, err, key)
			assert.NotContains(t, err.Error(), classifierTestToken)
		})
	}
}

func TestClearEnvForTestClearsClassifierAgeLimits(t *testing.T) {
	names := []string{"CLASSIFIER_TEXT_MAX_AGE_DAYS", "CLASSIFIER_IMAGE_MAX_AGE_DAYS"}
	for _, name := range names {
		t.Setenv(name, "3")
	}
	ClearEnvForTest(t)
	for _, name := range names {
		assert.Empty(t, os.Getenv(name), "%s must be in loadedEnvVars", name)
	}
}

// TestLoadClassifierAutoLabelConfig: CLASSIFIER_AUTO_LABEL_ENABLED defaults
// to off, and turning it on without LABEL_SIGNING_KEY fails startup, since an
// automatic label must be signed and published.
func TestLoadClassifierAutoLabelConfig(t *testing.T) {
	enabledClassifier := map[string]string{
		"CLASSIFIER_ENABLED":              "true",
		"CLOUDFLARE_ACCOUNT_ID":           "acct-123",
		"CLOUDFLARE_WORKERS_AI_API_TOKEN": classifierTestToken,
		"CLASSIFIER_AUTO_LABEL_ENABLED":   "",
	}
	with := func(extra map[string]string) map[string]string {
		values := map[string]string{}
		for name, value := range enabledClassifier {
			values[name] = value
		}
		for name, value := range extra {
			values[name] = value
		}
		return values
	}

	t.Run("enabled without a signing key fails", func(t *testing.T) {
		classifierEnv(t, with(map[string]string{"CLASSIFIER_AUTO_LABEL_ENABLED": "true"}))
		_, err := Load()
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrAutoLabelRequiresSigningKey)
	})

	t.Run("enabled with a signing key loads", func(t *testing.T) {
		classifierEnv(t, with(map[string]string{
			"CLASSIFIER_AUTO_LABEL_ENABLED": "true",
			"LABEL_SIGNING_KEY":             labelSigningKeyPrivateMultibase,
			"SERVER_ATPROTO_PUBLIC_KEY":     instanceAtprotoPublicMultibase,
		}))
		cfg, err := Load()
		require.NoError(t, err)
		assert.True(t, cfg.Classifier.AutoLabelEnabled)
	})

	t.Run("unset is off", func(t *testing.T) {
		classifierEnv(t, with(nil))
		cfg, err := Load()
		require.NoError(t, err)
		assert.False(t, cfg.Classifier.AutoLabelEnabled)
	})
}

// TestLoadClassifierClosedJobRetention pins CLASSIFIER_CLOSED_JOB_RETENTION_DAYS
// (P3): 30 days by default, 0 disables the prune and loads, an explicit value
// loads, and a negative value fails naming the variable.
func TestLoadClassifierClosedJobRetention(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"unset loads the default", "", 30},
		{"zero disables the prune", "0", 0},
		{"explicit value", "14", 14},
		{"the 100-year ceiling loads", "36500", 36500},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			classifierEnabledEnv(t, map[string]string{"CLASSIFIER_CLOSED_JOB_RETENTION_DAYS": tc.raw})
			cfg, err := Load()
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.Classifier.ClosedJobRetentionDays)
		})
	}

	t.Run("above the 100-year ceiling names the key", func(t *testing.T) {
		// A larger value overflows the retention Duration, whose cutoff
		// would then reach recent rows (F2).
		classifierEnabledEnv(t, map[string]string{"CLASSIFIER_CLOSED_JOB_RETENTION_DAYS": "36501"})
		_, err := Load()
		require.Error(t, err)
		assert.ErrorContains(t, err, "CLASSIFIER_CLOSED_JOB_RETENTION_DAYS")
		assert.NotContains(t, err.Error(), classifierTestToken)
	})

	t.Run("negative names the key", func(t *testing.T) {
		classifierEnabledEnv(t, map[string]string{"CLASSIFIER_CLOSED_JOB_RETENTION_DAYS": "-1"})
		_, err := Load()
		require.Error(t, err)
		assert.ErrorContains(t, err, "CLASSIFIER_CLOSED_JOB_RETENTION_DAYS")
		assert.NotContains(t, err.Error(), classifierTestToken)
	})
}

func TestClearEnvForTestClearsClassifierClosedJobRetention(t *testing.T) {
	t.Setenv("CLASSIFIER_CLOSED_JOB_RETENTION_DAYS", "3")
	ClearEnvForTest(t)
	assert.Empty(t, os.Getenv("CLASSIFIER_CLOSED_JOB_RETENTION_DAYS"), "CLASSIFIER_CLOSED_JOB_RETENTION_DAYS must be in loadedEnvVars")
}

// TestLoadClassifierPolicyFile pins CLASSIFIER_POLICY_FILE: its value is the
// classifier policy file path, and unset leaves it empty so the embedded
// public default policy is used.
func TestLoadClassifierPolicyFile(t *testing.T) {
	t.Run("set gives the path", func(t *testing.T) {
		classifierEnabledEnv(t, map[string]string{"CLASSIFIER_POLICY_FILE": "/x/policy.json"})
		cfg, err := Load()
		require.NoError(t, err)
		assert.Equal(t, "/x/policy.json", cfg.Classifier.PolicyFile)
	})

	t.Run("unset is empty", func(t *testing.T) {
		classifierEnabledEnv(t, map[string]string{"CLASSIFIER_POLICY_FILE": ""})
		cfg, err := Load()
		require.NoError(t, err)
		assert.Equal(t, "", cfg.Classifier.PolicyFile)
	})
}

func TestClearEnvForTestClearsClassifierPolicyFile(t *testing.T) {
	t.Setenv("CLASSIFIER_POLICY_FILE", "/x/policy.json")
	ClearEnvForTest(t)
	assert.Empty(t, os.Getenv("CLASSIFIER_POLICY_FILE"), "CLASSIFIER_POLICY_FILE must be in loadedEnvVars")
}
