package main

import (
	"testing"

	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The command resumes the SAME sessions cmd/server mints. In dev mode the
// loopback client_id embeds the declared scopes, so any list other than the
// server's changes the client_id: a refresh then fails with invalid_grant and
// the session is deleted, signing the user out. The two lists must be equal,
// and cmd/server's own test cannot check it — it is a different package.
func TestOAuthScopes_MatchTheServerScopeList(t *testing.T) {
	commandScopes := oauthScopes()

	require.NotEmpty(t, commandScopes)
	assert.Equalf(t, serverOAuthScopesForComparison(), commandScopes,
		"the backfill's OAuth scope list has drifted from cmd/server's. In dev mode the scope list is part of the loopback client_id, so a "+
			"refresh through this command sends a client_id the stored session was not issued to and the PDS deletes the session.\n"+
			"command: %v\nserver:  %v", commandScopes, serverOAuthScopesForComparison())
}

// serverOAuthScopesForComparison is cmd/server's oauthScopes() transcribed. It
// is a literal copy on purpose: the two binaries are different packages, so the
// only way to compare them in a test is to state one of them here and let this
// assertion fail when either moves.
func serverOAuthScopesForComparison() []string {
	return []string{
		"atproto",
		"blob:*/*",
		"repo:social.coves.community.postv2?action=create&action=update&action=delete",
		"repo:social.coves.community.post?action=create&action=update&action=delete",
		"repo:social.coves.community.comment?action=create&action=update&action=delete",
		"repo:social.coves.community.profile?action=create&action=update&action=delete",
		"repo:social.coves.community.subscription?action=create&action=update&action=delete",
		"repo:social.coves.actor.profile?action=create&action=update&action=delete",
		"repo:social.coves.feed.vote?action=create&action=delete",
		"repo:social.coves.actor.block?action=create&action=delete",
		communities.CommunityBlockOAuthScope,
	}
}
