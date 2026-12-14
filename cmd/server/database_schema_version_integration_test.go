//go:build integration

package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"Coves/internal/config"
	"Coves/internal/crypto/credentialcipher"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const schemaVersionLegacyCredentialVersion = byte(0xc3)

// A binary older than the database must refuse before it touches anything:
// the legacy credential pass and goose both write, and an older binary's
// idea of the schema is wrong for a newer database.
func TestRunMigrationsRefusesDatabaseSchemaNewerThanBinary(t *testing.T) {
	ctx := t.Context()
	db, cfg := schemaVersionDatabase(t)
	highestApplied := schemaVersionHighestApplied(t, db)
	newerVersion := highestApplied + 1
	schemaVersionInsertGooseRow(t, db, newerVersion, true)

	cipher := schemaVersionCipher(t)
	did := schemaVersionSeedLegacyCommunityPassword(t, db, "schema newer password")
	credentialBefore := schemaVersionCommunityPassword(t, db, did)
	gooseRowsBefore := schemaVersionGooseRows(t, db)

	err := runMigrations(ctx, cfg, cipher, false)

	require.Error(t, err, "runMigrations must refuse a database schema newer than the binary")
	assert.True(t, errors.Is(err, ErrDatabaseSchemaNewer), "errors.Is(err, ErrDatabaseSchemaNewer) = false for %v", err)
	assert.Contains(t, err.Error(), strconv.FormatInt(newerVersion, 10), "error must name the database version")
	assert.Contains(t, err.Error(), strconv.FormatInt(highestApplied, 10), "error must name the binary's version")
	assert.Equal(t, credentialBefore, schemaVersionCommunityPassword(t, db, did),
		"the legacy credential must not be rewritten before the refusal")
	assert.Equal(t, gooseRowsBefore, schemaVersionGooseRows(t, db), "goose_db_version must be unchanged")
}

// The version that counts is the highest applied one, not the latest row,
// and an unapplied row does not count at all.
func TestRunMigrationsReadsHighestAppliedSchemaVersion(t *testing.T) {
	tests := []struct {
		name        string
		seed        func(t *testing.T, db *sql.DB, highestApplied int64)
		wantRefused bool
	}{
		{
			name: "newer applied row inserted before an older applied row",
			seed: func(t *testing.T, db *sql.DB, highestApplied int64) {
				schemaVersionInsertGooseRow(t, db, highestApplied+1, true)
				schemaVersionInsertGooseRow(t, db, highestApplied, true)
			},
			wantRefused: true,
		},
		{
			name: "newer unapplied row",
			seed: func(t *testing.T, db *sql.DB, highestApplied int64) {
				schemaVersionInsertGooseRow(t, db, highestApplied+1, false)
			},
			wantRefused: false,
		},
		{
			// Older goose releases recorded a rollback as a later unapplied
			// row for the same version and kept the applied row (current
			// releases delete it). The latest row decides.
			name: "newer version applied then rolled back",
			seed: func(t *testing.T, db *sql.DB, highestApplied int64) {
				schemaVersionInsertGooseRow(t, db, highestApplied+1, true)
				schemaVersionInsertGooseRow(t, db, highestApplied+1, false)
			},
			wantRefused: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, cfg := schemaVersionDatabase(t)
			highestApplied := schemaVersionHighestApplied(t, db)
			test.seed(t, db, highestApplied)

			err := runMigrations(t.Context(), cfg, schemaVersionCipher(t), false)

			if !test.wantRefused {
				require.NoError(t, err)
				return
			}
			require.Error(t, err, "runMigrations must refuse while an applied newer version exists")
			assert.True(t, errors.Is(err, ErrDatabaseSchemaNewer), "errors.Is(err, ErrDatabaseSchemaNewer) = false for %v", err)
			assert.Contains(t, err.Error(), strconv.FormatInt(highestApplied+1, 10))
		})
	}
}

// An operator who names the database's exact version accepts the risk; boot
// proceeds, including the legacy credential pass, and logs a warning.
func TestRunMigrationsAcceptsNewerSchemaWithMatchingOverride(t *testing.T) {
	ctx := t.Context()
	db, cfg := schemaVersionDatabase(t)
	highestApplied := schemaVersionHighestApplied(t, db)
	newerVersion := highestApplied + 1
	schemaVersionInsertGooseRow(t, db, newerVersion, true)
	cfg.AcceptNewerSchema = strconv.FormatInt(newerVersion, 10)

	cipher := schemaVersionCipher(t)
	password := "schema override password"
	did := schemaVersionSeedLegacyCommunityPassword(t, db, password)

	var logOutput bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logOutput, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	err := runMigrations(ctx, cfg, cipher, false)

	require.NoError(t, err)
	ciphertext := schemaVersionCommunityPassword(t, db, did)
	require.NotEmpty(t, ciphertext)
	assert.NotEqual(t, schemaVersionLegacyCredentialVersion, ciphertext[0], "the legacy credential must be re-encrypted")
	plaintext, err := cipher.Decrypt(ciphertext, "communities.pds_password_encrypted:"+did)
	require.NoError(t, err)
	assert.Equal(t, password, plaintext)

	warned := false
	for _, line := range strings.Split(logOutput.String(), "\n") {
		if strings.Contains(line, "level=WARN") &&
			strings.Contains(line, strconv.FormatInt(newerVersion, 10)) &&
			strings.Contains(line, strconv.FormatInt(highestApplied, 10)) {
			warned = true
		}
	}
	assert.True(t, warned, "want a WARN log naming versions %d and %d; got:\n%s",
		newerVersion, highestApplied, logOutput.String())
}

