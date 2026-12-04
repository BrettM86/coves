package config

import (
	"strings"
	"testing"
	"time"
)

// TestDSNParseErrorDoesNotLeakPassword pins that a URL-form DATABASE_URL which
// fails to parse produces an error naming the database URL as the bad input
// without echoing any part of the password. Go's *url.Error quotes the whole
// input, and its "invalid URL escape" detail quotes the offending bytes, both
// of which come from the password here.
func TestDSNParseErrorDoesNotLeakPassword(t *testing.T) {
	const password = "S3NTINEL%zz"
	databaseConfig := DatabaseConfig{
		URL:              "postgresql://user:S3NTINEL%zz@host/db",
		StatementTimeout: 5 * time.Second,
	}

	tests := []struct {
		name string
		dsn  func() (string, error)
	}{
		{name: "AppDSN", dsn: databaseConfig.AppDSN},
		{name: "MigrationDSN", dsn: databaseConfig.MigrationDSN},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.dsn()
			if err == nil {
				t.Fatalf("%s returned no error for an unparseable database URL", tt.name)
			}
			message := err.Error()

			// Every longer substring contains a 3-byte one, so checking each
			// 3-byte window covers all fragments of length 3 or more.
			for start := 0; start+3 <= len(password); start++ {
				fragment := password[start : start+3]
				if strings.Contains(message, fragment) {
					t.Errorf("%s error leaks password fragment %q: %q", tt.name, fragment, message)
				}
			}

			if !strings.Contains(message, "database URL") {
				t.Errorf("%s error does not name the database URL as the failing input: %q", tt.name, message)
			}
		})
	}
}
