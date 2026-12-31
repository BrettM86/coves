//go:build integration

package oauth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

func TestWithdrawalRestartCompetesWithDisconnect(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	p := installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "ordinary-web")
	old := in.grant(t, web)
	for _, name := range []string{"ordinary-phone", "ordinary-tablet"} {
		in.grant(t, in.session(t, savesOwnerDID, name))
	}
	restarted := newSavesCycleInstance(t, f, db)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.Error(t, savesCycleResourceCall(ctx, restarted, withdrawalOwner, old), "retained grants cannot run private work before validation")
	p.holdNextRefresh()
	defer p.releaseRefresh()
	done := make(chan error, 1)
	go func() { done <- restarted.Handler.RevalidateSavesGrants(ctx) }()
	p.awaitHeldRefresh(t)
	ordinary, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	require.NoError(t, restarted.Ordinary.withSessionOperation(ordinary, withdrawalOwner, web.SessionID, func(context.Context) error { return nil }))
	require.NoError(t, withdrawalConfirm(ctx, in))
	require.ErrorIs(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesNotAuthorized)
	fresh := in.grant(t, web)
	p.releaseRefresh()
	select {
	case err := <-done:
		require.Error(t, err, "withdrawn validation must not report success")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.False(t, savesCycleGrantStored(t, in, withdrawalOwner, old))
	require.True(t, savesCycleGrantStored(t, in, withdrawalOwner, fresh))
	require.NoError(t, restarted.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
	require.Empty(t, p.resourceCalls())
}

func TestWithdrawalTemporaryGrantLossRecoversAcrossInstances(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	answer := withdrawalTokenEndpoint(f)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "ordinary-web")
	grant := in.grant(t, web)
	ctx := t.Context()
	answer(http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`)
	require.Error(t, savesCycleResourceCall(ctx, in, withdrawalOwner, grant))
	require.ErrorIs(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesNotAuthorized)
	restarted := newSavesCycleInstance(t, f, db)
	answer(0, "")
	require.NoError(t, restarted.Handler.CheckDueSavesGrants(ctx))
	require.ErrorIs(t, restarted.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesNotAuthorized, "restart respects backoff")
	require.NoError(t, restarted.Handler.RevalidateSavesGrants(ctx))
	require.NoError(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
	count, err := in.Private.DisconnectLapsedSavesEnrollments(ctx, time.Now().Add(31*24*time.Hour))
	require.NoError(t, err)
	require.Zero(t, count, "recovery cleared the original loss")
}
