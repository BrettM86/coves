package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Mobile code redemption (chunk 02): POST /oauth/mobile/token trades a
// one-time code plus its PKCE verifier for a sealed session token.

const (
	tokenTestDID       = "did:plc:bbbbbbbbbbbbbbbbbbbbbbbb"
	tokenTestSessionID = "mobile-token-session-1"
	tokenTestHandle    = "bob.example.com"
)

// newMobileTokenHandler builds an OAuthHandler whose client and handler share
// one fake store, as production shares one Postgres store, so the handler
// finds MobileAuthCodeStore on it and session deletes land where sessions live.
func newMobileTokenHandler(t *testing.T) (*OAuthHandler, *fakeMobileAuthStore) {
	t.Helper()
	store := newFakeMobileAuthStore()
	client, err := NewOAuthClient(&OAuthConfig{
		PublicURL:  "https://coves.social",
		Scopes:     []string{"atproto"},
		PLCURL:     testPLCURL,
		SealSecret: "MTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI=", // base64 encoded 32 bytes
	}, store)
	require.NoError(t, err)
	return NewOAuthHandler(client, store), store
}

// s256 is the RFC 7636 S256 challenge for verifier, computed independently of
// the code under test.
func s256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// seedMobileCode stores a live code row for code whose challenge is S256 of
// verifier, naming the test account's session.
func seedMobileCode(t *testing.T, store *fakeMobileAuthStore, code, verifier string) {
	t.Helper()
	require.NoError(t, store.SaveMobileAuthCode(context.Background(), sha256Hex(code), MobileAuthCode{
		DID:           tokenTestDID,
		SessionID:     tokenTestSessionID,
		Handle:        tokenTestHandle,
		CodeChallenge: s256(verifier),
		ExpiresAt:     time.Now().Add(2 * time.Minute),
	}))
}

// seedTokenSession saves the OAuth session the seeded code row names.
func seedTokenSession(t *testing.T, store *fakeMobileAuthStore) {
	t.Helper()
	require.NoError(t, store.SaveSession(context.Background(), indigooauth.ClientSessionData{
		AccountDID:    syntax.DID(tokenTestDID),
		SessionID:     tokenTestSessionID,
		HostURL:       "https://pds.example.net",
		AuthServerURL: "https://pds.example.net",
	}))
}

func tokenSessionExists(store *fakeMobileAuthStore) bool {
	_, err := store.GetSession(context.Background(), syntax.DID(tokenTestDID), tokenTestSessionID)
	return err == nil
}

// captureRawAndProductionLogs captures slog twice: raw, to assert no secret
// reaches any handler, and behind the production NewOAuthLogHandler filter, to
// assert what production keeps.
func captureRawAndProductionLogs(t *testing.T, level slog.Level) (raw, production *bytes.Buffer) {
	t.Helper()
	raw, production = &bytes.Buffer{}, &bytes.Buffer{}
	options := &slog.HandlerOptions{Level: level}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewMultiHandler(
		slog.NewTextHandler(raw, options),
		NewOAuthLogHandler(slog.NewTextHandler(production, options)),
	)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return raw, production
}

func tokenBody(code, verifier string) string {
	body, _ := json.Marshal(map[string]string{"code": code, "code_verifier": verifier})
	return string(body)
}

func postMobileToken(handler *OAuthHandler, contentType, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/oauth/mobile/token", strings.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response := httptest.NewRecorder()
	handler.HandleMobileToken(response, request)
	return response
}

// assertNothingHandedOut checks a refused redemption carries no sealed token
// and does not name the session. Messages never print the body.
func assertNothingHandedOut(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	body := response.Body.String()
	assert.False(t, strings.Contains(body, "sealed_token"), "a refused redemption must not carry a sealed token")
	assert.False(t, strings.Contains(body, tokenTestSessionID), "a refused redemption must not name the session")
}

func responseErrorCode(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	var payload struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload), "error response must be JSON")
	return payload.Error
}

