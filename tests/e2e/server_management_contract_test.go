//go:build e2e

package e2e

import (
	"net/http"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// TestModerationServerBanManagementContract temporarily bans the primary CI PDS.
// A post by an author on the second PDS remains a readable thread throughout.
func TestModerationServerBanManagementContract(t *testing.T) {
	const (
		ban  = "social.coves.moderation.banServer"
		lift = "social.coves.moderation.unbanServer"
		list = "social.coves.moderation.listServerBans"
	)
	ctx := t.Context()
	p := newPipeline(t)
	owner := p.IndexedAccount(t, "sbmo")
	moderator := p.IndexedAccount(t, "sbmm")
	ownerView := p.AppView.As(p.AppView.SignIn(t, owner))
	moderatorView := p.AppView.As(p.AppView.SignIn(t, moderator))
	admin := p.AppView.As(p.AppView.SignIn(t, testkit.ModerationAdmin(t, 1)))
	var hosted struct{ DID string }
	require.NoError(t, ownerView.Procedure(ctx, "social.coves.community.create", map[string]any{
		"name": testkit.UniqueIDWithPrefix(t, "sbmc"), "description": "Community for server-ban permissions",
	}, &hosted))
	putOnRoster(t, ctx, ownerView, moderatorView, hosted.DID, moderator.DID)
	community := indexedCommunity(t, p, "sbmt", owner.DID)
	post := indexedPost(t, p, community, owner, "existing local post")
	remote := testkit.NewFederatedPDS(t)
	writer := remoteActor(t, remote, "sbmr")
	requireRemoteHost(t, remote, writer.DID)
	thread := indexedPost(t, p, community, writer, "unaffected remote thread")
	visible := func(want bool) {
		t.Helper()
		view, err := p.Post(ctx, post.URI)
		require.NoError(t, err)
		require.Equal(t, !want, view.NotFound)
		if want {
			require.Equal(t, post.URI, view.URI)
			require.NotNil(t, view.Record)
		}
	}
	visible(true)
	input := map[string]string{"hostname": "localhost", "reason": "social.coves.moderation.defs#reasonSpam"}
	target := map[string]string{"hostname": "localhost"}
	_ = requireXRPCRefusal(t, moderatorView.Query(ctx, list, nil, nil), http.StatusForbidden, "Forbidden", "moderator list")
	active := true
	defer func() {
		if active {
			require.NoError(t, admin.Procedure(ctx, lift, target, nil), "restore primary PDS")
		}
	}()
	_ = requireXRPCRefusal(t, moderatorView.Procedure(ctx, ban, input, nil), http.StatusForbidden, "Forbidden", "moderator ban")
	require.NoError(t, admin.Procedure(ctx, ban, input, nil))
	_ = requireXRPCRefusal(t, moderatorView.Procedure(ctx, lift, target, nil), http.StatusForbidden, "Forbidden", "moderator lift")
	var current struct{ Bans []map[string]any }
	require.NoError(t, admin.Query(ctx, list, nil, &current))
	require.Len(t, current.Bans, 1)
	require.Equal(t, "localhost", current.Bans[0]["hostname"])
	require.NotContains(t, current.Bans[0], "kind")
	visible(false)
	_ = requireXRPCRefusal(t, submitPost(admin, community.DID, "refused admin post"), http.StatusForbidden, "Banned", "admin on banned PDS")

	// The exact placeholder proves the consumer processed this record. Checking
	// again after lift distinguishes permanent refusal from a read-time filter.
	newcomer := p.PDS.CreateAccount(t)
	write := func(text string) string {
		t.Helper()
		key := testkit.TID()
		newcomer.PutRecord(t, commentCollection, key, commentRecord(thread, thread, text))
		return commentURI(newcomer.DID, key)
	}
	refused := write("refused direct reply")
	p.Await(t, "the direct reply becomes a moderator placeholder", func() (bool, error) {
		tree, err := p.Thread(ctx, thread.URI, nil)
		node, found := tree.find(refused)
		return found && node.Comment.IsDeleted && node.Comment.Record == nil && node.Comment.DeletionReason != nil && *node.Comment.DeletionReason == "moderator", err
	}, withReadCadence())
	require.NoError(t, admin.Procedure(ctx, lift, target, nil))
	active = false
	visible(true)
	require.NoError(t, submitPost(admin, community.DID, "eligible admin post"))
	eligible := write("allowed after lift")
	p.Await(t, "the same author's next direct reply is visible", func() (bool, error) {
		tree, err := p.Thread(ctx, thread.URI, nil)
		node, found := tree.find(eligible)
		return found && node.Comment.Record["content"] == "allowed after lift", err
	}, withReadCadence())
	tree, err := p.Thread(ctx, thread.URI, nil)
	require.NoError(t, err)
	hidden, found := tree.find(refused)
	require.True(t, found)
	require.True(t, hidden.Comment.IsDeleted)
	require.Nil(t, hidden.Comment.Record)
	require.Equal(t, 1, tree.Post.Stats.CommentCount)
}
