//go:build integration

package oauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"Coves/tests/testkit"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Chunk 02 redemption on the real store: POST /oauth/mobile/token consumes the
// oauth_mobile_codes row exactly once and hands out the sealed session token
// only for a live row whose challenge the verifier satisfies.

const tokenTestOtherSessionID = "mobile-token-session-2"

// newPostgresTokenHandler wires the handler and its OAuth client to one
// wrapped Postgres store, as production does.
func newPostgresTokenHandler(t *testing.T, database *sql.DB) (*OAuthHandler, *MobileAwareStoreWrapper) {
	t.Helper()
	store := NewMobileAwareStoreWrapper(NewPostgresOAuthStore(database, 0))
	client, err := NewOAuthClient(&OAuthConfig{
		PublicURL:  "https://coves.social",
		Scopes:     []string{"atproto"},
		PLCURL:     testPLCURL,
		SealSecret: "MTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI=", // base64 encoded 32 bytes
	}, store)
	require.NoError(t, err)
	return NewOAuthHandler(client, store), store
}

// insertMobileCodeRow seeds a code row for the token test account whose
// challenge is S256 of verifier and which expires expiresIn (a Postgres
// interval, negative for an expired row) from the database's now().
func insertMobileCodeRow(t *testing.T, database *sql.DB, code, verifier, expiresIn string) {
	t.Helper()
	_, err := database.ExecContext(context.Background(),
		`INSERT INTO oauth_mobile_codes (code_hash, did, session_id, handle, code_challenge, expires_at)
		 VALUES ($1, $2, $3, $4, $5, now() + $6::interval)`,
		sha256Hex(code), tokenTestDID, tokenTestSessionID, tokenTestHandle, s256(verifier), expiresIn)
	require.NoError(t, err, "seeding the code row")
}

func mobileCodeRowExists(t *testing.T, database *sql.DB, code string) bool {
	t.Helper()
	var count int
	require.NoError(t, database.QueryRowContext(context.Background(),
		`SELECT count(*) FROM oauth_mobile_codes WHERE code_hash = $1`, sha256Hex(code)).Scan(&count))
	return count > 0
}

func savePostgresTokenSession(t *testing.T, store *MobileAwareStoreWrapper, sessionID string) {
	t.Helper()
	require.NoError(t, store.SaveSession(context.Background(), indigooauth.ClientSessionData{
		AccountDID:    syntax.DID(tokenTestDID),
		SessionID:     sessionID,
		HostURL:       "https://pds.example.net",
		AuthServerURL: "https://pds.example.net",
	}))
}

func postgresTokenSessionExists(store *MobileAwareStoreWrapper, sessionID string) bool {
	_, err := store.GetSession(context.Background(), syntax.DID(tokenTestDID), sessionID)
	return err == nil
}

