package config

import (
	"os"
	"testing"
)

// DATABASE_SCHEMA_ACCEPT_NEWER is carried unparsed; the server compares it
// with the database version, so Load must not parse or reject it.
func TestDatabaseSchemaAcceptNewerConfig(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "numeric value", value: "122", want: "122"},
		{name: "non-numeric value", value: "banana", want: "banana"},
		{name: "unset", value: "", want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("IS_DEV_ENV", "true")
			if test.value != "" {
				t.Setenv("DATABASE_SCHEMA_ACCEPT_NEWER", test.value)
			}

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() returned unexpected error: %v", err)
			}
			if cfg.Database.AcceptNewerSchema != test.want {
				t.Errorf("Database.AcceptNewerSchema = %q, want %q", cfg.Database.AcceptNewerSchema, test.want)
			}
		})
	}
}

func TestClearEnvForTestClearsDatabaseSchemaAcceptNewer(t *testing.T) {
	t.Setenv("DATABASE_SCHEMA_ACCEPT_NEWER", "122")

	ClearEnvForTest(t)

	if got := os.Getenv("DATABASE_SCHEMA_ACCEPT_NEWER"); got != "" {
		t.Fatalf("DATABASE_SCHEMA_ACCEPT_NEWER = %q after ClearEnvForTest, want empty", got)
	}
}
