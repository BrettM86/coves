package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"

	"github.com/go-chi/chi/v5"

	"Coves/internal/api/handlers/actor"
	"Coves/internal/api/middleware"
	"Coves/internal/api/routes"
	"Coves/internal/core/saves"
	"Coves/internal/db/postgres/savesindex"
)

func (a *application) savedTokens() saves.PageTokens {
	if !a.cfg.Saves.AuthorizationEnabled || a.oauthHandler == nil || a.oauthHandler.SavesDiscoveryWake() == nil {
		return saves.PageTokens{}
	}
	key, err := base64.StdEncoding.DecodeString(a.cfg.Saves.CredentialKey)
	if err != nil || len(key) != 32 {
		return saves.PageTokens{}
	}
	// Separate the page token secret from the credential encryption key.
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("social.coves.saves.page-tokens.v1"))
	return saves.PageTokens(mac.Sum(nil))
}

func (a *application) savedHandler() actor.GetSavedHandler {
	tokens := a.savedTokens()
	if tokens == (saves.PageTokens{}) {
		return actor.GetSavedHandler{}
	}
	return actor.GetSavedHandler{
		Pages: saves.PageService{
			Access: a.oauthHandler, Discovery: newSavesDiscovery(a.oauthHandler), Tokens: tokens,
			Groups: func(ctx context.Context, w saves.GrantWork, filter string, limit int, pos saves.Position) ([]saves.Group, saves.Position, error) {
				return savesindex.Groups(ctx, a.db, w, filter, limit, pos)
			},
		},
		Hydrator: actor.SavedHydrator{
			ReadState: a.oauthHandler.SavesReadState, Tokens: tokens,
			Targets: a.postRepo.SavedTargets, Identities: a.postRepo.SavedIdentities,
			Posts: a.postRepo.GetViewsByURIs, Comments: a.commentService.GetCommentViewsByURIs,
			Votes: a.voteService, Authority: a.moderationAuthority,
			Communities: a.communityViewer(), InstanceDID: a.cfg.Instance.DID,
		},
	}
}

func registerSavedRoute(r chi.Router, auth *middleware.OAuthAuthMiddleware, handler actor.GetSavedHandler) {
	r.With(auth.RequirePrivateAuth).Get(routes.GetSavedPath, handler.HandleGetSaved)
}
