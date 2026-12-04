//go:build dev

package oauth

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B4: the dev login start requests exactly the base scopes. Dev-tagged
// because the real DevAuthResolver only exists in -tags dev builds (the
// default build has a panicking stub); scripts/ci-runner.sh runs this
// package under -tags dev.
func TestStartDevAuthFlow_RequestsOnlyBaseScopes(t *testing.T) {
	cases := []struct {
		name   string
		pdsURL string
	}{
		{"DID document on pds.coves.me", "https://pds.coves.me"},
		{"DID document on another PDS", "https://pds.example.net"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newScopeLoginFixture(t)
			const did = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
			fixture.AddAccount(did, "alice.example.com", tc.pdsURL)
			resolver := &DevAuthResolver{Client: fixture.Client.ClientApp.Client}
			_, err := resolver.StartDevAuthFlow(context.Background(), fixture.Client, did, fixture.Directory)
			require.NoError(t, err)
			scopes := fixture.PARScopes()
			require.Len(t, scopes, 1)
			assert.ElementsMatch(t, []string{"atproto", "transition:generic"}, scopes[0])
		})
	}
}
