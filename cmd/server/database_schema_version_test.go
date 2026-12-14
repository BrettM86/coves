package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"Coves/internal/db/migrations"

	"github.com/pressly/goose/v3"
)

// A binary older than the database must refuse to boot unless the operator
// names the exact database version in DATABASE_SCHEMA_ACCEPT_NEWER. The
// override is ignored whenever the database is not newer.
func TestDecideDatabaseSchemaCompatibility(t *testing.T) {
	type outcome int
	const (
		compatible outcome = iota
		acceptedByOverride
		refusedNewer
		refusedOverrideMismatch
	)

	tests := []struct {
		name            string
		databaseVersion int64
		embeddedVersion int64
		override        string
		want            outcome
	}{
		{name: "database older than binary", databaseVersion: 120, embeddedVersion: 121, want: compatible},
		{name: "database equal to binary", databaseVersion: 121, embeddedVersion: 121, want: compatible},
		{name: "database newer without override", databaseVersion: 122, embeddedVersion: 121, want: refusedNewer},
		{name: "database newer with matching override", databaseVersion: 122, embeddedVersion: 121, override: "122", want: acceptedByOverride},
		{name: "database newer with lower override", databaseVersion: 122, embeddedVersion: 121, override: "121", want: refusedOverrideMismatch},
		{name: "database newer with higher override", databaseVersion: 122, embeddedVersion: 121, override: "123", want: refusedOverrideMismatch},
		{name: "database newer with non-numeric override", databaseVersion: 122, embeddedVersion: 121, override: "banana", want: refusedOverrideMismatch},
		{name: "override ignored when database older", databaseVersion: 120, embeddedVersion: 121, override: "120", want: compatible},
		{name: "non-numeric override ignored when database older", databaseVersion: 120, embeddedVersion: 121, override: "banana", want: compatible},
		{name: "override ignored when database equal", databaseVersion: 121, embeddedVersion: 121, override: "121", want: compatible},
		{name: "non-numeric override ignored when database equal", databaseVersion: 121, embeddedVersion: 121, override: "banana", want: compatible},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			overrideAccepted, err := decideDatabaseSchemaCompatibility(test.databaseVersion, test.embeddedVersion, test.override)

			switch test.want {
			case compatible:
				if err != nil {
					t.Fatalf("error = %v, want nil", err)
				}
				if overrideAccepted {
					t.Fatal("overrideAccepted = true, want false: the override must be ignored when the database is not newer")
				}
			case acceptedByOverride:
				if err != nil {
					t.Fatalf("error = %v, want nil", err)
				}
				if !overrideAccepted {
					t.Fatal("overrideAccepted = false, want true so the caller can warn")
				}
			case refusedNewer, refusedOverrideMismatch:
				if err == nil {
					t.Fatal("error = nil, want a refusal")
				}
				if overrideAccepted {
					t.Error("overrideAccepted = true on a refusal")
				}
				if !errors.Is(err, ErrDatabaseSchemaNewer) {
					t.Errorf("errors.Is(err, ErrDatabaseSchemaNewer) = false for %v", err)
				}
				message := strings.ToLower(err.Error())
				if test.want == refusedNewer {
					if errors.Is(err, ErrDatabaseSchemaOverrideMismatch) {
						t.Errorf("refusal without an override must not be an override mismatch: %v", err)
					}
					for _, want := range []string{"122", "121", "older than the database"} {
						if !strings.Contains(message, want) {
							t.Errorf("error %q does not contain %q", err.Error(), want)
						}
					}
				} else {
					if !errors.Is(err, ErrDatabaseSchemaOverrideMismatch) {
						t.Errorf("errors.Is(err, ErrDatabaseSchemaOverrideMismatch) = false for %v", err)
					}
					for _, want := range []string{"122", "override", "does not match"} {
						if !strings.Contains(message, want) {
							t.Errorf("error %q does not contain %q", err.Error(), want)
						}
					}
				}
			}
		})
	}
}

// The binary's schema version is the highest of every migration it carries:
// SQL files in the embedded filesystem and Go migrations registered in code.
func TestHighestEmbeddedMigrationVersion(t *testing.T) {
	sqlMigrations := fstest.MapFS{
		"001_create_users.sql":        {Data: []byte("-- +goose Up\n")},
		"064_add_index.sql":           {Data: []byte("-- +goose Up\n")},
		"121_communities_hosting.sql": {Data: []byte("-- +goose Up\n")},
	}

	tests := []struct {
		name                string
		goMigrationVersions []int64
		want                int64
	}{
		{name: "Go migration above every SQL migration", goMigrationVersions: []int64{62, 130}, want: 130},
		{name: "SQL migration above every Go migration", goMigrationVersions: []int64{62, 78}, want: 121},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := highestEmbeddedMigrationVersion(sqlMigrations, test.goMigrationVersions)
			if err != nil {
				t.Fatalf("highestEmbeddedMigrationVersion error = %v", err)
			}
			if got != test.want {
				t.Fatalf("highestEmbeddedMigrationVersion = %d, want %d", got, test.want)
			}
		})
	}
}

// The Go migrations registered in code must reach the binary's schema version.
// registeredGoMigrationVersions must return exactly the Go migrations, not the
// SQL-only versions such as 121. When you add a Go migration under
// internal/db/migrations, add its version to this list. Not parallel: goose's
// base filesystem is global state.
func TestRegisteredGoMigrationVersions(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	t.Cleanup(func() { goose.SetBaseFS(nil) })

	got, err := registeredGoMigrationVersions()
	if err != nil {
		t.Fatalf("registeredGoMigrationVersions error = %v", err)
	}

	want := []int64{62, 63, 64, 65, 78}
	sorted := slices.Clone(got)
	slices.Sort(sorted)
	if !slices.Equal(sorted, want) {
		t.Fatalf("registeredGoMigrationVersions = %v, want the Go migrations %v", got, want)
	}
}
