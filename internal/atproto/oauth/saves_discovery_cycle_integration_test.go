//go:build integration

package oauth

import (
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

func TestDiscoveryConcurrentResultsAndDelayedCleanup(t *testing.T) {
	for _, action := range []string{"disconnect", "delete"} {
		t.Run(action, func(t *testing.T) {
			db := testkit.DB(t)
			ctx := t.Context()
			f := newSavesFixture(t)
			installSavesCycleProvider(t, f)
			in := newSavesCycleInstance(t, f, db)
			web := in.session(t, savesOwnerDID, "web")
			in.grant(t, web)
			due := discoveryDue(t, in)
			require.Len(t, due, 1)
			first := due[0]
			second := first
			second.GrantSessionID = in.grant(t, in.session(t, savesOwnerDID, "peer"))
			record := func(w SavesGrantWork) error { return in.Handler.RecordSavesSpace(ctx, w, discoverySpaceURI) }
			require.ErrorIs(t, in.Handler.RecordSavesSpace(ctx, first, discoverySpaceURI+"x"), ErrSavesNotAuthorized)
			var a, b error
			start := make(chan struct{})
			savesCycleTogether(func(<-chan struct{}) { close(start) }, func() { <-start; a = record(first) }, func() { <-start; b = record(second) })
			require.NoError(t, a)
			require.NoError(t, b)
			require.Equal(t, 1, discoveryRetained(t, db))
			require.NoError(t, in.Private.RecordSavesCheck(ctx, savesCycleGrantRecord(t, in, withdrawalOwner, second.GrantSessionID).State, 0))
			require.ErrorIs(t, record(second), ErrSavesNotAuthorized)
			require.NoError(t, withdrawalConfirm(t.Context(), in))
			if action == "delete" {
				// Reproduce fence replacement here; the real deletion path is
				// exercised in postgres_test (users imports oauth).
				_, err := db.ExecContext(ctx, `DELETE FROM saves_enrollment_fences WHERE owner_did=$1`, savesOwnerDID)
				require.NoError(t, err)
			}
			_, jobs := withdrawalPending(t, in.Private)
			require.Len(t, jobs, 1)
			in.grant(t, in.session(t, savesOwnerDID, "new"))
			fresh := discoveryDue(t, in)
			require.Len(t, fresh, 1)
			if action == "delete" {
				require.Equal(t, first.Generation, fresh[0].Generation)
				require.NotEqual(t, first.Incarnation, fresh[0].Incarnation)
			}
			require.ErrorIs(t, record(first), ErrSavesNotAuthorized)
			first.GrantSessionID = fresh[0].GrantSessionID
			require.ErrorIs(t, record(first), ErrSavesNotAuthorized)
			require.Empty(t, discoveryCatalogue(t, in))
			require.NoError(t, record(fresh[0]))
			require.NoError(t, in.Private.EraseSaves(ctx, jobs[0]))
			require.Equal(t, 1, discoveryRetained(t, db))
			require.Equal(t, []SavesSpaceEntry{{OwnerDID: withdrawalOwner, Space: discoverySpaceURI}}, discoveryCatalogue(t, in))
		})
	}
}
