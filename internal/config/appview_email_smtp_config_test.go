package config

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const appViewSMTPTestPassword = "smtp-pass-SENTINEL-4c1d"

// B4: APPVIEW_EMAIL_SMTP_URL and APPVIEW_EMAIL_FROM_ADDRESS are set together
// or not at all.
func TestLoadAppViewEmailSMTP(t *testing.T) {
	const (
		smtpURL = "smtp://relay-user:" + appViewSMTPTestPassword + "@mail.example.test:587?requireTLS=true"
		from    = "no-reply@coves.test"
	)
	for _, mode := range []string{"dev", "production"} {
		for _, test := range []struct {
			name, smtpURL, from string
			wantErr             bool
		}{
			{name: "neither"},
			{name: "URL only", smtpURL: smtpURL, wantErr: true},
			{name: "from address only", from: from, wantErr: true},
			{name: "both", smtpURL: smtpURL, from: from},
		} {
			t.Run(mode+"/"+test.name, func(t *testing.T) {
				clearEnv(t)
				if mode == "production" {
					prodEnv(t)
					t.Setenv("ALLOW_UNPROXIED_MEDIA", "true")
				} else {
					t.Setenv("IS_DEV_ENV", "true")
				}
				t.Setenv("APPVIEW_EMAIL_SMTP_URL", test.smtpURL)
				t.Setenv("APPVIEW_EMAIL_FROM_ADDRESS", test.from)

				cfg, err := Load()
				if test.wantErr {
					require.Error(t, err)
					assert.ErrorContains(t, err, "APPVIEW_EMAIL_SMTP_URL")
					assert.ErrorContains(t, err, "APPVIEW_EMAIL_FROM_ADDRESS")
					assert.NotContains(t, err.Error(), appViewSMTPTestPassword)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, test.smtpURL, cfg.Signup.EmailSMTPURL)
				assert.Equal(t, test.from, cfg.Signup.EmailFromAddress)
			})
		}
	}
}

func TestClearEnvForTestClearsAppViewEmailSMTPSettings(t *testing.T) {
	names := []string{"APPVIEW_EMAIL_SMTP_URL", "APPVIEW_EMAIL_FROM_ADDRESS"}
	for _, name := range names {
		t.Setenv(name, "set")
	}
	ClearEnvForTest(t)
	for _, name := range names {
		assert.Empty(t, os.Getenv(name), "%s must be in loadedEnvVars", name)
	}
}
