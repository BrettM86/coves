package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"

	"github.com/pressly/goose/v3"
)

// ErrDatabaseSchemaNewer reports a database schema newer than the migrations
// embedded in this binary.
var ErrDatabaseSchemaNewer = errors.New("database schema is newer than this binary")

// ErrDatabaseSchemaOverrideMismatch reports a DATABASE_SCHEMA_ACCEPT_NEWER
// value that does not match the database schema version.
var ErrDatabaseSchemaOverrideMismatch = errors.New("database schema override does not match")

// decideDatabaseSchemaCompatibility decides whether a binary whose newest
// migration is embeddedVersion may run against a database whose highest
// applied migration is databaseVersion. A database at or below the binary is
// always compatible and the override is ignored. A newer database is refused
// unless acceptNewerOverride is exactly the database version, in which case
// overrideAccepted is true so the caller can warn.
func decideDatabaseSchemaCompatibility(databaseVersion, embeddedVersion int64, acceptNewerOverride string) (overrideAccepted bool, err error) {
	if databaseVersion <= embeddedVersion {
		return false, nil
	}
	if acceptNewerOverride == "" {
		return false, fmt.Errorf(
			"%w: database schema version %d, binary's newest migration %d; this image is older than the database, deploy a newer image or set DATABASE_SCHEMA_ACCEPT_NEWER=%d to start anyway",
			ErrDatabaseSchemaNewer, databaseVersion, embeddedVersion, databaseVersion)
	}
	if acceptNewerOverride != strconv.FormatInt(databaseVersion, 10) {
		return false, fmt.Errorf(
			"%w: %w: DATABASE_SCHEMA_ACCEPT_NEWER=%q does not match database schema version %d (binary's newest migration %d)",
			ErrDatabaseSchemaNewer, ErrDatabaseSchemaOverrideMismatch, acceptNewerOverride, databaseVersion, embeddedVersion)
	}
	return true, nil
}

// highestEmbeddedMigrationVersion returns the newest migration version the
// binary carries: the highest of the SQL migration filenames at the root of
// sqlMigrations and goMigrationVersions.
func highestEmbeddedMigrationVersion(sqlMigrations fs.FS, goMigrationVersions []int64) (int64, error) {
	entries, err := fs.ReadDir(sqlMigrations, ".")
	if err != nil {
		return 0, fmt.Errorf("reading embedded SQL migrations: %w", err)
	}

	var highest int64
	for _, entry := range entries {
		if entry.IsDir() || path.Ext(entry.Name()) != ".sql" {
			continue
		}
		version, err := goose.NumericComponent(entry.Name())
		if err != nil {
			return 0, fmt.Errorf("reading version of migration %s: %w", entry.Name(), err)
		}
		highest = max(highest, version)
	}
	for _, version := range goMigrationVersions {
		highest = max(highest, version)
	}
	return highest, nil
}

// registeredGoMigrationVersions returns the versions of the Go migrations
// registered with goose's global registry. goose.CollectMigrations merges
// registered Go migrations with the SQL files under goose's base filesystem,
// so the caller must have set that base filesystem.
func registeredGoMigrationVersions() ([]int64, error) {
	collected, err := goose.CollectMigrations(".", 0, goose.MaxVersion)
	if err != nil {
		return nil, fmt.Errorf("collecting registered migrations: %w", err)
	}
	var versions []int64
	for _, migration := range collected {
		if migration.Registered {
			versions = append(versions, migration.Version)
		}
	}
	return versions, nil
}

// highestAppliedDatabaseSchemaVersion returns the highest version currently
// applied according to goose_db_version, or zero when the table does not exist
// (a database that has never been migrated) or holds no applied version. Older
// goose releases recorded a rollback as a later row for the same version_id
// with is_applied false and kept the earlier applied row (current releases
// delete the row instead), so a version counts as applied only when its latest
// row (highest id) is applied. It only reads: unlike
// goose.GetDBVersionContext it never creates the version table.
func highestAppliedDatabaseSchemaVersion(ctx context.Context, db *sql.DB) (int64, error) {
	var tableExists bool
	if err := db.QueryRowContext(ctx,
		`SELECT to_regclass('goose_db_version') IS NOT NULL`).Scan(&tableExists); err != nil {
		return 0, fmt.Errorf("checking for goose_db_version: %w", err)
	}
	if !tableExists {
		return 0, nil
	}

	var version sql.NullInt64
	if err := db.QueryRowContext(ctx,
		`SELECT MAX(version_id) FROM (
			SELECT DISTINCT ON (version_id) version_id, is_applied
			FROM goose_db_version
			ORDER BY version_id, id DESC
		) AS latest WHERE is_applied`).Scan(&version); err != nil {
		return 0, fmt.Errorf("reading highest applied schema version: %w", err)
	}
	return version.Int64, nil
}
