package users

import (
	"context"
	"fmt"

	"Coves/internal/atproto/pds"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// NewCovesProfileRecordOAuthClientFactory returns the session client factory
// that acts as the user through their stored OAuth session: it loads the
// session, builds the coordinated DPoP client with pds.NewFromOAuthSession and
// checks that the client provides the swap-guarded delete.
func NewCovesProfileRecordOAuthClientFactory(app *oauth.ClientApp) CovesProfileRecordSessionClientFactory {
	return func(ctx context.Context, did, sessionID string) (CovesProfileRecordSessionClient, error) {
		if app == nil {
			return nil, fmt.Errorf("profile record session client: OAuth client not configured")
		}
		accountDID, err := syntax.ParseDID(did)
		if err != nil {
			return nil, fmt.Errorf("profile record session client: parse DID: %w", err)
		}
		session, err := app.Store.GetSession(ctx, accountDID, sessionID)
		if err != nil {
			return nil, fmt.Errorf("profile record session client: load OAuth session: %w", err)
		}
		client, err := pds.NewFromOAuthSession(ctx, app, session)
		if err != nil {
			return nil, fmt.Errorf("profile record session client: %w", err)
		}
		sessionClient, ok := client.(CovesProfileRecordSessionClient)
		if !ok {
			return nil, fmt.Errorf("profile record session client: pds client %T has no swap-guarded delete", client)
		}
		return sessionClient, nil
	}
}
