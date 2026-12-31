package oauth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"time"

	"Coves/internal/api/reqbody"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// mobileCodeVerifierPattern matches an RFC 7636 code verifier: 43-128
// characters of the unreserved alphabet.
var mobileCodeVerifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

// mobileTokenResponse is the body of a successful code redemption.
type mobileTokenResponse struct {
	SealedToken string `json:"sealed_token"`
	DID         string `json:"did"`
	SessionID   string `json:"session_id"`
	Handle      string `json:"handle"`
}

// HandleMobileToken redeems a one-time mobile authorization code
// (POST /oauth/mobile/token).
//
// The body is JSON {"code", "code_verifier"}. The code row is consumed
// (deleted) before any other check, so a code is redeemable at most once,
// whatever the outcome. An unknown, expired or replayed code, or a verifier
// whose S256 does not match the stored challenge, answers 400 invalid_grant;
// an expired code or a wrong verifier also deletes the session the code
// named, since no client holds a token for it. On success the
// session is sealed and returned. Nothing secret is logged.
func (h *OAuthHandler) HandleMobileToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		slog.Info("mobile token: rejected request, content type not JSON", "reason", "content_type")
		writeMobileTokenError(w, http.StatusUnsupportedMediaType, "invalid_request")
		return
	}

	var req struct {
		Code         string `json:"code"`
		CodeVerifier string `json:"code_verifier"`
	}
	if err := reqbody.DecodeJSON(w, r, reqbody.LimitTiny, &req); err != nil {
		var tooLarge *reqbody.TooLargeError
		if errors.As(err, &tooLarge) {
			slog.Info("mobile token: rejected request, body too large", "reason", "body_too_large")
			writeMobileTokenError(w, http.StatusRequestEntityTooLarge, "invalid_request")
			return
		}
		slog.Info("mobile token: rejected request, malformed body", "reason", "malformed_body")
		writeMobileTokenError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if req.Code == "" || !mobileCodeVerifierPattern.MatchString(req.CodeVerifier) {
		slog.Info("mobile token: rejected request, invalid parameters", "reason", "invalid_parameters")
		writeMobileTokenError(w, http.StatusBadRequest, "invalid_request")
		return
	}

	if h.mobileCodeStore == nil {
		slog.Error("mobile token: code store not configured")
		writeMobileTokenError(w, http.StatusInternalServerError, "server_error")
		return
	}

	ctx := r.Context()
	row, err := h.mobileCodeStore.ConsumeMobileAuthCode(ctx, hashMobileAuthCode(req.Code))
	if errors.Is(err, ErrMobileAuthCodeNotFound) {
		slog.Info("mobile token: refused, unknown code", "reason", "unknown_code")
		writeMobileTokenError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	if err != nil {
		slog.Error("mobile token: consuming code failed", "error", err)
		writeMobileTokenError(w, http.StatusInternalServerError, "server_error")
		return
	}

	if !time.Now().Before(row.ExpiresAt) {
		slog.Info("mobile token: refused, expired code; deleting the session", "reason", "expired_code", "did", row.DID)
		h.deleteRedeemedSession(ctx, row)
		writeMobileTokenError(w, http.StatusBadRequest, "invalid_grant")
		return
	}

	computed := oauth.S256CodeChallenge(req.CodeVerifier)
	if subtle.ConstantTimeCompare([]byte(computed), []byte(row.CodeChallenge)) != 1 {
		slog.Warn("mobile token: refused, verifier does not match the code challenge; deleting the session",
			"reason", "verifier_mismatch", "did", row.DID)
		h.deleteRedeemedSession(ctx, row)
		writeMobileTokenError(w, http.StatusBadRequest, "invalid_grant")
		return
	}

	sealedToken, err := h.client.SealSession(row.DID, row.SessionID, h.client.Config.SealedTokenTTL)
	if err != nil {
		slog.Error("mobile token: sealing session failed; deleting the session", "did", row.DID, "error", err)
		h.deleteRedeemedSession(ctx, row)
		writeMobileTokenError(w, http.StatusInternalServerError, "server_error")
		return
	}

	h.completeLogin(ctx, syntax.DID(row.DID), row.SessionID)
	slog.Info("mobile token: code redeemed", "did", row.DID)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(mobileTokenResponse{
		SealedToken: sealedToken,
		DID:         row.DID,
		SessionID:   row.SessionID,
		Handle:      row.Handle,
	}); err != nil {
		slog.Error("mobile token: writing response failed", "error", err)
	}
}

// deleteRedeemedSession deletes the OAuth session a consumed code named.
func (h *OAuthHandler) deleteRedeemedSession(ctx context.Context, row *MobileAuthCode) {
	did, err := syntax.ParseDID(row.DID)
	if err != nil {
		slog.Error("mobile token: stored code names an invalid DID", "error", err)
		return
	}
	if err := h.store.DeleteSession(context.WithoutCancel(ctx), did, row.SessionID); err != nil {
		slog.Error("mobile token: deleting session failed", "did", row.DID, "error", err)
	}
}

// writeMobileTokenError writes an OAuth-style JSON error body.
func writeMobileTokenError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]string{"error": code}); err != nil {
		slog.Error("mobile token: writing error response failed", "error", err)
	}
}