// B13: an unknown or expired code is invalid_grant; a malformed request is
// refused before any code is handed out. Every answer is Cache-Control:
// no-store. Production logs name each refusal's reason and no log names the
// code, its hash or the verifier. An expired code's session is deleted, since
// no client ever held a token for it.
func TestHandleMobileToken_RejectsUnknownCodesAndMalformedRequests(t *testing.T) {
	const (
		liveCode      = "4Za4rySuOSDO8shSN_Qga9lWo1Um2uEk2aR3QRD8aME"
		unknownCode   = "348PjKu0zTBaPgAgw110g0dCY1hciNV4QPVV0uI5xMQ"
		validVerifier = "VLRbAakXE_K8b7vefArV8S1viM-6zFz5N3yLAR3paRU"
		wrongVerifier = "Jq3Xm7Lt1Vb5Nz9Rc2Hk6Wp0Fd4Gs8Ya-Ue_Io.Ok~Rt"
	)
	verifier42 := strings.Repeat("k", 42)
	verifier129 := strings.Repeat("k", 129)
	// 43 characters, one of them outside [A-Za-z0-9-._~].
	verifierBadChar := "ruxlveNVom9dBP0SDDvLRnwTwJ6v0VrISjkL!62SG1Q"
	validObject := tokenBody(liveCode, validVerifier)

	tests := []struct {
		name        string
		contentType string
		body        string
		// seedVerifier, when set, stores a row for liveCode whose challenge
		// matches it, so only the refusal under test stops it.
		seedVerifier string
		// seedExpired makes the seeded row already expired.
		seedExpired bool
		// sentVerifier is the verifier the body carries, checked absent from logs.
		sentVerifier string
		// wantStatus 0 means any 4xx.
		wantStatus int
		wantError  string
		// wantReason is the reason production logs must name.
		wantReason string
		// wantSessionGone: the session the seeded code names is deleted.
		wantSessionGone bool
	}{
		{
			name:         "unknown code",
			contentType:  "application/json",
			body:         tokenBody(unknownCode, validVerifier),
			sentVerifier: validVerifier,
			wantStatus:   http.StatusBadRequest,
			wantError:    "invalid_grant",
			wantReason:   "mobile token: refused, unknown code",
		},
		{
			name:            "expired code",
			contentType:     "application/json",
			body:            validObject,
			seedVerifier:    validVerifier,
			seedExpired:     true,
			sentVerifier:    validVerifier,
			wantStatus:      http.StatusBadRequest,
			wantError:       "invalid_grant",
			wantReason:      "mobile token: refused, expired code",
			wantSessionGone: true,
		},
		{
			name:            "expired code with a wrong verifier",
			contentType:     "application/json",
			body:            tokenBody(liveCode, wrongVerifier),
			seedVerifier:    validVerifier,
			seedExpired:     true,
			sentVerifier:    wrongVerifier,
			wantStatus:      http.StatusBadRequest,
			wantError:       "invalid_grant",
			wantReason:      "mobile token: refused, expired code",
			wantSessionGone: true,
		},
		{
			name:         "content type is not JSON",
			contentType:  "text/plain",
			body:         validObject,
			seedVerifier: validVerifier,
			sentVerifier: validVerifier,
			wantReason:   "mobile token: rejected request, content type not JSON",
		},
		{
			name:         "body over the cap",
			contentType:  "application/json",
			body:         `{"code":"` + liveCode + `","code_verifier":"` + validVerifier + `","padding":"` + strings.Repeat("p", 64<<10) + `"}`,
			seedVerifier: validVerifier,
			sentVerifier: validVerifier,
			wantReason:   "mobile token: rejected request, body too large",
		},
		{
			name:         "valid object followed by an oversized whitespace suffix",
			contentType:  "application/json",
			body:         validObject + strings.Repeat(" ", 64<<10),
			seedVerifier: validVerifier,
			sentVerifier: validVerifier,
			wantReason:   "mobile token: rejected request, body too large",
		},
		{
			name:         "valid object followed by trailing garbage",
			contentType:  "application/json",
			body:         validObject + `garbage`,
			seedVerifier: validVerifier,
			sentVerifier: validVerifier,
			wantReason:   "mobile token: rejected request, malformed body",
		},
		{
			name:         "malformed JSON",
			contentType:  "application/json",
			body:         `{"code":"` + liveCode + `","code_verifier":`,
			seedVerifier: validVerifier,
			wantReason:   "mobile token: rejected request, malformed body",
		},
		{
			name:         "verifier of 42 characters",
			contentType:  "application/json",
			body:         tokenBody(liveCode, verifier42),
			seedVerifier: verifier42,
			sentVerifier: verifier42,
			wantReason:   "mobile token: rejected request, invalid parameters",
		},
		{
			name:         "verifier of 129 characters",
			contentType:  "application/json",
			body:         tokenBody(liveCode, verifier129),
			seedVerifier: verifier129,
			sentVerifier: verifier129,
			wantReason:   "mobile token: rejected request, invalid parameters",
		},
		{
			name:         "verifier with a character outside the RFC 7636 alphabet",
			contentType:  "application/json",
			body:         tokenBody(liveCode, verifierBadChar),
			seedVerifier: verifierBadChar,
			sentVerifier: verifierBadChar,
			wantReason:   "mobile token: rejected request, invalid parameters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, store := newMobileTokenHandler(t)
			seedTokenSession(t, store)
			if tt.seedVerifier != "" {
				seedMobileCode(t, store, liveCode, tt.seedVerifier)
				if tt.seedExpired {
					expireMobileCode(t, store, liveCode)
				}
			}
			raw, production := captureRawAndProductionLogs(t, slog.LevelDebug)

			response := postMobileToken(handler, tt.contentType, tt.body)

			if tt.wantStatus != 0 {
				assert.Equal(t, tt.wantStatus, response.Code)
			} else {
				assert.True(t, response.Code >= 400 && response.Code < 500, "expected a 4xx refusal, got %d", response.Code)
			}
			if tt.wantError != "" {
				assert.Equal(t, tt.wantError, responseErrorCode(t, response))
			}
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			assertNothingHandedOut(t, response)
			assert.Equal(t, !tt.wantSessionGone, tokenSessionExists(store), "session kept or deleted as expected")
			assert.True(t, strings.Contains(production.String(), tt.wantReason),
				"production logs must name the refusal reason %q", tt.wantReason)
			var challenge string
			if tt.seedVerifier != "" {
				challenge = s256(tt.seedVerifier)
			}
			assertLogsOmitSecrets(t, raw.String(), map[string]string{
				"live code":         liveCode,
				"live code hash":    hashMobileAuthCode(liveCode),
				"unknown code":      unknownCode,
				"unknown code hash": hashMobileAuthCode(unknownCode),
				"seeded verifier":   tt.seedVerifier,
				"sent verifier":     tt.sentVerifier,
				"code challenge":    challenge,
			})
		})
	}
}

