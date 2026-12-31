//go:build integration

package oauth

import (
	"database/sql"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const discoverySpaceURI = "at:space/" + savesOwnerDID + "/social.coves.feed.saves/self"

func discoveryDue(t *testing.T, in *savesCycleInstance) []SavesGrantWork {
	t.Helper()
	works, err := in.Handler.SavesDiscoveryWork(t.Context())
	require.NoError(t, err)
	return works
}

func discoveryCatalogue(t *testing.T, in *savesCycleInstance) []SavesSpaceEntry {
	t.Helper()
	entries, err := in.Private.SavesCatalogue(t.Context(), savesOrigin)
	require.NoError(t, err)
	return entries
}

// A filtered catalogue alone cannot prove physical erasure.
func discoveryRetained(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM saves_catalogue WHERE owner_did=$1 AND origin=$2`, savesOwnerDID, savesOrigin).Scan(&count))
	return count
}

// Activation makes discovery due and an absent Space keeps it due. After
// another instance creates the Space, the scheduled retry, here on a
// restarted instance once revalidated, records one durable entry that a
// repeated result does not duplicate. Confirmed revocation excludes it at once,
// a stale result cannot add it back, and erasure removes it.
func TestDiscoveryCatalogueKeepsOneEntryUntilWithdrawalAndErasure(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	ctx := t.Context()
	web := in.session(t, savesOwnerDID, "ordinary-web")
	assert.Empty(t, discoveryDue(t, in), "nothing is due before enrollment")

	grant := in.grant(t, web)
	due := discoveryDue(t, in)
	require.Equal(t, []string{savesOwnerDID + "|" + grant}, discoveryWorkGrants(due), "activation makes discovery due")
	first := due[0]
	require.NotEmpty(t, first.Incarnation)
	require.Equal(t, savesOrigin, first.Origin)
	require.Equal(t, savesCycleGrantRecord(t, in, withdrawalOwner, grant).Generation, first.Generation)
	assert.Equal(t, []string{savesOwnerDID + "|" + grant}, discoveryWorkGrants(discoveryDue(t, in)), "an absent Space stays due")

	restarted := newSavesCycleInstance(t, f, db)
	assert.Empty(t, discoveryDue(t, restarted), "a restarted instance schedules nothing before revalidation")
	require.NoError(t, restarted.Handler.RevalidateSavesGrants(ctx))
	retry := discoveryDue(t, restarted)
	require.Equal(t, []string{savesOwnerDID + "|" + grant}, discoveryWorkGrants(retry), "revalidation makes the absent Space due again")
	require.NoError(t, restarted.Handler.RecordSavesSpace(ctx, retry[0], discoverySpaceURI))
	require.NoError(t, in.Handler.RecordSavesSpace(ctx, first, discoverySpaceURI), "a repeated positive result is accepted")

	want := []SavesSpaceEntry{{OwnerDID: withdrawalOwner, Space: discoverySpaceURI}}
	assert.Equal(t, want, discoveryCatalogue(t, in))
	reader := newSavesCycleInstance(t, f, db)
	require.NoError(t, reader.Handler.RevalidateSavesGrants(ctx))
	assert.Equal(t, want, discoveryCatalogue(t, reader), "the entry is durable")
	assert.Empty(t, discoveryDue(t, in), "a discovered Space is not due again")
	assert.Equal(t, 1, discoveryRetained(t, db), "membership is stored once")

	require.NoError(t, withdrawalConfirm(ctx, in))
	assert.Empty(t, discoveryCatalogue(t, in), "Confirmed revocation excludes the Space immediately")
	assert.ErrorIs(t, in.Handler.RecordSavesSpace(ctx, first, discoverySpaceURI), ErrSavesNotAuthorized)
	assert.Empty(t, discoveryCatalogue(t, in), "a stale result cannot add the Space back")
	assert.Empty(t, discoveryDue(t, in))

	_, pending := withdrawalPending(t, in.Private)
	require.Len(t, pending, 1)
	require.NoError(t, in.Private.EraseSaves(ctx, pending[0]))
	assert.Zero(t, discoveryRetained(t, db), "erasure physically removes the catalogue entry")
}
