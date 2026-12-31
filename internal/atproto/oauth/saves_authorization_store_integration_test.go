//go:build integration

package oauth

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"Coves/internal/crypto/credentialcipher"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ SavesAuthorizationStore = (*PostgresSavesAuthorizationStore)(nil)

const (
	savesStoreOwner           = syntax.DID(savesOwnerDID)
	savesStoreOrdinarySession = "ordinary-browser-session"
)

// Each phase is written by one store instance and read back by a fresh one
// over the same database, as after a process restart with no cookies.
func TestSavesAuthorizationStoreSurvivesRestartAcrossPhases(t *testing.T) {
	ctx := context.Background()
	db := testkit.DB(t)
	restart := func() *PostgresSavesAuthorizationStore {
		return NewPostgresSavesAuthorizationStore(db, credentialciphertest.Fixed())
	}
	savesStorePrepare(t, db, restart())
	request := savesStorePendingRequest(t, "saves-state-restart")
	pending := savesStoreRecord(request.State, SavesPhasePending)

	require.NoError(t, restart().SaveAuthRequestInfo(ctx, request))
	require.NoError(t, restart().SaveSavesAuthorization(ctx, pending))
	restoredRequest, err := restart().GetAuthRequestInfo(ctx, request.State)
	require.NoError(t, err)
	require.NotNil(t, restoredRequest, "pending auth request must be readable after restart")
	assert.Equal(t, request, *restoredRequest, "pending PKCE verifier, PAR nonce and DPoP key must survive restart")
	assert.Equal(t, pending, savesStoreRead(t, restart(), request.State))

	claimed := pending
	claimed.Phase = SavesPhaseExchanging
	require.NoError(t, restart().UpdateSavesAuthorization(ctx, SavesPhasePending, claimed, nil))
	assert.Equal(t, claimed, savesStoreRead(t, restart(), request.State))

	grant := savesStoreGrantSession(t, request.State)
	candidate := savesStoreCandidate(claimed, grant)
	candidate.verification, err = restart().verificationMarker(ctx)
	require.NoError(t, err)
	require.NoError(t, restart().StageSavesCandidate(ctx, candidate, grant))
	staged := savesStoreRead(t, restart(), request.State)
	assert.Positive(t, staged.verification)
	assert.False(t, staged.CheckedAt.IsZero())
	candidate.CheckedAt, candidate.observedAt, candidate.verification = staged.CheckedAt, staged.observedAt, staged.verification
	assert.Equal(t, candidate, staged, "the candidate keeps its own redemption deadline")
	assert.Equal(t, map[SavesPhase]int{SavesPhaseCandidate: 1}, savesStorePhases(t, restart()), "a candidate is listed but not active")
	restoredGrant, err := restart().GetSession(ctx, savesStoreOwner, grant.SessionID)
	require.NoError(t, err)
	require.NotNil(t, restoredGrant, "candidate grant session must be readable after restart")
	assert.Equal(t, grant, *restoredGrant)
	_, err = restart().GetAuthRequestInfo(ctx, request.State)
	assert.ErrorIs(t, err, ErrAuthRequestNotFound, "staging consumes the pending request")

	active := savesStoreActivation(candidate)
	require.NoError(t, restart().UpdateSavesAuthorization(ctx, SavesPhaseCandidate, active, func() bool { return true }))
	got := savesStoreRead(t, restart(), request.State)
	active.Action = ""
	assert.Positive(t, got.verification)
	assert.False(t, got.CheckedAt.IsZero())
	assert.False(t, got.observedAt.Before(got.CheckedAt))
	active.observedAt = got.observedAt
	assert.Equal(t, active, got)
	assert.True(t, got.ConsentedAt.Equal(time.Date(2026, 12, 20, 9, 30, 15, 123456000, time.UTC)), "consent time")
	assert.Equal(t, "saves-consent-2026-12", got.ConsentVersion)
	assert.Equal(t, int64(1), got.Generation)
	assert.Equal(t, request.State, got.GrantSessionID)
	assert.Equal(t, map[SavesPhase]int{SavesPhaseActive: 1}, savesStorePhases(t, restart()))
}

