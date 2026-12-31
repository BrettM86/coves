package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The optional saves request is exactly atproto plus the owner-only saves
// Space scope, and stays out of the ordinary oauthScopes().
func TestPrivateSavesOAuthScopesStaySeparateFromOrdinaryScopes(t *testing.T) {
	assert.Equal(t, []string{
		"atproto",
		"space:social.coves.feed.saves?authority=self&skey=self&action=read&action=create&action=delete&collection=social.coves.feed.bookmark&manage=create",
	}, savesOAuthScopes())
	for _, scope := range oauthScopes() {
		assert.False(t, strings.HasPrefix(scope, "space:"), "ordinary scopes must not carry saves access: %s", scope)
	}
}
