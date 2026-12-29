//go:build e2e

package e2e

import (
	"context"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

func TestProfileWriteThroughContract(t *testing.T) {
	p := newPipeline(t)
	account := p.IndexedAccount(t, "editsave")
	client := p.AppView.As(p.AppView.SignIn(t, account))
	marker := p.IndexedAccount(t, "editmarker")
	// Signup backfill can satisfy the first wait. Only ingestion can apply
	// the second name and drain the repo's sign-in write before the edit.
	for _, prefix := range []string{"arming ", "pre-edit "} {
		standing := prefix + testkit.UniqueID(t)
		account.PutRecord(t, profileCollection, "self", map[string]any{
			"$type": profileCollection, "displayName": standing,
		})
		awaitDisplayName(t, p, account.DID, standing, "the edited account's "+prefix+"profile")
	}
	before := p.counters(t, "users")
	name := "Edit " + testkit.UniqueID(t)
	const bio = "Saved through updateProfile"
	save := func(fields map[string]string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), contractBudget)
		defer cancel()
		var saved struct{ URI, CID string }
		require.NoError(t, client.Procedure(ctx, "social.coves.actor.updateProfile", fields, &saved))
		require.Equal(t, "at://"+account.DID+"/social.coves.actor.profile/self", saved.URI)
		require.NotEmpty(t, saved.CID)
		return saved.CID
	}
	check := func(cid, description string) {
		t.Helper()
		view, err := p.Profile(t.Context(), account.DID)
		require.NoError(t, err)
		require.Equal(t, account.DID, view.DID)
		require.Equal(t, name, view.DisplayName)
		require.Equal(t, description, view.Description)
		record := account.GetRecord(t, profileCollection, "self")
		require.Equal(t, cid, record.CID)
		require.Equal(t, name, record.Value["displayName"])
		require.Equal(t, description, record.Value["description"])
	}
	fullCID := save(map[string]string{"displayName": name, "description": bio})
	check(fullCID, bio) // Single immediate read; polling would conceal a missing write-through.
	// The users consumer handles same-repo commits in order. This direct PDS
	// block can only become visible after it has handled the profile edit.
	block := account.PutRecord(t, actorBlockCollection, testkit.TID(), blockRecord(actorBlockCollection, marker.DID))
	p.Await(t, "the viewer's block written after the profile edit", func() (bool, error) {
		var view struct{ Viewer struct{ Blocking string } }
		err := client.Query(t.Context(), "social.coves.actor.getProfile", url.Values{"actor": {marker.DID}}, &view)
		return view.Viewer.Blocking == block.URI, err
	}, withReadCadence())
	require.Equal(t, before.DeadLettered, p.counters(t, "users").DeadLettered)
	check(fullCID, bio)

	// An API edit merges omitted fields from the standing record before saving.
	const editedBio = "Only the description changed"
	editCID := save(map[string]string{"description": editedBio})
	check(editCID, editedBio)
}