// Saves credentials are usable only through the dedicated key, and neither
// plaintext nor an encoding of it appears in any table, including the
// ordinary OAuth tables, which never receive saves material at all.
func TestSavesAuthorizationStoreKeepsRawCredentialsOutOfRows(t *testing.T) {
	ctx := context.Background()
	db := testkit.DB(t)
	store := NewPostgresSavesAuthorizationStore(db, credentialciphertest.Fixed())
	savesStorePrepare(t, db, store)
	request := savesStorePendingRequest(t, "saves-state-dump")
	require.NoError(t, store.SaveAuthRequestInfo(ctx, request))
	require.NoError(t, store.SaveSavesAuthorization(ctx, savesStoreRecord(request.State, SavesPhasePending)))
	grant := savesStoreStage(t, store, "saves-grant-dump")

	stored, err := store.GetSession(ctx, savesStoreOwner, grant.SessionID)
	require.NoError(t, err)
	require.NotNil(t, stored, "grant session must round-trip with the saves key")
	assert.Equal(t, grant.RefreshToken, stored.RefreshToken)

	otherKey, err := credentialcipher.New([]byte("saves-other-credential-key-00000"))
	require.NoError(t, err)
	wrongKey := NewPostgresSavesAuthorizationStore(db, otherKey)
	wrongGrant, err := wrongKey.GetSession(ctx, savesStoreOwner, grant.SessionID)
	assert.Error(t, err, "grant session must not open under another key")
	assert.Nil(t, wrongGrant)
	wrongRequest, err := wrongKey.GetAuthRequestInfo(ctx, request.State)
	assert.Error(t, err, "pending request must not open under another key")
	assert.Nil(t, wrongRequest)

	ordinary := NewPostgresOAuthStore(db, 0)
	_, err = ordinary.GetSession(ctx, savesStoreOwner, grant.SessionID)
	assert.ErrorIs(t, err, ErrSessionNotFound, "saves grant must not be an ordinary session")
	_, err = ordinary.GetAuthRequestInfo(ctx, request.State)
	assert.ErrorIs(t, err, ErrAuthRequestNotFound, "saves pending request must not be an ordinary auth request")

	dump := savesStoreDump(t, db)
	for name, secret := range map[string]string{
		"pending PKCE verifier": request.PKCEVerifier,
		"pending DPoP key":      request.DPoPPrivateKeyMultibase,
		"grant access token":    grant.AccessToken,
		"grant refresh token":   grant.RefreshToken,
		"grant DPoP key":        grant.DPoPPrivateKeyMultibase,
	} {
		for _, form := range []string{secret, hex.EncodeToString([]byte(secret)), base64.StdEncoding.EncodeToString([]byte(secret)), base64.RawURLEncoding.EncodeToString([]byte(secret))} {
			assert.NotContains(t, dump, form, "%s is stored in a recoverable form", name)
		}
	}
}

// A rejected activation leaves the authorization where it was and nothing
// active for the owner.
func TestSavesAuthorizationStoreFailedActivationLeavesNoAccess(t *testing.T) {
	cases := []struct {
		name      string
		staged    bool
		retire    bool
		wantPhase SavesPhase
	}{
		{name: "candidate retired before activation", staged: true, retire: true, wantPhase: SavesPhaseRetired},
		{name: "grant session never stored", staged: false, wantPhase: SavesPhaseCandidate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := testkit.DB(t)
			store := NewPostgresSavesAuthorizationStore(db, credentialciphertest.Fixed())
			savesStorePrepare(t, db, store)
			candidate := savesStoreCandidate(savesStoreRecord("saves-state-activation", SavesPhaseExchanging),
				savesStoreGrantSession(t, "saves-state-activation"))
			if tc.staged {
				savesStoreStage(t, store, candidate.State)
			} else {
				require.NoError(t, store.SaveSavesAuthorization(ctx, candidate))
			}
			if tc.retire {
				retired := candidate
				retired.Phase = SavesPhaseRetired
				require.NoError(t, store.UpdateSavesAuthorization(ctx, SavesPhaseCandidate, retired, nil))
			}

			err := store.UpdateSavesAuthorization(ctx, SavesPhaseCandidate, savesStoreActivation(candidate), func() bool { return true })
			assert.Error(t, err, "activation must be rejected")
			if tc.retire {
				assert.ErrorIs(t, err, ErrSavesAuthorizationConflict)
			}
			assert.Equal(t, tc.wantPhase, savesStoreRead(t, store, candidate.State).Phase, "failed activation must not change the stored phase")
			assert.Equal(t, map[SavesPhase]int{tc.wantPhase: 1}, savesStorePhases(t, store), "nothing may be active after a failed activation")
		})
	}
}

