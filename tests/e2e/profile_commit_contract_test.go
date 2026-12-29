//go:build e2e

package e2e

import "testing"

func TestOrderedProfileDeleteAndReplaceThroughPipeline(t *testing.T) {
	p := newPipeline(t)
	account := p.IndexedAccount(t, "selfchange")
	for _, name := range []string{"First", "", "Replacement"} {
		description := ""
		if name == "" {
			account.DeleteExistingRecord(t, profileCollection, "self")
		} else {
			if name == "First" {
				description = "Only on the first profile"
			}
			record := map[string]any{"$type": profileCollection, "displayName": name}
			if description != "" {
				record["description"] = description
			}
			account.PutRecord(t, profileCollection, "self", record)
		}
		p.Await(t, "profile view after self change: "+name, func() (bool, error) {
			view, err := p.Profile(t.Context(), account.DID)
			return view.DID == account.DID && view.Handle == account.Handle && view.DisplayName == name && view.Description == description, err
		}, withReadCadence())
	}
}
