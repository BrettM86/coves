//go:build integration

package oauth

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// insertUnexpiredSessionForCodeCleanup inserts an oauth_sessions row that
// expires a day from now, so session-expiry cleanup can never remove it.
func insertUnexpiredSessionForCodeCleanup(t *testing.T, db *sql.DB, did, sessionID string) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO oauth_sessions (
			did, session_id, handle, pds_url, host_url,
			access_token, refresh_token,
			dpop_private_key_multibase, auth_server_iss,
			auth_server_token_endpoint, scopes,
			expires_at, created_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7,
			$8, $9,
			$10, $11,
			NOW() + INTERVAL '1 day', NOW()
		)
	`, did, sessionID, "test.handle", "https://pds.example.com", "https://pds.example.com",
		"access_token", "refresh_token",
		"z6MkpTHR8VNsBxYAAWHut2Geadd9jSwuBV8xRoAnwWsdvktH", "https://auth.example.com",
		"https://auth.example.com/oauth/token", `{"atproto"}`)
	require.NoError(t, err)
}

func saveMobileCodeForCleanup(t *testing.T, store *PostgresOAuthStore, codeHash, did, sessionID string, expiresAt time.Time) {
	t.Helper()
	require.NoError(t, store.SaveMobileAuthCode(context.Background(), codeHash, MobileAuthCode{
		DID:           did,
		SessionID:     sessionID,
		Handle:        "test.handle",
		CodeChallenge: "challenge",
		ExpiresAt:     expiresAt,
	}))
}

func countMobileCodesByHash(t *testing.T, db *sql.DB, codeHash string) int {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM oauth_mobile_codes WHERE code_hash = $1`, codeHash).Scan(&count))
	return count
}

func countSessions(t *testing.T, db *sql.DB, did, sessionID string) int {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM oauth_sessions WHERE did = $1 AND session_id = $2`, did, sessionID).Scan(&count))
	return count
}

func newCodeCleanupStore(t *testing.T) (*sql.DB, *PostgresOAuthStore) {
	t.Helper()
	db := testkit.DB(t)
	store, ok := NewPostgresOAuthStore(db, 0).(*PostgresOAuthStore)
	require.True(t, ok, "store should be *PostgresOAuthStore")
	return db, store
}

// B1: an expired code is deleted together with the session it names; an
// expired code whose session is already gone is still deleted.
func TestPostgresOAuthStore_CleanupExpiredMobileCodes_DeletesExpiredCodeAndItsSession(t *testing.T) {
	t.Parallel()
	db, store := newCodeCleanupStore(t)

	insertUnexpiredSessionForCodeCleanup(t, db, "did:plc:mcodeclean1a", "s1")
	saveMobileCodeForCleanup(t, store, "hash-expired-with-session", "did:plc:mcodeclean1a", "s1", time.Now().Add(-2*time.Hour))

	count, err := store.CleanupExpiredMobileCodes(context.Background())
	require.NoError(t, err)

	require.Equal(t, int64(1), count, "one expired code row deleted")
	require.Equal(t, 0, countMobileCodesByHash(t, db, "hash-expired-with-session"), "expired code row must be gone")
	require.Equal(t, 0, countSessions(t, db, "did:plc:mcodeclean1a", "s1"), "session named by the expired code must be gone")
}

func TestPostgresOAuthStore_CleanupExpiredMobileCodes_DeletesExpiredCodeWithoutSession(t *testing.T) {
	t.Parallel()
	db, store := newCodeCleanupStore(t)

	saveMobileCodeForCleanup(t, store, "hash-expired-no-session", "did:plc:mcodeclean1b", "s1", time.Now().Add(-2*time.Hour))

	count, err := store.CleanupExpiredMobileCodes(context.Background())
	require.NoError(t, err)

	require.Equal(t, int64(1), count, "one expired code row deleted")
	require.Equal(t, 0, countMobileCodesByHash(t, db, "hash-expired-no-session"), "expired code row must be gone")
}

// B2: an unexpired code and its session are left alone.
func TestPostgresOAuthStore_CleanupExpiredMobileCodes_KeepsUnexpiredCodeAndSession(t *testing.T) {
	t.Parallel()
	db, store := newCodeCleanupStore(t)

	insertUnexpiredSessionForCodeCleanup(t, db, "did:plc:mcodeclean2a", "s1")
	saveMobileCodeForCleanup(t, store, "hash-unexpired", "did:plc:mcodeclean2a", "s1", time.Now().Add(2*time.Hour))

	count, err := store.CleanupExpiredMobileCodes(context.Background())
	require.NoError(t, err)

	require.Equal(t, int64(0), count, "no code rows deleted")
	require.Equal(t, 1, countMobileCodesByHash(t, db, "hash-unexpired"), "unexpired code row must remain")
	require.Equal(t, 1, countSessions(t, db, "did:plc:mcodeclean2a", "s1"), "session of an unexpired code must remain")
}

// B3: only the exact (did, session_id) pair the expired code names is
// deleted; a different session of the same DID and the same session ID under
// another DID survive.
func TestPostgresOAuthStore_CleanupExpiredMobileCodes_DeletesOnlyTheNamedSession(t *testing.T) {
	t.Parallel()
	db, store := newCodeCleanupStore(t)

	insertUnexpiredSessionForCodeCleanup(t, db, "did:plc:mcodeclean3a", "s1")
	insertUnexpiredSessionForCodeCleanup(t, db, "did:plc:mcodeclean3a", "s2")
	insertUnexpiredSessionForCodeCleanup(t, db, "did:plc:mcodeclean3b", "s1")
	saveMobileCodeForCleanup(t, store, "hash-expired-scoped", "did:plc:mcodeclean3a", "s1", time.Now().Add(-2*time.Hour))

	_, err := store.CleanupExpiredMobileCodes(context.Background())
	require.NoError(t, err)

	require.Equal(t, 0, countSessions(t, db, "did:plc:mcodeclean3a", "s1"), "named session must be gone")
	require.Equal(t, 1, countSessions(t, db, "did:plc:mcodeclean3a", "s2"), "other session of the same DID must remain")
	require.Equal(t, 1, countSessions(t, db, "did:plc:mcodeclean3b", "s1"), "same session ID under another DID must remain")
}
