//go:build integration

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"

	"Coves/internal/atproto/oauth"
	"Coves/internal/config"
	"Coves/internal/crypto/credentialcipher"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/require"
)

func TestBuildOAuthClientResumesCombinedLogin(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	cfg := &config.Config{}
	cfg.OAuth.PublicURL = "https://coves.test"
	cfg.Identity.PLCURL = "https://plc.example.invalid"
	cfg.Saves.CredentialKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x71}, credentialcipher.KeySize))
	cipher, err := credentialcipher.NewFromBase64(cfg.Saves.CredentialKey)
	require.NoError(t, err)
	key, err := atcrypto.GeneratePrivateKeyP256()
	require.NoError(t, err)
	login := indigooauth.ClientSessionData{
		AccountDID: "did:plc:abcdefghijklmnopqrstuvwx", SessionID: "combined-login",
		HostURL: "https://pds.coves.test", AuthServerURL: "https://pds.coves.test",
		AccessToken: "combined-access", RefreshToken: "combined-refresh", DPoPPrivateKeyMultibase: key.Multibase(),
		Scopes: append(oauthScopes(), "space:social.coves.feed.saves?authority=self&skey=self&action=read&action=create&action=delete&collection=social.coves.feed.bookmark&manage=create"),
	}
	// Combined logins keep only a reference in the ordinary session row.
	reference := login
	reference.AccessToken, reference.RefreshToken, reference.DPoPPrivateKeyMultibase = "sealed:saves-login", "", ""
	reference.Scopes = []string{}
	require.NoError(t, oauth.NewPostgresOAuthStore(db, 0).SaveSession(ctx, reference))
	payload, err := json.Marshal(login)
	require.NoError(t, err)
	sealed, err := cipher.Encrypt(string(payload), "login-session:"+login.AccountDID.String()+":"+login.SessionID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO saves_login_sessions(did,session_id,sealed_session) VALUES ($1,$2,$3)`, login.AccountDID, login.SessionID, sealed)
	require.NoError(t, err)

	client, err := buildOAuthClient(cfg, db)
	require.NoError(t, err)
	session, err := oauth.ResumeSession(ctx, client.ClientApp, login.AccountDID, login.SessionID)
	require.NoError(t, err)
	require.Equal(t, login.Scopes, session.Data.Scopes)
	require.Equal(t, login.AccessToken, session.Data.AccessToken)
}
