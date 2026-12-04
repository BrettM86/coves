package config

import (
	"os"
	"testing"
)

// TestEmailDailyBudgetConfig pins APPVIEW_EMAIL_DAILY_BUDGET to
// cfg.Signup.EmailDailyBudget: unset means no AppView-triggered emails (0),
// and a value that is not a non-negative integer stops the process.
func TestEmailDailyBudgetConfig(t *testing.T) {
	t.Run("unset is zero", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("IS_DEV_ENV", "true")
		t.Setenv("APPVIEW_EMAIL_DAILY_BUDGET", "")
		if err := os.Unsetenv("APPVIEW_EMAIL_DAILY_BUDGET"); err != nil {
			t.Fatalf("unsetting APPVIEW_EMAIL_DAILY_BUDGET: %v", err)
		}

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() returned unexpected error: %v", err)
		}
		if cfg.Signup.EmailDailyBudget != 0 {
			t.Errorf("EmailDailyBudget = %d, want 0", cfg.Signup.EmailDailyBudget)
		}
	})

	t.Run("parses an explicit budget", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("IS_DEV_ENV", "true")
		t.Setenv("APPVIEW_EMAIL_DAILY_BUDGET", "1000")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() returned unexpected error: %v", err)
		}
		if cfg.Signup.EmailDailyBudget != 1000 {
			t.Errorf("EmailDailyBudget = %d, want 1000", cfg.Signup.EmailDailyBudget)
		}
	})

	for _, value := range []string{"-1", "abc"} {
		t.Run("rejects "+value, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("IS_DEV_ENV", "true")
			t.Setenv("APPVIEW_EMAIL_DAILY_BUDGET", value)

			if _, err := Load(); err == nil {
				t.Fatalf("Load() returned nil error for APPVIEW_EMAIL_DAILY_BUDGET=%q, want an error", value)
			}
		})
	}
}
