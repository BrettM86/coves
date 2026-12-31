//go:build integration

package oauth

import (
	"context"
	"testing"
	"time"

	"Coves/internal/atproto/spaces"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"
)

func TestBrokerDurableOwnerCooldown(t *testing.T) {
	ctx := t.Context()
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	key, err := atcrypto.GeneratePrivateKeyP256()
	require.NoError(t, err)
	start := func() *savesCycleInstance {
		in := newSavesCycleInstance(t, f, db)
		require.NoError(t, in.Client.ClientApp.Config.SetClientSecret(key, "test-key"))
		return in
	}
	in := start()
	list := func(want ...string) {
		t.Helper()
		got, err := in.Handler.SavesBrokerCatalogue(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, want, got)
	}
	request := func(space string, allowed bool, excluded ...string) string {
		t.Helper()
		var sent spaces.Proof
		err := in.Handler.AuthorizeSavesSpace(ctx, space, excluded, func(_ context.Context, _ string, owner syntax.DID, _ SavesResourceRequest) (string, error) {
			require.True(t, allowed, "retired, unmanaged or excluded work reached the PDS")
			require.Equal(t, "at:space/"+owner.String()+"/social.coves.feed.saves/self", space)
			return "delegation", nil
		}, func(p spaces.Proof) error {
			require.True(t, allowed, "obsolete proof escaped the reply guard")
			sent = p
			return nil
		})
		if !allowed {
			require.Error(t, err)
			return ""
		}
		require.NoError(t, err)
		require.Equal(t, "delegation", sent.DelegationToken)
		require.NotEmpty(t, sent.GrantID)
		return sent.GrantID
	}
	record := func(space string) {
		t.Helper()
		work := discoveryDue(t, in)
		require.Len(t, work, 1)
		require.NoError(t, in.Handler.RecordSavesSpace(ctx, work[0], space))
	}
	web := in.session(t, savesOwnerDID, "owner-web")
	in.grant(t, web)
	record(discoverySpaceURI)
	list(discoverySpaceURI)
	old := request(discoverySpaceURI, true)
	request(discoverySpaceURI+"x", false)
	require.NoError(t, withdrawalConfirm(t.Context(), in))
	list()
	request(discoverySpaceURI, false)
	_, pending := withdrawalPending(t, in.Private)
	require.Len(t, pending, 1)
	_, err = in.Private.CleanupExpiredSavesAuthorizations(ctx, time.Hour)
	require.NoError(t, err)
	returning := in.session(t, savesOwnerDID, "fresh")
	in.grant(t, returning)
	record(discoverySpaceURI)
	require.NoError(t, in.Private.EraseSaves(ctx, pending[0]))
	list()
	in = start()
	request(discoverySpaceURI, false)
	require.NoError(t, in.Handler.RevalidateSavesGrants(ctx))
	const peer = "at:space/" + savesModeratorDID + "/social.coves.feed.saves/self"
	withdrawalEnrollPeers(t, f, db, in)
	record(peer)
	list(peer)
	request(discoverySpaceURI, false)
	request(peer, true)

	// Advance only this owner's retry deadline, with no receipt, event or
	// evidence about upstream credentials. Leave the real DB clock alone.
	res, err := db.ExecContext(ctx, `UPDATE saves_broker_recovery SET retry_after=clock_timestamp()-interval '1 second'
		WHERE origin=$1 AND owner_did=$2 AND retry_after>clock_timestamp()`, savesOrigin, savesOwnerDID)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	list(peer, discoverySpaceURI)
	fresh := request(discoverySpaceURI, true, old)
	require.NotEqual(t, old, fresh)
	request(discoverySpaceURI, false, fresh)
	require.Equal(t, fresh, request(discoverySpaceURI, true), "exclusions last one attempt")
	_, err = in.Private.CleanupExpiredSavesAuthorizations(ctx, time.Hour)
	require.NoError(t, err)
	var recovering bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM saves_broker_recovery
		WHERE origin=$1 AND owner_did=$2)`, savesOrigin, savesOwnerDID).Scan(&recovering))
	require.True(t, recovering, "retry and successful delegation cannot clear the fresh-import requirement")
	require.NoError(t, withdrawalConfirm(t.Context(), in))
	in.grant(t, in.session(t, savesOwnerDID, "third"))
	record(discoverySpaceURI)
	list(peer)
	request(discoverySpaceURI, false)
	request(peer, true)
}
