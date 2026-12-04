//go:build e2e

package e2e

import (
	"context"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCommunityModeratorDecisionRecordsContract is the production wiring of
// the moderator key on a hosted community's decision records. The owner
// creates a community through community.create (the AppView hosts it and
// writes as the community), invites a second account as moderator, and the
// invitee accepts. An author's post is accepted and the author comments under
// it. Then, as the moderator, through XRPC against the real PDS:
//
//	removeComment → the community's repo holds a social.coves.community.removal
//	                for the comment whose moderator is the moderator's DID
//	removePost    → the community's repo holds a social.coves.community.removal
//	                for the post whose moderator is the moderator's DID
//	banAccount    → the community's repo holds a social.coves.moderation.ban
//	                on the author whose moderator is the moderator's DID
func TestCommunityModeratorDecisionRecordsContract(t *testing.T) {
	p := newPipeline(t)
	owner := p.IndexedAccount(t, "cmdo")
	moderator := p.IndexedAccount(t, "cmdm")
	author := p.IndexedAccount(t, "cmda")
	ownerClient := p.AppView.As(p.AppView.SignIn(t, owner))
	moderatorClient := p.AppView.As(p.AppView.SignIn(t, moderator))
	authorClient := p.AppView.As(p.AppView.SignIn(t, author))
	ctx, cancel := context.WithTimeout(context.Background(), 6*contractBudget)
	defer cancel()

	var created struct {
		DID string `json:"did"`
	}
	require.NoError(t, ownerClient.Procedure(ctx, "social.coves.community.create", map[string]any{
		"name": testkit.UniqueIDWithPrefix(t, "cmd"), "description": "a community whose moderator's decisions name the moderator",
	}, &created), "the owner creates a community through the AppView, which hosts it")
	require.NotEmpty(t, created.DID)
	communityDID := created.DID

	communityVersion := func(client *testkit.AppView, subject string) int64 {
		t.Helper()
		var state struct {
			Version int64 `json:"version"`
		}
		require.NoError(t, client.Query(ctx, "social.coves.moderation.getCommunityState",
			url.Values{"subject": {subject}, "community": {communityDID}}, &state))
		return state.Version
	}

	// The owner invites the moderator, who accepts.
	var invited struct {
		Invitation struct {
			ID string `json:"id"`
		} `json:"invitation"`
	}
	require.NoError(t, ownerClient.Procedure(ctx, "social.coves.community.inviteModerator", map[string]any{
		"community": communityDID, "subject": moderator.DID,
		"expectedVersion": communityVersion(ownerClient, communityDID), "idempotencyKey": testkit.UniqueID(t),
	}, &invited), "the owner invites the moderator")
	require.NotEmpty(t, invited.Invitation.ID)
	var inbox struct {
		Invitations []struct {
			Invitation struct {
				ID string `json:"id"`
			} `json:"invitation"`
			RosterVersion int64 `json:"rosterVersion"`
		} `json:"invitations"`
	}
	require.NoError(t, moderatorClient.Query(ctx, "social.coves.community.listViewerInvitations", url.Values{}, &inbox))
	require.Len(t, inbox.Invitations, 1, "the moderator's inbox holds the invitation")
	require.Equal(t, invited.Invitation.ID, inbox.Invitations[0].Invitation.ID)
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.acceptInvitation", map[string]any{
		"invitation": invited.Invitation.ID, "expectedVersion": inbox.Invitations[0].RosterVersion,
		"idempotencyKey": testkit.UniqueID(t),
	}, nil), "the moderator accepts the invitation")

	// The author's post is accepted and the author comments under it.
	var post strongRef
	require.NoError(t, authorClient.Procedure(ctx, "social.coves.community.post.create", map[string]any{
		"community": communityDID,
		"title":     "a post a moderator will remove " + testkit.UniqueID(t),
		"content":   "a post in a hosted community",
	}, &post), "the author posts in the hosted community")
	require.NotEmpty(t, post.URI)
	require.NotEmpty(t, post.CID)
	awaitStatus(t, p, post.URI, communityDID, "accepted", "the hosted community to accept the author's post")

	const commentText = "a comment the moderator will take down"
	commentRKey := testkit.TID()
	commentAt := commentURI(author.DID, commentRKey)
	author.PutRecord(t, commentCollection, commentRKey, commentRecord(post, post, commentText))
	p.Await(t, "the author's comment to be served", func() (bool, error) {
		thread, err := p.Thread(context.Background(), post.URI, nil)
		if done, err := testkit.PendingIfNotFound(err); !done || err != nil {
			return false, err
		}
		node, ok := thread.find(commentAt)
		return ok && node.Comment.Record["content"] == commentText, nil
	}, withReadCadence())

	type actionResponse struct {
		URI            string `json:"uri"`
		AlreadyApplied bool   `json:"alreadyApplied"`
	}

	// The moderator removes the comment.
	commentRecordKey := subjectRkey(commentAt)
	var commentRemoved actionResponse
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.removeComment", map[string]any{
		"subject": commentAt, "code": "spam", "reason": "Phishing link in a comment",
		"expectedVersion": 0, "idempotencyKey": testkit.UniqueID(t),
	}, &commentRemoved), "the moderator removes the comment")
	require.Equal(t, "at://"+communityDID+"/"+removalCollection+"/"+commentRecordKey, commentRemoved.URI,
		"removeComment answers with the removal record's URI")
	require.False(t, commentRemoved.AlreadyApplied)
	commentRemoval, err := readCommunityRecord(author, communityDID, removalCollection, commentRecordKey)
	require.NoError(t, err)
	require.True(t, commentRemoval.Present, "the community's repo holds the comment's removal record")
	uri, _ := recordSubject(commentRemoval.Value)
	require.Equal(t, commentAt, uri, "the removal names the comment")
	assert.Equal(t, moderator.DID, commentRemoval.Value["moderator"],
		"the comment removal record's moderator is the acting moderator's DID")

	// The moderator removes the post.
	postRecordKey := subjectRkey(post.URI)
	var postRemoved actionResponse
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.removePost", map[string]any{
		"subject": post.URI, "code": "spam", "reason": "Selling followers in the comments",
		"expectedVersion": communityVersion(moderatorClient, post.URI), "idempotencyKey": testkit.UniqueID(t),
	}, &postRemoved), "the moderator removes the post")
	require.Equal(t, "at://"+communityDID+"/"+removalCollection+"/"+postRecordKey, postRemoved.URI,
		"removePost answers with the removal record's URI")
	require.False(t, postRemoved.AlreadyApplied)
	postRemoval, err := readCommunityRecord(author, communityDID, removalCollection, postRecordKey)
	require.NoError(t, err)
	require.True(t, postRemoval.Present, "the community's repo holds the post's removal record")
	uri, cid := recordSubject(postRemoval.Value)
	require.Equal(t, post.URI, uri, "the removal names the post")
	require.Equal(t, post.CID, cid, "at its current CID")
	assert.Equal(t, moderator.DID, postRemoval.Value["moderator"],
		"the post removal record's moderator is the acting moderator's DID")

	// The moderator bans the author.
	banKey := banRecordKey(author.DID)
	var banned actionResponse
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.banAccount", map[string]any{
		"community": communityDID, "subject": author.DID, "reason": "Posting invite spam in every thread",
		"expectedVersion": communityVersion(moderatorClient, author.DID), "idempotencyKey": testkit.UniqueID(t),
	}, &banned), "the moderator bans the author")
	require.Equal(t, "at://"+communityDID+"/"+banCollection+"/"+banKey, banned.URI,
		"banAccount answers with the ban record's URI")
	require.False(t, banned.AlreadyApplied)
	ban, err := readCommunityRecord(moderator, communityDID, banCollection, banKey)
	require.NoError(t, err)
	require.True(t, ban.Present, "the community's repo holds the ban record")
	require.Equal(t, author.DID, ban.Value["subject"], "the ban names the author")
	assert.Equal(t, moderator.DID, ban.Value["moderator"],
		"the ban record's moderator is the acting moderator's DID")
}