// expireMobileCode moves a seeded code's expiry into the past.
func expireMobileCode(t *testing.T, store *fakeMobileAuthStore, code string) {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	row, ok := store.codes[sha256Hex(code)]
	require.True(t, ok, "fixture: the code must be seeded before it is expired")
	row.ExpiresAt = time.Now().Add(-time.Minute)
	store.codes[sha256Hex(code)] = row
}

// B4: each issued code is fresh randomness, so two codes and their stored
// hashes differ.
func TestGenerateMobileAuthCode_CodesAreRandom(t *testing.T) {
	first, firstHash, err := generateMobileAuthCode()
	require.NoError(t, err)
	second, secondHash, err := generateMobileAuthCode()
	require.NoError(t, err)

	assert.NotEqual(t, first, second, "two issued codes must differ")
	assert.NotEqual(t, firstHash, secondHash, "two issued code hashes must differ")
	assert.Equal(t, hashMobileAuthCode(first), firstHash)
	raw, err := base64.RawURLEncoding.DecodeString(first)
	require.NoError(t, err, "a code is base64url without padding")
	assert.Len(t, raw, 32, "a code encodes 32 bytes")
}

// B14: a store fault while consuming the code is a server error.
func TestHandleMobileToken_ConsumeFailureIsServerError(t *testing.T) {
	const (
		code     = "oF02C3Ro-onVoJtRLUJ6y-fE1nYpfJCSQvqMsBpr-bk"
		verifier = "KhlEpJyRXctAoPnlcnjw_3YH1OjILNAO_c5YaAut3wE"
	)
	handler, store := newMobileTokenHandler(t)
	seedTokenSession(t, store)
	seedMobileCode(t, store, code, verifier)
	store.codeConsumeErr = errors.New("database unavailable")
	logs := captureLogsAtLevel(t, slog.LevelDebug)

	response := postMobileToken(handler, "application/json", tokenBody(code, verifier))

	assert.True(t, response.Code >= 500 && response.Code < 600, "expected a 5xx answer, got %d", response.Code)
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	assertNothingHandedOut(t, response)
	assertLogsOmitSecrets(t, logs.String(), map[string]string{
		"code":           code,
		"code verifier":  verifier,
		"code challenge": s256(verifier),
		"code hash":      hashMobileAuthCode(code),
	})
}

