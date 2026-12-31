//go:build integration

package oauth

import (
	"context"
	"testing"

	"Coves/tests/testkit"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/require"
)

func TestSavesRefreshCoordinatesAcrossConnections(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	provider := installSavesCycleProvider(t, f)
	first, second := newSavesCycleInstance(t, f, db), newSavesCycleInstance(t, f, db)
	grant := first.grant(t, first.session(t, savesOwnerDID, "ordinary-web"))
	ctx := context.Background()
	provider.holdNextRefresh()
	defer provider.releaseRefresh()
	owner := make(chan error, 1)
	go func() { owner <- savesCycleResourceCall(ctx, first, savesOwnerDID, grant) }()
	provider.awaitHeldRefresh(t)

	done := make(chan struct{})
	var loaded string
	var err error
	go func() {
		defer close(done)
		err = RunSessionOperation(ctx, second.Handler.savesClientApp(second.Private), savesOwnerDID, grant, func(session *indigooauth.ClientSession) error {
			loaded = session.Data.RefreshToken
			_, refreshErr := session.RefreshTokens(ctx)
			return refreshErr
		})
	}()
	waited := awaitSavesLockWaiters(t, db, 1, done)
	provider.releaseRefresh()
	<-done
	require.NoError(t, <-owner)
	require.True(t, waited, "the second connection must wait for rotation before loading the grant")
	require.NoError(t, err)
	require.Equal(t, "saves-refreshed-refresh-1", loaded)
	saved, err := first.Private.GetSession(ctx, savesOwnerDID, grant)
	require.NoError(t, err)
	require.Equal(t, "saves-refreshed-refresh-2", saved.RefreshToken)
}
