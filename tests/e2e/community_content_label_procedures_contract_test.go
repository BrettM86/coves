//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// TestCommunityContentLabelProceduresContract is the production wiring of a
// community moderator marking a post nsfw and retracting the mark. The owner
// creates a community through community.create (the AppView hosts it and
// writes as the community) and puts a moderator on its roster; an author's
// post is accepted. Then, as the moderator:
//
//	labelContent        → the community's repo holds the
//	                      social.coves.community.contentLabel record at the
//	                      derived key naming the post, nsfw and the moderator,
//	                      and post.get serves the community's nsfw mark
//	retractContentLabel → the record is gone and post.get no longer serves the
//	                      community's mark
//
// Each read is made as soon as the procedure returns, with no waiting. After
// the firehose copies of both commits are consumed (ordered by a sentinel
// profile update written after them), the post's community version is the one
// the retract returned and the post stays unmarked.
func TestCommunityContentLabelProceduresContract(t *testing.T) {
	p := newPipeline(t)
	owner := p.IndexedAccount(t, "cclpo")
	moderator := p.IndexedAccount(t, "cclpm")
	author := p.IndexedAccount(t, "cclpa")
	ownerClient := p.AppView.As(p.AppView.SignIn(t, owner))
	moderatorClient := p.AppView.As(p.AppView.SignIn(t, moderator))
	authorClient := p.AppView.As(p.AppView.SignIn(t, author))
	ctx, cancel := context.WithTimeout(context.Background(), 6*contractBudget)
	defer cancel()

	var created struct {
		DID string `json:"did"`
	}
	require.NoError(t, ownerClient.Procedure(ctx, "social.coves.community.create", map[string]any{
		"name": testkit.UniqueIDWithPrefix(t, "cclp"), "description": "a community whose moderator marks posts nsfw",
	}, &created), "the owner creates a community through the AppView, which hosts it")
	require.NotEmpty(t, created.DID)
	communityDID := created.DID
	putOnRoster(t, ctx, ownerClient, moderatorClient, communityDID, moderator.DID)

	communityVersion := func(subject string) int64 {
		t.Helper()
		var state struct {
			Version int64 `json:"version"`
		}
		require.NoError(t, moderatorClient.Query(ctx, "social.coves.moderation.getCommunityState",
			url.Values{"subject": {subject}, "community": {communityDID}}, &state))
		return state.Version
	}

	// The author's post is accepted.
	var post strongRef
	require.NoError(t, authorClient.Procedure(ctx, "social.coves.community.post.create", map[string]any{
		"community": communityDID,
		"title":     "a post a moderator will mark nsfw " + testkit.UniqueID(t),
		"content":   "a post in a hosted community",
	}, &post), "the author posts in the hosted community")
	require.NotEmpty(t, post.URI)
	require.NotEmpty(t, post.CID)
	awaitStatus(t, p, post.URI, communityDID, "accepted", "the hosted community to accept the author's post")
	p.Await(t, "the author's post to be served", func() (bool, error) {
		view, err := p.Post(context.Background(), post.URI)
		if err != nil {
			return false, err
		}
		return view.URI == post.URI && view.CID == post.CID && view.Record != nil, nil
	}, withReadCadence())

	recordKey := contentLabelRecordKey(post.URI, "nsfw")
	labelURI := "at://" + communityDID + "/" + contentLabelCollection + "/" + recordKey
	servedMarked := func() bool {
		t.Helper()
		view, err := p.Post(ctx, post.URI)
		require.NoError(t, err)
		require.False(t, view.NotFound, "post.get serves the post")
		return view.Moderation != nil && communityMarked(view.Moderation.ContentLabels, communityDID)
	}
	// moderatorActions is the community moderation actions post.get offers
	// the moderator on the post.
	moderatorActions := func() any {
		t.Helper()
		var response struct {
			Posts []map[string]any `json:"posts"`
		}
		require.NoError(t, moderatorClient.Query(ctx, "social.coves.community.post.get", url.Values{"uris": {post.URI}}, &response))
		require.Len(t, response.Posts, 1, "post.get returns one union member for one URI")
		viewer, _ := response.Posts[0]["viewer"].(map[string]any)
		return viewer["communityModeration"]
	}
	// publicCommunityLog is the public log's entries on the post in the
	// community, read signed out, as action kind → action id → actor.
	publicCommunityLog := func() map[string]map[string]any {
		t.Helper()
		var log map[string]any
		require.NoError(t, p.AppView.Query(ctx, listActionsMethod, url.Values{
			"community": {communityDID}, "subject": {post.URI},
		}, &log))
		entries := map[string]map[string]any{}
		for _, action := range requireModlogActions(t, log) {
			kind := fmt.Sprint(action["action"])
			ref, _ := action["ref"].(map[string]any)
			if entries[kind] == nil {
				entries[kind] = map[string]any{}
			}
			entries[kind][fmt.Sprint(ref["actionId"])] = action["actor"]
		}
		return entries
	}
	p.FreshReadQuota(t, "community-content-label-procedures-before")
	require.False(t, servedMarked(), "precondition: post.get serves no community mark")
	require.Equal(t, []any{"remove", "label", "ban-author"}, moderatorActions(),
		"before labelContent the moderator may mark the unmarked post")

	type labelActionResponse struct {
		URI            string `json:"uri"`
		Version        int64  `json:"version"`
		ActionID       string `json:"actionId"`
		AlreadyApplied bool   `json:"alreadyApplied"`
	}

	// The moderator marks the post nsfw.
	versionBefore := communityVersion(post.URI)
	var labelled labelActionResponse
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.labelContent", map[string]any{
		"subject": post.URI, "cid": post.CID, "labelValue": "nsfw",
		"expectedVersion": versionBefore, "idempotencyKey": testkit.UniqueID(t),
	}, &labelled), "the moderator marks the post nsfw")
	require.Equal(t, labelURI, labelled.URI, "labelContent answers with the contentLabel record's URI")
	require.False(t, labelled.AlreadyApplied)
	require.NotEmpty(t, labelled.ActionID, "labelContent answers with the action it wrote")
	require.Equal(t, versionBefore+1, labelled.Version, "labelContent advances the post's version by one")

	labelRecord, err := readCommunityRecord(author, communityDID, contentLabelCollection, recordKey)
	require.NoError(t, err)
	require.True(t, labelRecord.Present, "the community's repo holds the contentLabel record once labelContent returns")
	uri, cid := recordSubject(labelRecord.Value)
	require.Equal(t, post.URI, uri, "the record names the post")
	require.Equal(t, post.CID, cid, "at the reviewed CID")
	require.Equal(t, "nsfw", labelRecord.Value["val"])
	require.Equal(t, moderator.DID, labelRecord.Value["moderator"], "the record names the moderator")

	p.FreshReadQuota(t, "community-content-label-procedures-label")
	require.True(t, servedMarked(), "post.get serves the community's nsfw mark once labelContent returns")
	require.Equal(t, []any{"remove", "retract-label", "ban-author"}, moderatorActions(),
		"after labelContent the moderator may retract the mark, not mark again")
	moderatorActor := map[string]any{"did": moderator.DID}
	require.Equal(t, map[string]map[string]any{"label": {labelled.ActionID: moderatorActor}}, publicCommunityLog(),
		"the signed-out public log lists the community label, naming the moderator")

	// The moderator retracts the mark.
	var retracted labelActionResponse
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.retractContentLabel", map[string]any{
		"subject": post.URI, "labelValue": "nsfw",
		"expectedVersion": labelled.Version, "idempotencyKey": testkit.UniqueID(t),
	}, &retracted), "the moderator retracts the mark")
	require.Equal(t, labelURI, retracted.URI, "retractContentLabel answers with the contentLabel record's URI")
	require.False(t, retracted.AlreadyApplied)
	require.Equal(t, labelled.Version+1, retracted.Version, "retractContentLabel advances the post's version by one")

	labelRecord, err = readCommunityRecord(author, communityDID, contentLabelCollection, recordKey)
	require.NoError(t, err)
	require.False(t, labelRecord.Present, "the contentLabel record is gone once retractContentLabel returns")

	p.FreshReadQuota(t, "community-content-label-procedures-retract")
	require.False(t, servedMarked(), "post.get no longer serves the community's mark once retractContentLabel returns")
	require.NotEmpty(t, retracted.ActionID, "retractContentLabel answers with the action it wrote")
	require.Equal(t, map[string]map[string]any{
		"label":         {labelled.ActionID: moderatorActor},
		"retract-label": {retracted.ActionID: moderatorActor},
	}, publicCommunityLog(), "the signed-out public log lists the retraction beside the label")

	// The firehose copies of both commits: a profile update written after
	// them reaches community.get only through the firehose, in repo order.
	sentinel := "sentinel after the content label retract " + testkit.UniqueID(t)
	require.NoError(t, ownerClient.Procedure(ctx, "social.coves.community.update", map[string]any{
		"communityDid": communityDID, "description": sentinel,
	}, nil))
	p.Await(t, "the sentinel profile update to reach community.get", func() (bool, error) {
		community, err := p.Community(context.Background(), communityDID)
		if err != nil {
			return false, err
		}
		return community.Description == sentinel, nil
	})
	require.Equal(t, retracted.Version, communityVersion(post.URI),
		"the firehose copies of the local commits change the post's community version no further")
	p.FreshReadQuota(t, "community-content-label-procedures-after-firehose")
	require.False(t, servedMarked(), "the firehose copies leave the post unmarked")
}