// B14 (+B16): sealing that fails after the code was consumed is a server
// error and deletes the session the code named, so no orphan session is left
// that nobody holds a token for. Nothing logged names a secret.
func TestHandleMobileToken_SealFailureDeletesSession(t *testing.T) {
	const (
		code     = "vvVF4lRBCC0RKg4JDa2ezO3Vurm62CsSeQD_EGp2iQ8"
		verifier = "s2-HGXOSY69GHWvDnW4O4vi6wYqLB3ohAFqLMx20uqk"
	)
	handler, store := newMobileTokenHandler(t)
	seedTokenSession(t, store)
	seedMobileCode(t, store, code, verifier)
	// An AES key must be 16, 24 or 32 bytes; 5 makes SealSession fail.
	handler.client.SealSecret = []byte("12345")
	logs := captureLogsAtLevel(t, slog.LevelDebug)

	response := postMobileToken(handler, "application/json", tokenBody(code, verifier))

	assert.True(t, response.Code >= 500 && response.Code < 600, "expected a 5xx answer, got %d", response.Code)
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	assertNothingHandedOut(t, response)
	assert.False(t, tokenSessionExists(store), "the session named by the consumed code must be deleted")
	assertLogsOmitSecrets(t, logs.String(), map[string]string{
		"code":           code,
		"code verifier":  verifier,
		"code challenge": s256(verifier),
		"code hash":      sha256Hex(code),
	})
}

// B16: a wrong verifier for a live code is invalid_grant and logs no secret.
func TestHandleMobileToken_WrongVerifierLogsNoSecrets(t *testing.T) {
	const (
		code          = "Qk7tW2pXn9cVb4LrH8sJ3mYd6fA1gE5uZ0oKiTqRwNy"
		verifier      = "Mx3Lp8Rt2Vb6Nc9Qw4Ze7Ys1Ua5Ho0Jk-Gf_Di.Tl~Pe"
		wrongVerifier = "Zr5Kq1Wm8Tx3Nv6Pb9Lc2Hd7Js4Fg0Ya-Ue_Io.Ok~Rt"
	)
	handler, store := newMobileTokenHandler(t)
	seedTokenSession(t, store)
	seedMobileCode(t, store, code, verifier)
	logs := captureLogsAtLevel(t, slog.LevelDebug)

	response := postMobileToken(handler, "application/json", tokenBody(code, wrongVerifier))

	require.Equal(t, http.StatusBadRequest, response.Code)
	assert.Equal(t, "invalid_grant", responseErrorCode(t, response))
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	assertNothingHandedOut(t, response)
	assertLogsOmitSecrets(t, logs.String(), map[string]string{
		"code":                code,
		"code verifier":       verifier,
		"wrong code verifier": wrongVerifier,
		"code challenge":      s256(verifier),
		"code hash":           sha256Hex(code),
	})
}

// B16 (success): a live code with its verifier yields the session's sealed
// token, and nothing logged names the code, verifier, challenge or token.
func TestHandleMobileToken_RedeemsLiveCodeWithoutLoggingSecrets(t *testing.T) {
	const (
		code     = "Hn4Tc8Wq2Lm6Xb0Rv5Ks9Py3Jd7Fg1Za-Ue_Io4Ok8R"
		verifier = "Bv7Nq3Lx9Tm5Wc1Rz8Kp4Hy6Jd2Fs0Ga-Ue_Io.Ok~Rt7Yp2Wn5Mx8Qc1Lz4Tb6Hv9Jk3Fd0Sg"
	)
	handler, store := newMobileTokenHandler(t)
	seedTokenSession(t, store)
	seedMobileCode(t, store, code, verifier)
	logs := captureLogsAtLevel(t, slog.LevelDebug)

	response := postMobileToken(handler, "application/json", tokenBody(code, verifier))

	require.Equal(t, http.StatusOK, response.Code)
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	var payload struct {
		SealedToken string `json:"sealed_token"`
		DID         string `json:"did"`
		SessionID   string `json:"session_id"`
		Handle      string `json:"handle"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload), "success response must be JSON")
	assert.True(t, payload.SealedToken != "", "success must carry a sealed token")
	assert.Equal(t, tokenTestDID, payload.DID)
	assert.Equal(t, tokenTestSessionID, payload.SessionID)
	assert.Equal(t, tokenTestHandle, payload.Handle)
	assertLogsOmitSecrets(t, logs.String(), map[string]string{
		"code":           code,
		"code verifier":  verifier,
		"code challenge": s256(verifier),
		"code hash":      sha256Hex(code),
		"sealed token":   payload.SealedToken,
	})
}