// A claimed callback whose grant cannot be stored with its candidate (its
// session ended, its owner disconnected, or the process stopped before
// staging) leaves no grant and no candidate behind.
func TestSavesAuthorizationStoreStagingIsAllOrNothing(t *testing.T) {
	cases := []struct {
		name      string
		interrupt func(t *testing.T, db *sql.DB, store *PostgresSavesAuthorizationStore)
	}{
		{"ordinary session ended", func(t *testing.T, db *sql.DB, _ *PostgresSavesAuthorizationStore) {
			require.NoError(t, NewPostgresOAuthStore(db, 0).DeleteSession(context.Background(), savesStoreOwner, savesStoreOrdinarySession))
		}},
		{"owner disconnected", func(t *testing.T, _ *sql.DB, store *PostgresSavesAuthorizationStore) {
			fence, err := store.SavesFence(t.Context(), savesStoreOwner, "https://coves.test", savesStoreOrdinarySession)
			require.NoError(t, err)
			require.NoError(t, store.DisconnectSavesEnrollment(t.Context(), savesStoreOwner, "https://coves.test", fence.incarnation, fence.Generation))
		}},
		{"session logged out", func(t *testing.T, _ *sql.DB, store *PostgresSavesAuthorizationStore) {
			require.NoError(t, store.LogoutSession(t.Context(), savesStoreOwner, savesStoreOrdinarySession))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := testkit.DB(t)
			store := NewPostgresSavesAuthorizationStore(db, credentialciphertest.Fixed())
			savesStorePrepare(t, db, store)
			pending := savesStoreRecord("saves-state-stage", SavesPhasePending)
			require.NoError(t, store.SaveSavesAuthorization(ctx, pending))
			claimed := pending
			claimed.Phase = SavesPhaseExchanging
			require.NoError(t, store.UpdateSavesAuthorization(ctx, SavesPhasePending, claimed, nil))
			tc.interrupt(t, db, store)

			grant := savesStoreGrantSession(t, pending.State)
			assert.ErrorIs(t, store.StageSavesCandidate(ctx, savesStoreCandidate(claimed, grant), grant), ErrSavesAuthorizationConflict)
			_, err := store.GetSession(ctx, savesStoreOwner, grant.SessionID)
			assert.ErrorIs(t, err, ErrSessionNotFound, "the refused stage rolls back its grant")
			assert.NotContains(t, savesStorePhases(t, store), SavesPhaseCandidate)
		})
	}

	t.Run("candidate write fails after grant insertion", func(t *testing.T) {
		ctx := context.Background()
		db := testkit.DB(t)
		store := NewPostgresSavesAuthorizationStore(db, credentialciphertest.Fixed())
		savesStorePrepare(t, db, store)
		claimed := savesStoreRecord("saves-state-interrupted", SavesPhasePending)
		require.NoError(t, store.SaveSavesAuthorization(ctx, claimed))
		claimed.Phase = SavesPhaseExchanging
		require.NoError(t, store.UpdateSavesAuthorization(ctx, SavesPhasePending, claimed, nil))
		_, err := db.Exec(`ALTER TABLE saves_authorizations ADD CONSTRAINT fail_staging CHECK (phase <> 'candidate')`)
		require.NoError(t, err)
		grant := savesStoreGrantSession(t, claimed.State)
		err = store.StageSavesCandidate(ctx, savesStoreCandidate(claimed, grant), grant)
		require.ErrorContains(t, err, "fail_staging")
		_, err = store.GetSession(ctx, savesStoreOwner, grant.SessionID)
		require.ErrorIs(t, err, ErrSessionNotFound)
		assert.Equal(t, map[SavesPhase]int{SavesPhaseExchanging: 1}, savesStorePhases(t, store))
	})

	t.Run("process stopped before staging", func(t *testing.T) {
		ctx := context.Background()
		db := testkit.DB(t)
		store := NewPostgresSavesAuthorizationStore(db, credentialciphertest.Fixed())
		savesStorePrepare(t, db, store)
		request := savesStorePendingRequest(t, "saves-state-stopped")
		require.NoError(t, store.SaveAuthRequestInfo(ctx, request))
		pending := savesStoreRecord(request.State, SavesPhasePending)
		require.NoError(t, store.SaveSavesAuthorization(ctx, pending))
		claimed := pending
		claimed.Phase = SavesPhaseExchanging
		require.NoError(t, store.UpdateSavesAuthorization(ctx, SavesPhasePending, claimed, nil))
		_, err := db.Exec(`UPDATE saves_authorizations SET expires_at = NOW() - interval '1 second' WHERE state = $1`, request.State)
		require.NoError(t, err)

		_, err = store.CleanupExpiredSavesAuthorizations(ctx, time.Hour)
		require.NoError(t, err)
		assert.Equal(t, map[SavesPhase]int{SavesPhaseRetired: 1}, savesStorePhases(t, store))
		_, err = store.GetAuthRequestInfo(ctx, request.State)
		assert.ErrorIs(t, err, ErrAuthRequestNotFound, "the abandoned claim's request and DPoP key are swept")
	})
}

