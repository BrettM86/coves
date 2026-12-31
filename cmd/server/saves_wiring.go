package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/spaces"
	"Coves/internal/crypto/credentialcipher"
)

// savesOAuthScopes is the optional saves request: atproto plus owner-only
// whole-Space read, creation of the personal saves Space, and the bookmark
// writes. Keep it out of oauthScopes(): login adds it only for eligible owners.
func savesOAuthScopes() []string {
	return []string{
		"atproto",
		oauth.SavesScope,
	}
}

// savesAuthorizationOptions enables optional saves authorization only when
// not explicitly disabled, the dedicated saves credential key
// parses and the local archive is admitted. On failure sign-in is
// unaffected either way. Disconnect and logout keep retiring whatever saves
// authorizations exist, with or without enrollment and key, since that needs
// only metadata.
func (a *application) savesAuthorizationOptions() []oauth.OAuthHandlerOption {
	saves := a.cfg.Saves
	cipher, err := savesCredentialCipher(saves.CredentialKey)
	store := oauth.NewPostgresSavesAuthorizationStore(a.db, cipher)
	withdrawalOnly := []oauth.OAuthHandlerOption{oauth.WithSavesAuthorization(oauth.SavesAuthorizationConfig{
		Store: store, Scopes: savesOAuthScopes(),
	})}
	if !saves.AuthorizationEnabled || saves.CredentialKey == "" {
		return withdrawalOnly
	}
	if err != nil {
		slog.Error("private saves authorization disabled: dedicated credential key unusable", "error", err)
		return withdrawalOnly
	}
	// Metadata-only construction has no database. The restore procedure
	// clears archive verification while retaining the checkpoint.
	if a.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		id := store.VerifiedArchiveID(ctx, publicURLOrigin(a.cfg.OAuth.PublicURL))
		if id == "" || (saves.BrokerURL != "" && spaces.LiveArchiveID(ctx, saves.BrokerURL) != id) {
			slog.Warn("private saves authorization disabled: archive admission not verified")
			return withdrawalOnly
		}
	}
	return []oauth.OAuthHandlerOption{oauth.WithSavesAuthorization(oauth.SavesAuthorizationConfig{
		PilotFile:      saves.PilotFile,
		Scopes:         savesOAuthScopes(),
		ConsentVersion: saves.ConsentVersion,
		Store:          store,
	})}
}

func savesCredentialCipher(key string) (*credentialcipher.Cipher, error) {
	if key == "" {
		return nil, fmt.Errorf("SAVES_CREDENTIAL_KEY is not set")
	}
	return credentialcipher.NewFromBase64(key)
}
