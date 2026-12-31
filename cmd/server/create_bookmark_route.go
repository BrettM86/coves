package main

import (
	"context"
	"log/slog"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/go-chi/chi/v5"

	"Coves/internal/api/handlers/feed"
	"Coves/internal/api/middleware"
	"Coves/internal/api/routes"
	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/saves"
)

func (a *application) createBookmarkHandler() feed.CreateBookmarkHandler {
	tokens := a.savedTokens()
	if tokens == (saves.PageTokens{}) {
		return feed.CreateBookmarkHandler{}
	}
	// Construct once at registration: the service serializes mutations across requests.
	return feed.CreateBookmarkHandler{Service: a.newSaveService(tokens, a.oauthHandler)}
}

type bookmarkAuthorization interface {
	saves.PageAccess
	saves.Catalogue
	WithSavesDiscovery(context.Context, saves.GrantWork, string, func(context.Context, string, oauth.SavesResourceRequest) error) error
	WithSavesProvision(context.Context, saves.GrantWork, string, func(context.Context, string, oauth.SavesResourceRequest) error) error
	WithSavesBookmark(context.Context, saves.GrantWork, string, func(context.Context, string, oauth.SavesResourceRequest) error) error
	SavesKeyHistory(context.Context, saves.GrantWork, []saves.Identity) (map[string]bool, error)
}

func (a *application) newSaveService(tokens saves.PageTokens, auth bookmarkAuthorization) *saves.SaveService {
	return &saves.SaveService{
		Tokens: tokens,
		Provisioner: saves.Provisioner{
			Access: auth,
			Discovery: func(session string) *saves.Discovery {
				return savesDiscoveryWithGrant(auth, func(ctx context.Context, w saves.GrantWork, op func(context.Context, string, oauth.SavesResourceRequest) error) error {
					return auth.WithSavesDiscovery(ctx, w, session, op)
				})
			},
			Visible: func(ctx context.Context, subject, viewer string) (bool, error) {
				targets, err := a.postRepo.SavedTargets(ctx, []string{subject}, viewer)
				_, visible := targets[subject]
				return visible, err
			},
			Create: func(ctx context.Context, w saves.GrantWork, session string) error {
				return auth.WithSavesProvision(ctx, w, session, func(ctx context.Context, host string, send oauth.SavesResourceRequest) error {
					return pds.CreateSavesSpace(ctx, host, w.OwnerDID, send)
				})
			},
		},
		Observe: bookmarkOperation(auth, pds.ObserveBookmarks),
		Create:  bookmarkOperation(auth, pds.CreateBookmark),
		Verify:  bookmarkOperation(auth, pds.VerifyBookmark),
		Delete: func(ctx context.Context, w saves.GrantWork, session, key string) error {
			return auth.WithSavesBookmark(ctx, w, session, func(ctx context.Context, host string, send oauth.SavesResourceRequest) error {
				return pds.DeleteBookmark(ctx, host, w.OwnerDID, send, key)
			})
		},
		CheckAbsent: bookmarkOperation(auth, pds.CheckBookmarkAbsent),
		Indexed:     a.postRepo.SavedIdentities,
		KeyHistory:  auth.SavesKeyHistory,
		SyncIssue: func(context.Context, saves.GrantWork) {
			slog.Warn("private bookmark sync discrepancy")
		},
	}
}

func bookmarkOperation[Input, Output any](auth bookmarkAuthorization,
	operation func(context.Context, string, syntax.DID, oauth.SavesResourceRequest, Input) (Output, error),
) func(context.Context, saves.GrantWork, string, Input) (Output, error) {
	return func(ctx context.Context, w saves.GrantWork, session string, input Input) (Output, error) {
		var result Output
		err := auth.WithSavesBookmark(ctx, w, session, func(ctx context.Context, host string, send oauth.SavesResourceRequest) error {
			var err error
			result, err = operation(ctx, host, w.OwnerDID, send, input)
			return err
		})
		return result, err
	}
}

func registerCreateBookmarkRoute(r chi.Router, auth *middleware.OAuthAuthMiddleware, handler feed.CreateBookmarkHandler) {
	private := r.With(auth.RequirePrivateAuth)
	private.Post(routes.CreateBookmarkPath, handler.HandleCreateBookmark)
	private.Post(routes.DeleteBookmarkPath, handler.HandleDeleteBookmark)
}
