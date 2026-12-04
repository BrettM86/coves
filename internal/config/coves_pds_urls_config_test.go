package config

// coves:allow-public-host-file: the matcher's negative case is a URL of another real PDS host; the production compose file names the Coves PDS's own public origins, and these strings are parsed, never dialled.
// coves:allow-host-literal-file: this file tests the PDS_URL/PDS_ADDITIONAL_URLS origin matcher, and every host:port here is a matcher INPUT — the dev PDS is localhost:3001 and the port-mismatch case needs a second literal port — compared as a string and never dialled.

import (
	"os"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// loadCovesPDSConfig loads a dev configuration whose PDS is reached at pdsURL
// and, additionally, at the comma-separated additionalURLs ("" leaves the
// list empty).
func loadCovesPDSConfig(t *testing.T, pdsURL, additionalURLs string) PDSConfig {
	t.Helper()
	ClearEnvForTest(t)
	t.Setenv("IS_DEV_ENV", "true")
	t.Setenv("PDS_URL", pdsURL)
	t.Setenv("PDS_ADDITIONAL_URLS", additionalURLs)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	return cfg.PDS
}

func TestPDSConfig_IsCovesPDS(t *testing.T) {
	tests := []struct {
		name           string
		additionalURLs string
		rawURL         string
		want           bool
	}{
		{"additional URL", "https://pds.coves.me", "https://pds.coves.me", true},
		{"additional URL with upper-case host and trailing slash", "https://pds.coves.me", "https://PDS.coves.me/", true},
		{"primary URL", "https://pds.coves.me", "https://coves.me", true},
		{"additional URL with explicit default port", "https://pds.coves.me", "https://pds.coves.me:443", true},
		{"another PDS", "https://pds.coves.me", "https://bsky.social", false},
		{"additional host over plain http", "https://pds.coves.me", "http://pds.coves.me", false},
		{"additional host as a prefix of another domain", "https://pds.coves.me", "https://pds.coves.me.evil.example", false},
		{"first of two additional URLs", "https://pds.coves.me,https://other.example", "https://pds.coves.me", true},
		{"second of two additional URLs", "https://pds.coves.me,https://other.example", "https://other.example", true},
		{"primary URL with no additional URLs", "", "https://coves.me", true},
		{"former additional URL with no additional URLs", "", "https://pds.coves.me", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pds := loadCovesPDSConfig(t, "https://coves.me", tc.additionalURLs)
			if got := pds.IsCovesPDS(tc.rawURL); got != tc.want {
				t.Errorf("PDS_URL=https://coves.me PDS_ADDITIONAL_URLS=%q: IsCovesPDS(%q) = %v, want %v",
					tc.additionalURLs, tc.rawURL, got, tc.want)
			}
		})
	}
}

// A non-default port is part of the origin: the local dev PDS on :3001 must
// not match a different port on the same host.
func TestPDSConfig_IsCovesPDS_NonDefaultPort(t *testing.T) {
	tests := []struct {
		rawURL string
		want   bool
	}{
		{"http://localhost:3001", true},
		{"http://localhost:3011", false},
	}
	for _, tc := range tests {
		t.Run(tc.rawURL, func(t *testing.T) {
			pds := loadCovesPDSConfig(t, "http://localhost:3001", "")
			if got := pds.IsCovesPDS(tc.rawURL); got != tc.want {
				t.Errorf("PDS_URL=http://localhost:3001: IsCovesPDS(%q) = %v, want %v", tc.rawURL, got, tc.want)
			}
		})
	}
}

func TestLoad_ProductionValidatesPDSAdditionalURLs(t *testing.T) {
	rejected := []string{
		"http://pds.coves.me",
		"https://pds.coves.me/xrpc",
	}
	for _, value := range rejected {
		t.Run("rejects "+value, func(t *testing.T) {
			clearEnv(t)
			prodEnv(t)
			t.Setenv("PDS_ADDITIONAL_URLS", value)

			_, err := Load()
			if err == nil {
				t.Fatalf("Load() accepted PDS_ADDITIONAL_URLS=%q in production", value)
			}
			if !strings.Contains(err.Error(), "PDS_ADDITIONAL_URLS") {
				t.Errorf("error = %q, want it to mention PDS_ADDITIONAL_URLS", err.Error())
			}
		})
	}

	t.Run("accepts https://pds.coves.me", func(t *testing.T) {
		clearEnv(t)
		prodEnv(t)
		t.Setenv("PDS_ADDITIONAL_URLS", "https://pds.coves.me")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() rejected PDS_ADDITIONAL_URLS=https://pds.coves.me in production: %v", err)
		}
		if len(cfg.PDS.AdditionalURLs) != 1 || cfg.PDS.AdditionalURLs[0] != "https://pds.coves.me" {
			t.Errorf("PDS.AdditionalURLs = %q, want [https://pds.coves.me]", cfg.PDS.AdditionalURLs)
		}
	})
}

// The production AppView must recognise both public origins of the Coves PDS:
// the PDS_HOSTNAME origin (https://coves.me) and the pds. subdomain clients
// also reach it at.
func TestProductionComposeAppViewRecognisesBothCovesPDSURLs(t *testing.T) {
	raw, err := os.ReadFile("../../docker-compose.prod.yml")
	if err != nil {
		t.Fatalf("reading docker-compose.prod.yml: %v", err)
	}
	var compose struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatalf("parsing docker-compose.prod.yml: %v", err)
	}
	appview, ok := compose.Services["appview"]
	if !ok {
		t.Fatalf("docker-compose.prod.yml has no appview service")
	}

	pds := loadCovesPDSConfig(t, appview.Environment["PDS_URL"], appview.Environment["PDS_ADDITIONAL_URLS"])
	for _, origin := range []string{"https://coves.me", "https://pds.coves.me"} {
		if !pds.IsCovesPDS(origin) {
			t.Errorf("appview environment PDS_URL=%q PDS_ADDITIONAL_URLS=%q does not recognise %s as the Coves PDS",
				appview.Environment["PDS_URL"], appview.Environment["PDS_ADDITIONAL_URLS"], origin)
		}
	}
}
