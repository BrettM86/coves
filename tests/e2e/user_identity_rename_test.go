//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"Coves/tests/testkit"
)

// Reassign an abandoned handle, then edit its former owner's profile. Both
// handle and DID queries must follow the two repositories independently.
func TestUserIdentityRenameThroughPipeline(t *testing.T) {
	p := newPipeline(t)
	a, b := p.IndexedAccount(t, "idrename"), p.IndexedAccount(t, "idreuse")
	first := ProfileView{DID: a.DID, Handle: a.Handle, DisplayName: "First owner", Description: "First repository"}
	second := ProfileView{DID: b.DID, Handle: b.Handle, DisplayName: "Second owner", Description: "Second repository"}
	write := func(account *testkit.Account, view ProfileView) {
		t.Helper()
		account.PutRecord(t, profileCollection, "self", map[string]any{
			"$type": profileCollection, "displayName": view.DisplayName, "description": view.Description,
		})
	}
	await := func(want ProfileView) {
		t.Helper()
		for _, actor := range []string{want.DID, want.Handle} {
			p.Await(t, fmt.Sprintf("getProfile(%s) = %+v", actor, want), func() (bool, error) {
				view, err := p.Profile(t.Context(), actor)
				if err != nil {
					return testkit.PendingIfNotFound(err)
				}
				return view == want, nil
			})
		}
	}
	rename := func(account *testkit.Account, want ProfileView) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), contractBudget)
		defer cancel()
		if err := account.XRPC().Procedure(ctx, "com.atproto.identity.updateHandle", map[string]string{"handle": want.Handle}, nil); err != nil {
			t.Fatalf("rename %s on the PDS: %v", account.DID, err)
		}
		await(want)
		p.Await(t, fmt.Sprintf("getProfile(%s) to return 404", account.Handle), func() (bool, error) {
			_, err := p.Profile(t.Context(), account.Handle)
			if testkit.IsStatus(err, http.StatusNotFound) {
				return true, nil
			}
			return false, err
		})
	}
	write(a, first)
	write(b, second)
	await(first)
	await(second)
	first.Handle = p.PDS.Endpoint.Handle(testkit.UniqueIDWithPrefix(t, "idrenamed"))
	rename(a, first)
	second.Handle = a.Handle
	rename(b, second)
	await(first)

	first.DisplayName, first.Description = "First edited", "After handle reuse"
	write(a, first)
	await(first)
	await(second)
}
