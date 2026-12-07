//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// communityQueueAppeal is an appeal entry in social.coves.community.listReports.
type communityQueueAppeal struct {
	Subject   string `json:"subject"`
	EntryType string `json:"entryType"`
	Appeal    *struct {
		AppealID  string `json:"appealId"`
		Appellant string `json:"appellant"`
		Reason    string `json:"reason"`
		CreatedAt string `json:"createdAt"`
	} `json:"appeal"`
}

// TestCommunityAppealContract is the acceptance path of community appeals on
// the hermetic stack. The owner creates a hosted community and puts a
// moderator on its roster; the author's two posts are accepted and the
// moderator marks both nsfw. Then:
//
//	appealContentLabel ×2 (author)  → listReports (moderator) shows two
//	                                  appeal entries naming the author
//	community.denyAppeal on #1      → the lexicon's output, resolved denied;
//	                                  #1's entry is gone and post.get still
//	                                  serves the community's mark
//	retractContentLabel on #2       → #2's entry is gone and post.get no
//	                                  longer serves the community's mark
//
// The granted outcome itself is asserted at T1: no endpoint serves a
// community appeal's status.
func TestCommunityAppealContract(t *testing.T) {
	p := newPipeline(t)
	owner := p.IndexedAccount(t, "capo")
	moderator := p.IndexedAccount(t, "capm")
	author := p.IndexedAccount(t, "capa")
	ownerClient := p.AppView.As(p.AppView.SignIn(t, owner))
	moderatorClient := p.AppView.As(p.AppView.SignIn(t, moderator))
	authorClient := p.AppView.As(p.AppView.SignIn(t, author))
	ctx, cancel := context.WithTimeout(context.Background(), 8*contractBudget)
	defer cancel()

	var created struct {
		DID string `json:"did"`
	}
	require.NoError(t, ownerClient.Procedure(ctx, "social.coves.community.create", map[string]any{
		"name": testkit.UniqueIDWithPrefix(t, "cap"), "description": "a community whose marks are appealed",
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
	servedMarked := func(uri string) bool {
		t.Helper()
		view, err := p.Post(ctx, uri)
		require.NoError(t, err)
		require.False(t, view.NotFound, "post.get serves the post")
		return view.Moderation != nil && communityMarked(view.Moderation.ContentLabels, communityDID)
	}
	labelNSFW := func(post strongRef) {
		t.Helper()
		var labelled struct {
			ActionID string `json:"actionId"`
		}
		require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.labelContent", map[string]any{
			"subject": post.URI, "cid": post.CID, "labelValue": "nsfw",
			"expectedVersion": communityVersion(post.URI), "idempotencyKey": testkit.UniqueID(t),
		}, &labelled), "the moderator marks the post nsfw")
		require.NotEmpty(t, labelled.ActionID)
	}
	createPost := func(title string) strongRef {
		t.Helper()
		var post strongRef
		require.NoError(t, authorClient.Procedure(ctx, "social.coves.community.post.create", map[string]any{
			"community": communityDID,
			"title":     title + " " + testkit.UniqueID(t),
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
		return post
	}
	appeals := func() map[string]communityQueueAppeal {
		t.Helper()
		var raw json.RawMessage
		require.NoError(t, moderatorClient.Query(ctx, "social.coves.community.listReports",
			url.Values{"community": {communityDID}}, &raw), "the moderator reads the community's report queue")
		var queue struct {
			Reports []communityQueueAppeal `json:"reports"`
		}
		require.NoError(t, json.Unmarshal(raw, &queue))
		bySubject := map[string]communityQueueAppeal{}
		for _, entry := range queue.Reports {
			if entry.EntryType == "appeal" {
				bySubject[entry.Subject] = entry
			}
		}
		return bySubject
	}

	first := createPost("the first post a moderator will mark nsfw")
	second := createPost("the second post a moderator will mark nsfw")
	labelNSFW(first)
	labelNSFW(second)

	// The author appeals both marks.
	type appealOutput struct {
		AppealID  string `json:"appealId"`
		CreatedAt string `json:"createdAt"`
	}
	appeal := func(post strongRef, reason string) appealOutput {
		t.Helper()
		var out appealOutput
		require.NoError(t, authorClient.Procedure(ctx, "social.coves.community.appealContentLabel", map[string]any{
			"subject": map[string]any{"uri": post.URI, "cid": post.CID},
			"reason":  reason,
		}, &out), "the author appeals the community's mark")
		require.NotEmpty(t, out.AppealID)
		_, err := time.Parse(time.RFC3339Nano, out.CreatedAt)
		require.NoError(t, err, "createdAt must be an RFC 3339 datetime")
		return out
	}
	const firstReason, secondReason = "the first post is not adult content", "the second post is not adult content"
	firstAppeal := appeal(first, firstReason)
	secondAppeal := appeal(second, secondReason)
	require.NotEqual(t, firstAppeal.AppealID, secondAppeal.AppealID)

	listed := appeals()
	require.Len(t, listed, 2, "the moderator's queue holds one appeal entry for each post")
	for _, want := range []struct {
		post   strongRef
		appeal appealOutput
		reason string
	}{{first, firstAppeal, firstReason}, {second, secondAppeal, secondReason}} {
		entry, ok := listed[want.post.URI]
		require.True(t, ok, "an appeal entry for %s", want.post.URI)
		require.NotNil(t, entry.Appeal, "the appeal entry carries its appeal")
		require.Equal(t, want.appeal.AppealID, entry.Appeal.AppealID)
		require.Equal(t, author.DID, entry.Appeal.Appellant)
		require.Equal(t, want.reason, entry.Appeal.Reason)
	}

	// The moderator denies the first appeal.
	var denied json.RawMessage
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.denyAppeal", map[string]any{
		"appealId": firstAppeal.AppealID, "idempotencyKey": testkit.UniqueID(t),
	}, &denied), "the moderator denies the first appeal")
	requireClassificationLexiconOutput(t, denied, "social.coves.community.denyAppeal")
	var decision struct {
		AppealID   string `json:"appealId"`
		Status     string `json:"status"`
		Outcome    string `json:"outcome"`
		ResolvedAt string `json:"resolvedAt"`
	}
	require.NoError(t, json.Unmarshal(denied, &decision))
	require.Equal(t, firstAppeal.AppealID, decision.AppealID)
	require.Equal(t, "resolved", decision.Status)
	require.Equal(t, "denied", decision.Outcome)

	listed = appeals()
	require.NotContains(t, listed, first.URI, "the denied appeal leaves the queue")
	require.Contains(t, listed, second.URI, "the second appeal stays in the queue")
	p.FreshReadQuota(t, "community-appeal-after-deny")
	require.True(t, servedMarked(first.URI), "a denied appeal leaves the community's mark served")

	// The moderator retracts the second mark.
	require.NoError(t, moderatorClient.Procedure(ctx, "social.coves.community.retractContentLabel", map[string]any{
		"subject": second.URI, "labelValue": "nsfw",
		"expectedVersion": communityVersion(second.URI), "idempotencyKey": testkit.UniqueID(t),
	}, nil), "the moderator retracts the second mark")

	listed = appeals()
	require.Empty(t, listed, "the retraction takes the second appeal out of the queue")
	p.FreshReadQuota(t, "community-appeal-after-retract")
	require.False(t, servedMarked(second.URI), "post.get no longer serves the retracted mark")
}