// A refresh that completes after its grant was retired or erased writes
// nothing: refreshes only replace a grant still held.
func TestSavesAuthorizationStoreRefreshNeverRestoresRemovedGrant(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove func(t *testing.T, db *sql.DB, store *PostgresSavesAuthorizationStore, active SavesAuthorization)
	}{
		{"retired", func(t *testing.T, _ *sql.DB, store *PostgresSavesAuthorizationStore, active SavesAuthorization) {
			retired := active
			retired.Phase = SavesPhaseRetired
			require.NoError(t, store.UpdateSavesAuthorization(context.Background(), SavesPhaseActive, retired, nil))
		}},
		{"erased", func(t *testing.T, db *sql.DB, _ *PostgresSavesAuthorizationStore, _ SavesAuthorization) {
			for _, statement := range []string{
				`DELETE FROM saves_grant_sessions WHERE did = $1`,
				`DELETE FROM saves_authorizations WHERE owner_did = $1`,
			} {
				_, err := db.Exec(statement, savesStoreOwner.String())
				require.NoError(t, err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := testkit.DB(t)
			store := NewPostgresSavesAuthorizationStore(db, credentialciphertest.Fixed())
			savesStorePrepare(t, db, store)
			grant := savesStoreStage(t, store, "saves-state-refresh")
			candidate, err := store.GetSavesAuthorization(ctx, grant.SessionID)
			require.NoError(t, err)
			active := savesStoreActivation(*candidate)
			require.NoError(t, store.UpdateSavesAuthorization(ctx, SavesPhaseCandidate, active, func() bool { return true }))
			refreshed := grant
			refreshed.RefreshToken = "saves-refresh-token-rotated"
			require.NoError(t, store.SaveSession(ctx, refreshed), "a held grant refreshes")

			tc.remove(t, db, store, active)
			assert.ErrorIs(t, store.SaveSession(ctx, refreshed), ErrSavesNotAuthorized)
			_, err = store.GetSession(ctx, savesStoreOwner, grant.SessionID)
			assert.ErrorIs(t, err, ErrSessionNotFound, "a late refresh must not bring the grant back")
		})
	}
}

// Cleanup retires unfinished starts past their deadline with their secrets
// and drops orphan requests, but leaves active grants and the enrollment
// generation alone: ordinary expiry is not a withdrawal.
func TestSavesAuthorizationStoreCleanupSweepsAbandonedSecretsOnly(t *testing.T) {
	ctx := context.Background()
	db := testkit.DB(t)
	store := NewPostgresSavesAuthorizationStore(db, credentialciphertest.Fixed())
	savesStorePrepare(t, db, store)

	expiredPending := savesStorePendingRequest(t, "saves-state-expired-pending")
	require.NoError(t, store.SaveAuthRequestInfo(ctx, expiredPending))
	require.NoError(t, store.SaveSavesAuthorization(ctx, savesStoreRecord(expiredPending.State, SavesPhasePending)))
	expiredCandidate := savesStoreStage(t, store, "saves-state-expired-candidate")
	activeGrant := savesStoreStage(t, store, "saves-state-active")
	candidate, err := store.GetSavesAuthorization(ctx, activeGrant.SessionID)
	require.NoError(t, err)
	require.NoError(t, store.UpdateSavesAuthorization(ctx, SavesPhaseCandidate, savesStoreActivation(*candidate), func() bool { return true }))
	orphan := savesStorePendingRequest(t, "saves-state-orphan")
	require.NoError(t, store.SaveAuthRequestInfo(ctx, orphan))
	_, err = db.Exec(`UPDATE saves_authorizations SET expires_at = NOW() - interval '1 second' WHERE state <> $1`, activeGrant.SessionID)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE saves_auth_requests SET created_at = NOW() - interval '1 hour' WHERE state = $1`, orphan.State)
	require.NoError(t, err)

	before, err := store.SavesFence(ctx, savesStoreOwner, "https://coves.test", savesStoreOrdinarySession)
	require.NoError(t, err)
	require.NotEmpty(t, before.incarnation)
	require.EqualValues(t, 1, before.Generation)
	require.EqualValues(t, 1, before.SessionEpoch)
	removed, err := store.CleanupExpiredSavesAuthorizations(ctx, 30*time.Minute)
	require.NoError(t, err)
	assert.EqualValues(t, 3, removed, "two expired starts retired and one orphan request removed")
	assert.Equal(t, map[SavesPhase]int{SavesPhaseRetired: 2, SavesPhaseActive: 1}, savesStorePhases(t, store))
	for _, state := range []string{expiredPending.State, orphan.State} {
		_, err := store.GetAuthRequestInfo(ctx, state)
		assert.ErrorIs(t, err, ErrAuthRequestNotFound)
	}
	_, err = store.GetSession(ctx, savesStoreOwner, expiredCandidate.SessionID)
	assert.ErrorIs(t, err, ErrSessionNotFound, "the expired candidate's grant is removed")
	_, err = store.GetSession(ctx, savesStoreOwner, activeGrant.SessionID)
	assert.NoError(t, err, "an active grant outlives ordinary expiry")
	after, err := store.SavesFence(ctx, savesStoreOwner, "https://coves.test", savesStoreOrdinarySession)
	require.NoError(t, err)
	assert.Equal(t, before, after, "cleanup is not a withdrawal")
}

func savesStoreRecord(state string, phase SavesPhase) SavesAuthorization {
	return SavesAuthorization{
		State:          state,
		Phase:          phase,
		OwnerDID:       savesStoreOwner,
		SessionID:      savesStoreOrdinarySession,
		Origin:         "https://coves.test",
		Purpose:        SavesPurpose,
		ConsentVersion: "saves-consent-2026-12",
		Generation:     1,
		SessionEpoch:   1,
		Action:         SavesActionSave,
		Subject:        savesSubject,
		ClientBinding:  "web-nonce:7d41c0",
		ConsentedAt:    time.Date(2026, 12, 20, 9, 30, 15, 123456000, time.UTC),
		ExpiresAt:      time.Now().Add(time.Hour).UTC().Truncate(time.Second),
	}
}

// savesStoreActivation is the candidate as activated: the redemption is spent
// and the one-time subject and client binding are no longer retained.
func savesStoreActivation(candidate SavesAuthorization) SavesAuthorization {
	active := candidate
	active.Phase = SavesPhaseActive
	active.RedemptionHash = ""
	active.Subject = ""
	active.ClientBinding = ""
	return active
}

// savesStoreCandidate is claimed as staged with grant, with its own
// redemption deadline.
func savesStoreCandidate(claimed SavesAuthorization, grant indigooauth.ClientSessionData) SavesAuthorization {
	candidate := claimed
	candidate.Phase = SavesPhaseCandidate
	candidate.GrantSessionID = grant.SessionID
	candidate.RedemptionHash = "sha256:candidate-redemption-" + grant.SessionID
	candidate.ExpiresAt = time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	return candidate
}

// savesStorePrepare signs in the owner's ordinary session and creates its
// fences, returning them.
func savesStorePrepare(t *testing.T, db *sql.DB, store *PostgresSavesAuthorizationStore) SavesFence {
	t.Helper()
	savesStoreSeedOrdinarySession(t, db)
	fence, err := store.SavesFence(context.Background(), savesStoreOwner, "https://coves.test", savesStoreOrdinarySession)
	require.NoError(t, err)
	require.Equal(t, SavesFence{Generation: 1, SessionEpoch: 1}, fence)
	return fence
}

// savesStoreStage records, claims and stages an authorization for state and
// returns its grant, as a callback does.
func savesStoreStage(t *testing.T, store *PostgresSavesAuthorizationStore, state string) indigooauth.ClientSessionData {
	t.Helper()
	ctx := context.Background()
	pending := savesStoreRecord(state, SavesPhasePending)
	require.NoError(t, store.SaveSavesAuthorization(ctx, pending))
	claimed := pending
	claimed.Phase = SavesPhaseExchanging
	require.NoError(t, store.UpdateSavesAuthorization(ctx, SavesPhasePending, claimed, nil))
	grant := savesStoreGrantSession(t, state)
	candidate := savesStoreCandidate(claimed, grant)
	marker, err := store.verificationMarker(ctx)
	require.NoError(t, err)
	candidate.verification = marker
	require.NoError(t, store.StageSavesCandidate(ctx, candidate, grant))
	return grant
}

// savesStoreSeedOrdinarySession stores the owner's signed-in ordinary session
// that the saves authorization is bound to.
func savesStoreSeedOrdinarySession(t *testing.T, db *sql.DB) {
	t.Helper()
	require.NoError(t, NewPostgresOAuthStore(db, 0).SaveSession(context.Background(), indigooauth.ClientSessionData{
		AccountDID: savesStoreOwner, SessionID: savesStoreOrdinarySession, HostURL: "https://pds.coves.test",
		AuthServerURL: "https://pds.coves.test", AuthServerTokenEndpoint: "https://pds.coves.test/oauth/token",
		Scopes: append([]string(nil), covesOrdinaryScopes...),
	}))
}

func savesStorePendingRequest(t *testing.T, state string) indigooauth.AuthRequestData {
	t.Helper()
	key, err := atcrypto.GeneratePrivateKeyP256()
	require.NoError(t, err)
	owner := savesStoreOwner
	return indigooauth.AuthRequestData{
		State:                   state,
		AuthServerURL:           "https://pds.coves.test",
		AccountDID:              &owner,
		Scopes:                  []string{"atproto", savesScope},
		RequestURI:              "urn:ietf:params:oauth:request_uri:saves-" + state,
		AuthServerTokenEndpoint: "https://pds.coves.test/oauth/token",
		PKCEVerifier:            "saves-pkce-verifier-7f3a91e2c45b",
		DPoPAuthServerNonce:     "saves-par-nonce-51ab",
		DPoPPrivateKeyMultibase: key.Multibase(),
	}
}

func savesStoreGrantSession(t *testing.T, sessionID string) indigooauth.ClientSessionData {
	t.Helper()
	key, err := atcrypto.GeneratePrivateKeyP256()
	require.NoError(t, err)
	return indigooauth.ClientSessionData{
		AccountDID:              savesStoreOwner,
		SessionID:               sessionID,
		HostURL:                 "https://pds.coves.test",
		AuthServerURL:           "https://pds.coves.test",
		AuthServerTokenEndpoint: "https://pds.coves.test/oauth/token",
		Scopes:                  []string{"atproto", savesNormalizedScope},
		AccessToken:             "saves-access-token-4c1e8f07",
		RefreshToken:            "saves-refresh-token-9b2d3a66",
		DPoPAuthServerNonce:     "saves-token-nonce-0e7c",
		DPoPPrivateKeyMultibase: key.Multibase(),
	}
}

func savesStoreRead(t *testing.T, store *PostgresSavesAuthorizationStore, state string) SavesAuthorization {
	t.Helper()
	got, err := store.GetSavesAuthorization(context.Background(), state)
	require.NoError(t, err)
	require.NotNil(t, got, "saves authorization %q must be stored", state)
	result := *got
	result.ConsentedAt = result.ConsentedAt.UTC()
	result.ExpiresAt = result.ExpiresAt.UTC()
	return result
}

func savesStorePhases(t *testing.T, store *PostgresSavesAuthorizationStore) map[SavesPhase]int {
	t.Helper()
	listed, err := store.ListSavesAuthorizations(context.Background(), savesStoreOwner)
	require.NoError(t, err)
	phases := map[SavesPhase]int{}
	for _, authorization := range listed {
		phases[authorization.Phase]++
	}
	return phases
}

// savesStoreDump renders every row of every application table as text.
func savesStoreDump(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT table_schema, table_name FROM information_schema.tables
		WHERE table_type = 'BASE TABLE' AND table_schema NOT IN ('pg_catalog', 'information_schema')`)
	require.NoError(t, err)
	var tables []string
	for rows.Next() {
		var schema, table string
		require.NoError(t, rows.Scan(&schema, &table))
		tables = append(tables, pq.QuoteIdentifier(schema)+"."+pq.QuoteIdentifier(table))
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	var dump strings.Builder
	for _, table := range tables {
		var text string
		require.NoError(t, db.QueryRow(`SELECT coalesce(string_agg(t::text, E'\n'), '') FROM `+table+` t`).Scan(&text))
		dump.WriteString(text)
	}
	return dump.String()
}

// SavesFence reads both epochs in one snapshot before authentication. An
// absent fence starts at one; rejected starts must not materialize it.
func (s *PostgresSavesAuthorizationStore) SavesFence(ctx context.Context, owner syntax.DID, origin, sessionID string) (SavesFence, error) {
	var fence SavesFence
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(e.generation, 1), COALESCE(f.epoch, 1), COALESCE(e.incarnation::text,'')
		FROM oauth_sessions o
		LEFT JOIN saves_enrollment_fences e ON e.owner_did=o.did AND e.origin=$2
		LEFT JOIN saves_session_fences f ON f.owner_did=o.did AND f.origin=$2 AND f.session_id=o.session_id
		WHERE o.did=$1 AND o.session_id=$3 AND o.expires_at > clock_timestamp()
		AND NOT EXISTS (SELECT 1 FROM deleted_accounts WHERE did=$1)`,
		owner.String(), origin, sessionID).Scan(&fence.Generation, &fence.SessionEpoch, &fence.incarnation)
	if errors.Is(err, sql.ErrNoRows) {
		return SavesFence{}, ErrSavesAuthorizationConflict
	}
	if err != nil {
		return SavesFence{}, fmt.Errorf("read saves snapshot: %w", err)
	}
	return fence, nil
}