// A database that has never been migrated has no goose_db_version table. The
// version check must not fail on it, and must not stop goose from creating
// the schema.
func TestRunMigrationsMigratesDatabaseWithoutVersionTable(t *testing.T) {
	ctx := t.Context()
	db, cfg := schemaVersionDatabase(t)
	_, err := db.ExecContext(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	require.NoError(t, err)
	require.False(t, schemaVersionTableExists(t, db, "goose_db_version"),
		"precondition: goose_db_version must not exist")

	require.NoError(t, runMigrations(ctx, cfg, schemaVersionCipher(t), false))

	for _, table := range []string{"goose_db_version", "communities", "posts", "comments", "users"} {
		assert.True(t, schemaVersionTableExists(t, db, table), "table %s must exist after migrations", table)
	}
}

func schemaVersionDatabase(t *testing.T) (*sql.DB, config.DatabaseConfig) {
	t.Helper()
	db := testkit.DB(t)
	var name string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT current_database()").Scan(&name))
	return db, config.DatabaseConfig{URL: testkit.Endpoints().Postgres.URL(name)}
}

func schemaVersionCipher(t *testing.T) *credentialcipher.Cipher {
	t.Helper()
	cipher, err := credentialcipher.New(bytes.Repeat([]byte{0x71}, credentialcipher.KeySize))
	require.NoError(t, err)
	return cipher
}

func schemaVersionHighestApplied(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var version int64
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT MAX(version_id) FROM goose_db_version WHERE is_applied`).Scan(&version))
	require.Positive(t, version)
	return version
}

func schemaVersionInsertGooseRow(t *testing.T, db *sql.DB, version int64, applied bool) {
	t.Helper()
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES ($1, $2)`, version, applied)
	require.NoError(t, err)
}

type schemaVersionGooseRow struct {
	id      int64
	version int64
	applied bool
}

func schemaVersionGooseRows(t *testing.T, db *sql.DB) []schemaVersionGooseRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		`SELECT id, version_id, is_applied FROM goose_db_version ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close()
	var result []schemaVersionGooseRow
	for rows.Next() {
		var row schemaVersionGooseRow
		require.NoError(t, rows.Scan(&row.id, &row.version, &row.applied))
		result = append(result, row)
	}
	require.NoError(t, rows.Err())
	return result
}

func schemaVersionTableExists(t *testing.T, db *sql.DB, table string) bool {
	t.Helper()
	var name sql.NullString
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT to_regclass($1)::text`, table).Scan(&name))
	return name.Valid
}

// schemaVersionSeedLegacyCommunityPassword restores the pre-046 key table in
// the private clone and seals one community password with pgcrypto, the shape
// ReencryptLegacyCredentials rewrites.
func schemaVersionSeedLegacyCommunityPassword(t *testing.T, db *sql.DB, password string) string {
	t.Helper()
	ctx := context.Background()
	_, err := db.ExecContext(ctx, `
		CREATE TABLE encryption_keys (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			key_data BYTEA NOT NULL,
			created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
			rotated_at TIMESTAMP WITH TIME ZONE
		);
		INSERT INTO encryption_keys (id, key_data) VALUES (1, gen_random_bytes(32));
	`)
	require.NoError(t, err)

	id := testkit.UniqueID(t)
	did := "did:plc:" + id
	_, err = db.ExecContext(ctx, `
		INSERT INTO communities (
			did, handle, name, owner_did, created_by_did, hosted_by_did, created_at
		) VALUES ($1, $2, $3, $1, $1, $1, NOW())
	`, did, "c-schema-"+id+".coves.social", "schema-version-"+id)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		UPDATE communities SET pds_password_encrypted =
			pgp_sym_encrypt($2, (SELECT encode(key_data, 'hex') FROM encryption_keys WHERE id = 1))
		WHERE did = $1
	`, did, password)
	require.NoError(t, err)

	ciphertext := schemaVersionCommunityPassword(t, db, did)
	require.NotEmpty(t, ciphertext, "legacy seed unexpectedly stored NULL")
	require.Equal(t, schemaVersionLegacyCredentialVersion, ciphertext[0],
		"fixture must seed pgcrypto data")
	return did
}

func schemaVersionCommunityPassword(t *testing.T, db *sql.DB, did string) []byte {
	t.Helper()
	var ciphertext []byte
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT pds_password_encrypted FROM communities WHERE did = $1`, did).Scan(&ciphertext))
	return ciphertext
}
