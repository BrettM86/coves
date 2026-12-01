//go:build e2e

package e2e

import (
	"context"
	"net/url"
	"reflect"
	"testing"
	"time"

	"Coves/tests/testkit"

	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/labeling"
	"github.com/stretchr/testify/require"
)

// labelStreamFrameWait bounds each wait for the next stream frame. The stack is
// shared, so a cursor-0 replay may carry labels other contracts produced first.
const labelStreamFrameWait = 60 * time.Second

// nextStreamLabelFor reads frames until one carries a label for uri, skipping
// frames for other subjects. Every frame's seq must exceed *lastSeq, which it
// advances.
func nextStreamLabelFor(t *testing.T, stream *testkit.LabelStream, uri string, lastSeq *int64, description string) (int64, comatproto.LabelDefs_Label) {
	t.Helper()
	for {
		waitContext, cancel := context.WithTimeout(t.Context(), labelStreamFrameWait)
		frame, err := stream.Next(waitContext)
		cancel()
		require.NoError(t, err, "waiting for %s", description)
		require.Equal(t, int64(1), frame.Header.Op, "every frame on a healthy stream is op 1")
		require.Equal(t, "#labels", frame.Header.T)
		require.Greater(t, frame.Seq, *lastSeq, "frame seqs must strictly increase")
		*lastSeq = frame.Seq
		var matched []comatproto.LabelDefs_Label
		for _, label := range frame.Labels {
			if label.Uri == uri {
				matched = append(matched, label)
			}
		}
		if len(matched) == 0 {
			continue
		}
		require.Len(t, matched, 1, "one label per frame for the subject")
		return frame.Seq, matched[0]
	}
}

// TestLabelStreamRemovalContract follows an instance removal and its
// restoration out to an independent subscriber of the public
// com.atproto.label.subscribeLabels stream. The subscriber knows only the
// instance DID: it resolves the DID document through the stack's configured
// resolver, subscribes from cursor 0 at the advertised #atproto_labeler
// endpoint before the removal, and must then receive the post's !takedown
// label followed by its negation, in increasing seq order, each signed by the
// advertised #atproto_label key.
func TestLabelStreamRemovalContract(t *testing.T) {
	labelKey, endpoint := resolveInstanceLabeler(t)

	p := newPipeline(t)
	author := p.IndexedAccount(t, "lsr")
	community := indexedCommunity(t, p, "lsr", author.DID)
	admin := testkit.ModerationAdmin(t, 1)
	rkey := testkit.TID()
	uri := authorPostURI(author.DID, rkey)
	createdCID := author.PutRecord(t, postV2Collection, rkey, postV2Record(community.DID,
		"label stream removal "+testkit.UniqueID(t), "label stream content "+testkit.UniqueID(t))).CID
	awaitStatus(t, p, uri, community.DID, "pending", "the author's post to be indexed")

	readState := func() moderationSubjectStateResponse {
		t.Helper()
		var state moderationSubjectStateResponse
		err := p.AppView.As(admin.ServiceAuth(t, communityInstanceDID, subjectStateMethod)).Query(
			context.Background(), subjectStateMethod, url.Values{"subject": {uri}}, &state)
		require.NoError(t, err)
		return state
	}
	state := readState()
	require.Equal(t, createdCID, state.State.CurrentSubject.CID)
	require.Equal(t, "clear", state.State.Moderation.State)

	dialContext, cancelDial := context.WithTimeout(t.Context(), labelStreamFrameWait)
	defer cancelDial()
	cursor := int64(0)
	stream, err := testkit.DialLabelStream(t, dialContext, endpoint, &cursor)
	require.NoError(t, err, "subscribing to subscribeLabels at the advertised labeler endpoint %s", endpoint)

	lastSeq := int64(0)
	nextLabelForPost := func(description string) (int64, comatproto.LabelDefs_Label) {
		t.Helper()
		return nextStreamLabelFor(t, stream, uri, &lastSeq, description)
	}

	var removal struct {
		Outcome string `json:"outcome"`
		Action  struct {
			Action struct {
				Ref struct {
					ActionID string `json:"actionId"`
				} `json:"ref"`
			} `json:"action"`
		} `json:"action"`
	}
	err = p.AppView.As(admin.ServiceAuth(t, communityInstanceDID, removeContentMethod)).Procedure(
		t.Context(), removeContentMethod, map[string]any{
			"subject":         map[string]any{"uri": uri, "cid": state.State.CurrentSubject.CID},
			"expectedVersion": state.State.Version,
			"idempotencyKey":  testkit.UniqueID(t),
			"reason":          "social.coves.moderation.defs#reasonSpam",
		}, &removal)
	require.NoError(t, err)
	require.Equal(t, "applied", removal.Outcome)
	require.NotEmpty(t, removal.Action.Action.Ref.ActionID)

	takedownSeq, takedown := nextLabelForPost("the removed post's !takedown label")
	require.Equal(t, "!takedown", takedown.Val)
	require.Equal(t, communityInstanceDID, takedown.Src)
	require.Nil(t, takedown.Cid, "a removal label is URI-scoped")
	require.False(t, takedown.Neg != nil && *takedown.Neg, "a removal label is not a negation")
	verifiableTakedown := labeling.FromLexicon(&takedown)
	require.NoError(t, verifiableTakedown.VerifySignature(labelKey),
		"the streamed !takedown label must verify with the advertised #atproto_label key")

	removedState := readState()
	require.Equal(t, "removed", removedState.State.Moderation.State)
	var restoration struct {
		Outcome string `json:"outcome"`
	}
	err = p.AppView.As(admin.ServiceAuth(t, communityInstanceDID, restoreContentMethod)).Procedure(
		t.Context(), restoreContentMethod, map[string]any{
			"actionId":        removal.Action.Action.Ref.ActionID,
			"reviewedSubject": map[string]any{"uri": uri, "cid": createdCID},
			"expectedVersion": removedState.State.Version,
			"idempotencyKey":  testkit.UniqueID(t),
			"reason":          "social.coves.moderation.defs#reasonModeratorDiscretion",
		}, &restoration)
	require.NoError(t, err)
	require.Equal(t, "applied", restoration.Outcome)

	negationSeq, negation := nextLabelForPost("the restored post's !takedown negation")
	require.Greater(t, negationSeq, takedownSeq)
	require.Equal(t, "!takedown", negation.Val)
	require.Equal(t, communityInstanceDID, negation.Src)
	require.Nil(t, negation.Cid, "a restoration negation is URI-scoped")
	require.NotNil(t, negation.Neg, "a restoration label must be a negation")
	require.True(t, *negation.Neg, "a restoration label must be a negation")
	verifiableNegation := labeling.FromLexicon(&negation)
	require.NoError(t, verifiableNegation.VerifySignature(labelKey),
		"the streamed negation must verify with the advertised #atproto_label key")
}