// B9–B11: a live row with its verifier yields the row's session as a sealed
// token and is consumed; a replayed or expired code is invalid_grant and
// leaves no row behind. An expired code's session is deleted, whatever the
// verifier, since no client ever held a token for it. No log names the code,
// its hash, the verifier, the challenge or a sealed token.
func TestPostgresMobileToken_RedeemsLiveCodeOnceAndRefusesExpiredOrReplayed(t *testing.T) {
	const verifier128 = "Lr8Tq2Wx6Np0Vc4Kz9Hm3Jb7Fd1Gs5Ya-Ue_Io.Ok~RtLr8Tq2Wx6Np0Vc4Kz9Hm3Jb7Fd1Gs5Ya-Ue_Io.Ok~RtLr8Tq2Wx6Np0Vc4Kz9Hm3Jb7Fd1Gs5Ya-Ue_Io.O"
	require.Len(t, verifier128, 128, "fixture: the long verifier must be 128 characters")
	cases := []struct {
		name             string
		code             string
		verifier         string
		expiresIn        string
		priorRedemptions int
		// sentVerifier, when set, is redeemed in place of verifier.
		sentVerifier    string
		wantStatus      int
		wantSessionGone bool
	}{
		{"live code", "bR48d3e63d7fxgswzopyDa1MK-kaf2Uv1pNkOviNMuw", "Wm4Qz8Tx2Ks6Lv0Nb3Hc7Jd1Fg5Pr9Ya-Ue_Io.Ok~Rt", "2 minutes", 0, "", http.StatusOK, false},
		{"live code with 128-character verifier", "B1BOjQVA4-B3mMyu3NT0cuMloTQNrWyigtOfhM2GT0E", verifier128, "2 minutes", 0, "", http.StatusOK, false},
		{"replayed code", "4S59Y0tdX4l5FaFVRJDN2n4HX3jJ3F_K_ivkAVpwSd8", "Pc5Nx9Lr3Tw7Kb1Vz6Hq2Jm8Fs4Gd0Ya-Ue_Io.Ok~Rt", "2 minutes", 1, "", http.StatusBadRequest, false},
		{"expired code", "X5PnDG0UaY7ddHZcI7-Kgjfvskl3KoPeNdp7Ywnh8nM", "Ty6Kv2Nm8Qx4Lc0Rb7Hz3Jw9Fp5Gs1Ya-Ue_Io.Ok~Rt", "-1 minute", 0, "", http.StatusBadRequest, true},
		{"expired code with a wrong verifier", "Rk2fJ8vQm0xT4nW6pL1cZ9hB3sD7gY5aE-uI_oK8tNq", "Hc4Wm8Lq2Tz6Nb0Rx5Kv9Jp3Fs7Gd1Ya-Ue_Io.Ok~Rt", "-1 minute", 0, "Qx7Nb3Lv9Tm1Wz5Rc8Kh2Jp6Fs0Gd4Ya-Ue_Io.Ok~Rt", http.StatusBadRequest, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			database := testkit.DB(t)
			handler, store := newPostgresTokenHandler(t, database)
			savePostgresTokenSession(t, store, tokenTestSessionID)
			insertMobileCodeRow(t, database, tc.code, tc.verifier, tc.expiresIn)
			logs := captureLogsAtLevel(t, slog.LevelDebug)
			secrets := map[string]string{
				"code":           tc.code,
				"code hash":      hashMobileAuthCode(tc.code),
				"code verifier":  tc.verifier,
				"sent verifier":  tc.sentVerifier,
				"code challenge": s256(tc.verifier),
			}
			defer func() { assertLogsOmitSecrets(t, logs.String(), secrets) }()
			for i := 0; i < tc.priorRedemptions; i++ {
				first := postMobileToken(handler, "application/json", tokenBody(tc.code, tc.verifier))
				require.Equal(t, http.StatusOK, first.Code, "the first redemption of a live code must succeed")
				var firstPayload struct {
					SealedToken string `json:"sealed_token"`
				}
				require.NoError(t, json.Unmarshal(first.Body.Bytes(), &firstPayload), "success response must be JSON")
				secrets["first sealed token"] = firstPayload.SealedToken
			}
			sentVerifier := tc.verifier
			if tc.sentVerifier != "" {
				sentVerifier = tc.sentVerifier
			}

			response := postMobileToken(handler, "application/json", tokenBody(tc.code, sentVerifier))

			require.Equal(t, tc.wantStatus, response.Code)
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			assert.False(t, mobileCodeRowExists(t, database, tc.code), "the code row must be gone after redemption")
			assert.Equal(t, !tc.wantSessionGone, postgresTokenSessionExists(store, tokenTestSessionID),
				"session kept or deleted as expected")
			if tc.wantStatus != http.StatusOK {
				assert.Equal(t, "invalid_grant", responseErrorCode(t, response))
				assertNothingHandedOut(t, response)
				return
			}
			var payload struct {
				SealedToken string `json:"sealed_token"`
				DID         string `json:"did"`
				SessionID   string `json:"session_id"`
				Handle      string `json:"handle"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload), "success response must be JSON")
			assert.Equal(t, tokenTestDID, payload.DID)
			assert.Equal(t, tokenTestSessionID, payload.SessionID)
			assert.Equal(t, tokenTestHandle, payload.Handle)
			require.True(t, payload.SealedToken != "", "success must carry a sealed token")
			secrets["sealed token"] = payload.SealedToken
			sealed, err := handler.client.UnsealSession(payload.SealedToken)
			require.NoError(t, err, "the sealed token must unseal with the server's secret")
			assert.Equal(t, tokenTestDID, sealed.DID)
			assert.Equal(t, tokenTestSessionID, sealed.SessionID)
		})
	}
}

// B12: a wrong verifier for a live code burns the code and the session it
// names, leaves the account's other sessions alone, and warns without logging
// the code, either verifier, the challenge or the code hash.
func TestPostgresMobileToken_WrongVerifierBurnsCodeAndItsSession(t *testing.T) {
	const (
		code          = "CfH61-_5c39puqig78w3zsdW66qZ3G4bczK13RK3m2U"
		verifier      = "Nd3Hk7Qp1Wv5Lz9Tc2Rx6Jb0Fm4Gs8Ya-Ue_Io.Ok~Rt"
		wrongVerifier = "Gs8Fm4Jb0Rx6Tc2Lz9Wv5Qp1Hk7Nd3Ya-Ue_Io.Ok~Rt"
	)
	database := testkit.DB(t)
	handler, store := newPostgresTokenHandler(t, database)
	savePostgresTokenSession(t, store, tokenTestSessionID)
	savePostgresTokenSession(t, store, tokenTestOtherSessionID)
	insertMobileCodeRow(t, database, code, verifier, "2 minutes")
	logs, production := captureRawAndProductionLogs(t, slog.LevelDebug)

	response := postMobileToken(handler, "application/json", tokenBody(code, wrongVerifier))

	require.Equal(t, http.StatusBadRequest, response.Code)
	assert.Equal(t, "invalid_grant", responseErrorCode(t, response))
	assertNothingHandedOut(t, response)
	assert.False(t, mobileCodeRowExists(t, database, code), "a wrong verifier must consume the code row")
	assert.False(t, postgresTokenSessionExists(store, tokenTestSessionID), "the session the code names must be deleted")
	assert.True(t, postgresTokenSessionExists(store, tokenTestOtherSessionID), "the account's other session must be untouched")
	captured := logs.String()
	warnNamesReason := false
	for _, line := range strings.Split(production.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "verifier does not match the code challenge") {
			warnNamesReason = true
		}
	}
	assert.True(t, warnNamesReason, "production logs must carry a WARN record naming the verifier mismatch")
	assertLogsOmitSecrets(t, captured, map[string]string{
		"code":                code,
		"code verifier":       verifier,
		"wrong code verifier": wrongVerifier,
		"code challenge":      s256(verifier),
		"code hash":           sha256Hex(code),
	})
}

// B19: one live code redeemed by two requests at once succeeds for exactly
// one of them; two concurrent consumes of one row return it exactly once.
func TestPostgresMobileToken_ConcurrentRedemptionsConsumeOnce(t *testing.T) {
	const (
		code      = "B7GP4vegqFO54lv1Q_G6h6iLUpdceD49CNUzxWzpyRk"
		verifier  = "Vb2Kx6Nq0Tz4Lm8Rc3Hw7Jp1Fd5Gs9Ya-Ue_Io.Ok~Rt"
		storeCode = "JhkFf1c7uATw-vaRs8xW-lXDqlfT0oTZegPfI5gZgdo"
	)
	database := testkit.DB(t)
	handler, store := newPostgresTokenHandler(t, database)
	savePostgresTokenSession(t, store, tokenTestSessionID)
	insertMobileCodeRow(t, database, code, verifier, "2 minutes")
	insertMobileCodeRow(t, database, storeCode, verifier, "2 minutes")

	start := make(chan struct{})
	var wait sync.WaitGroup
	responses := make([]*httptest.ResponseRecorder, 2)
	consumed := make([]*MobileAuthCode, 2)
	consumeErrors := make([]error, 2)
	for i := 0; i < 2; i++ {
		wait.Add(2)
		go func(i int) {
			defer wait.Done()
			<-start
			responses[i] = postMobileToken(handler, "application/json", tokenBody(code, verifier))
		}(i)
		go func(i int) {
			defer wait.Done()
			<-start
			consumed[i], consumeErrors[i] = store.ConsumeMobileAuthCode(context.Background(), sha256Hex(storeCode))
		}(i)
	}
	close(start)
	wait.Wait()

	var successes, refusals int
	for _, response := range responses {
		switch response.Code {
		case http.StatusOK:
			successes++
		case http.StatusBadRequest:
			if responseErrorCode(t, response) == "invalid_grant" {
				refusals++
			}
		}
	}
	assert.Equal(t, 1, successes, "exactly one concurrent redemption must succeed")
	assert.Equal(t, 1, refusals, "exactly one concurrent redemption must be invalid_grant")

	var rowsReturned, notFound int
	for i := range consumed {
		if consumeErrors[i] == nil && consumed[i] != nil {
			rowsReturned++
		}
		if errors.Is(consumeErrors[i], ErrMobileAuthCodeNotFound) {
			notFound++
		}
	}
	assert.Equal(t, 1, rowsReturned, "exactly one concurrent consume must return the row")
	assert.Equal(t, 1, notFound, "the other concurrent consume must report ErrMobileAuthCodeNotFound")
}
