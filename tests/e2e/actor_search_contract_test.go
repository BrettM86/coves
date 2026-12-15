//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

const (
	searchActorsEndpoint          = "social.coves.actor.searchActors"
	searchActorsTypeaheadEndpoint = "social.coves.actor.searchActorsTypeahead"
)

// actorSearchPage is the slice of searchActors and searchActorsTypeahead the
// contract observes: each returned account's DID.
type actorSearchPage struct {
	Actors []struct {
		DID string `json:"did"`
	} `json:"actors"`
}

// TestActorSearchContract: two native accounts whose handles share their
// first two characters and a run-unique substring. Once people search finds
// both through searchActorsTypeahead (two-character prefix) and searchActors
// (substring), the instance admin bans the second; an anonymous caller then
// gets the first and not the banned one from both endpoints, and both
// responses validate against their lexicons.
func TestActorSearchContract(t *testing.T) {
	p := newPipeline(t)

	// "qzas" + the run prefix is shared by exactly these two handles; "qz" is
	// their two-character prefix and "zas"+run a substring past the first
	// character.
	native := p.IndexedAccount(t, "qzas")
	banned := p.IndexedAccount(t, "qzas")
	prefixQuery := "qz"
	substringQuery := "zas" + testkit.RunPrefix()
	for _, account := range []*testkit.Account{native, banned} {
		require.Truef(t, strings.HasPrefix(account.Handle, prefixQuery) && strings.Contains(account.Handle[1:], substringQuery),
			"handle %s must start with %q and contain %q", account.Handle, prefixQuery, substringQuery)
	}

	queries := []struct {
		endpoint string
		values   url.Values
	}{
		{searchActorsTypeaheadEndpoint, url.Values{"q": {prefixQuery}, "limit": {"100"}}},
		{searchActorsEndpoint, url.Values{"q": {substringQuery}, "limit": {"50"}}},
	}
	search := func(endpoint string, values url.Values) ([]string, json.RawMessage, error) {
		var raw json.RawMessage
		if err := p.AppView.Query(context.Background(), endpoint, values, &raw); err != nil {
			return nil, nil, err
		}
		var page actorSearchPage
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, nil, err
		}
		dids := make([]string, 0, len(page.Actors))
		for _, actor := range page.Actors {
			dids = append(dids, actor.DID)
		}
		return dids, raw, nil
	}

	p.Await(t, "people search to find both accounts by prefix and by substring", func() (bool, error) {
		for _, query := range queries {
			dids, _, err := search(query.endpoint, query.values)
			if err != nil {
				return false, err
			}
			if !slices.Contains(dids, native.DID) || !slices.Contains(dids, banned.DID) {
				return false, nil
			}
		}
		return true, nil
	}, withReadCadence())

	admin := testkit.ModerationAdmin(t, 1)
	adminView := p.AppView.As(p.AppView.SignIn(t, admin))
	var ban accountBanMutation
	err := adminView.Procedure(t.Context(), banAccountMethod, map[string]any{
		"subject":         banned.DID,
		"expectedVersion": "v0",
		"idempotencyKey":  testkit.UniqueID(t),
		"reason":          "social.coves.moderation.defs#reasonSpam",
	}, &ban)
	require.NoError(t, err, "the instance admin bans the second account")
	require.Equal(t, "applied", ban.Outcome)

	for _, query := range queries {
		dids, raw, err := search(query.endpoint, query.values)
		require.NoErrorf(t, err, "anonymous %s after the ban", query.endpoint)
		require.Containsf(t, dids, native.DID, "%s still returns the native account", query.endpoint)
		require.NotContainsf(t, dids, banned.DID, "%s leaves out the instance-banned account", query.endpoint)
		requireClassificationLexiconOutput(t, raw, query.endpoint)
	}
}