// TestLabelStreamCommentContentLabelContract follows an instance nsfw label on
// a comment written through the real PDS out to an independent subscriber of
// subscribeLabels and to getComments: the stream carries the signed label and,
// after retractContentLabel, its signed negation, while the thread serves the
// comment's moderation.contentLabels and then drops it.
func TestLabelStreamCommentContentLabelContract(t *testing.T) {
	labelKey, endpoint := resolveInstanceLabeler(t)

	p := newPipeline(t)
	author := p.IndexedAccount(t, "lsc")
	community := indexedCommunity(t, p, "lsc", author.DID)
	post := indexedPost(t, p, community, author, "label stream comment "+testkit.UniqueID(t))
	admin := testkit.ModerationAdmin(t, 1)
	rkey := testkit.TID()
	uri := commentURI(author.DID, rkey)
	createdCID := author.PutRecord(t, commentCollection, rkey,
		commentRecord(post, post, "label stream comment content "+testkit.UniqueID(t))).CID

	// threadModeration returns the comment's served moderation object, whether
	// the comment is in the thread, and whether it carries a moderation key.
	threadModeration := func() (any, bool, bool, error) {
		var response struct {
			Comments []struct {
				Comment map[string]any `json:"comment"`
			} `json:"comments"`
		}
		err := p.AppView.Query(context.Background(), "social.coves.community.comment.getComments",
			url.Values{"post": {post.URI}, "sort": {"new"}, "depth": {"1"}, "limit": {"50"}}, &response)
		if err != nil {
			return nil, false, false, err
		}
		for _, node := range response.Comments {
			if node.Comment["uri"] == uri && node.Comment["cid"] == createdCID {
				moderation, has := node.Comment["moderation"]
				return moderation, true, has, nil
			}
		}
		return nil, false, false, nil
	}
	p.Await(t, "the directly written comment to appear in the thread", func() (bool, error) {
		_, found, _, err := threadModeration()
		return found, err
	}, withReadCadence())
	_, _, labelled, err := threadModeration()
	require.NoError(t, err)
	require.False(t, labelled, "an unlabelled comment carries no moderation")

	readState := func() moderationSubjectStateResponse {
		t.Helper()
		var state moderationSubjectStateResponse
		err := p.AppView.As(admin.ServiceAuth(t, communityInstanceDID, subjectStateMethod)).Query(
			context.Background(), subjectStateMethod, url.Values{"subject": {uri}}, &state)
		require.NoError(t, err)
		return state
	}
	state := readState()
	require.Equal(t, createdCID, state.State.CurrentSubject.CID)

	dialContext, cancelDial := context.WithTimeout(t.Context(), labelStreamFrameWait)
	defer cancelDial()
	cursor := int64(0)
	stream, err := testkit.DialLabelStream(t, dialContext, endpoint, &cursor)
	require.NoError(t, err, "subscribing to subscribeLabels at the advertised labeler endpoint %s", endpoint)
	lastSeq := int64(0)

	var applied struct {
		Outcome string `json:"outcome"`
		Action  struct {
			Action struct {
				Ref struct {
					ActionID string `json:"actionId"`
				} `json:"ref"`
			} `json:"action"`
		} `json:"action"`
	}
	err = p.AppView.As(admin.ServiceAuth(t, communityInstanceDID, labelContentMethod)).Procedure(
		t.Context(), labelContentMethod, map[string]any{
			"subject":         map[string]any{"uri": uri, "cid": createdCID},
			"labelValue":      "nsfw",
			"expectedVersion": state.State.Version,
			"idempotencyKey":  testkit.UniqueID(t),
		}, &applied)
	require.NoError(t, err)
	require.Equal(t, "applied", applied.Outcome)
	labelID := applied.Action.Action.Ref.ActionID
	require.NotEmpty(t, labelID)

	labelSeq, label := nextStreamLabelFor(t, stream, uri, &lastSeq, "the comment's nsfw label")
	require.Equal(t, "nsfw", label.Val)
	require.Equal(t, uri, label.Uri)
	require.Equal(t, communityInstanceDID, label.Src)
	require.False(t, label.Neg != nil && *label.Neg, "an applied label is not a negation")
	verifiableLabel := labeling.FromLexicon(&label)
	require.NoError(t, verifiableLabel.VerifySignature(labelKey),
		"the streamed nsfw label must verify with the advertised #atproto_label key")

	wantModeration := map[string]any{
		"state": "clear",
		"contentLabels": []any{map[string]any{
			"value": "nsfw", "sources": []any{map[string]any{
				"authorityDid": communityInstanceDID, "scope": map[string]any{"kind": "instance"},
			}},
		}},
	}
	p.FreshReadQuota(t, "labelled-comment-thread")
	p.Await(t, "getComments to serve the comment's instance nsfw label", func() (bool, error) {
		moderation, found, _, err := threadModeration()
		return found && reflect.DeepEqual(moderation, wantModeration), err
	}, withReadCadence())

	labelledState := readState()
	var retracted struct {
		Outcome string `json:"outcome"`
	}
	err = p.AppView.As(admin.ServiceAuth(t, communityInstanceDID, retractLabelMethod)).Procedure(
		t.Context(), retractLabelMethod, map[string]any{
			"actionId":        labelID,
			"expectedVersion": labelledState.State.Version,
			"idempotencyKey":  testkit.UniqueID(t),
			"reviewedSubject": map[string]any{"uri": uri, "cid": createdCID},
		}, &retracted)
	require.NoError(t, err)
	require.Equal(t, "applied", retracted.Outcome)

	negationSeq, negation := nextStreamLabelFor(t, stream, uri, &lastSeq, "the comment's nsfw negation")
	require.Greater(t, negationSeq, labelSeq)
	require.Equal(t, "nsfw", negation.Val)
	require.Equal(t, uri, negation.Uri)
	require.Equal(t, communityInstanceDID, negation.Src)
	require.NotNil(t, negation.Neg, "a retraction label must be a negation")
	require.True(t, *negation.Neg, "a retraction label must be a negation")
	verifiableNegation := labeling.FromLexicon(&negation)
	require.NoError(t, verifiableNegation.VerifySignature(labelKey),
		"the streamed negation must verify with the advertised #atproto_label key")

	p.FreshReadQuota(t, "retracted-comment-label")
	p.Await(t, "getComments to serve the comment without moderation after retraction", func() (bool, error) {
		_, found, labelled, err := threadModeration()
		return found && !labelled, err
	}, withReadCadence())
}
