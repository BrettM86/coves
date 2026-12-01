//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

const (
	createReportMethod = "com.atproto.moderation.createReport"
	reasonAppeal       = "com.atproto.moderation.defs#reasonAppeal"
	// instanceLabelerProxy is the atproto-proxy target a PDS resolves through
	// the instance DID document's #atproto_labeler service entry.
	instanceLabelerProxy = communityInstanceDID + "#atproto_labeler"
)

// createReportOutput is com.atproto.moderation.createReport's upstream output.
// ID is an int64 so a non-integer id fails to decode.
type createReportOutput struct {
	ID         int64  `json:"id"`
	ReasonType string `json:"reasonType"`
	Reason     string `json:"reason"`
	Subject    struct {
		Type string `json:"$type"`
		URI  string `json:"uri"`
		CID  string `json:"cid"`
	} `json:"subject"`
	ReportedBy string `json:"reportedBy"`
	CreatedAt  string `json:"createdAt"`
}

// labelSubjectNSFW applies an instance nsfw label to an indexed subject as the
// moderation admin, reading the subject's version first.
func labelSubjectNSFW(t *testing.T, p *pipeline, admin *testkit.Account, subject strongRef) {
	t.Helper()
	var state moderationSubjectStateResponse
	err := p.AppView.As(admin.ServiceAuth(t, communityInstanceDID, subjectStateMethod)).Query(
		context.Background(), subjectStateMethod, url.Values{"subject": {subject.URI}}, &state)
	require.NoError(t, err)
	require.Equal(t, subject.CID, state.State.CurrentSubject.CID)

	var applied struct {
		Outcome string `json:"outcome"`
	}
	err = p.AppView.As(admin.ServiceAuth(t, communityInstanceDID, labelContentMethod)).Procedure(
		t.Context(), labelContentMethod, map[string]any{
			"subject":         map[string]any{"uri": subject.URI, "cid": subject.CID},
			"labelValue":      "nsfw",
			"expectedVersion": state.State.Version,
			"idempotencyKey":  testkit.UniqueID(t),
		}, &applied)
	require.NoError(t, err)
	require.Equal(t, "applied", applied.Outcome)
}

func appealInput(subject strongRef, reason string) map[string]any {
	return map[string]any{
		"reasonType": reasonAppeal,
		"subject": map[string]any{
			"$type": "com.atproto.repo.strongRef",
			"uri":   subject.URI,
			"cid":   subject.CID,
		},
		"reason": reason,
	}
}

func requireAppealOutput(t *testing.T, out createReportOutput, subject strongRef, reporterDID, reason string) {
	t.Helper()
	require.Positive(t, out.ID)
	require.Equal(t, reasonAppeal, out.ReasonType)
	require.Equal(t, reason, out.Reason)
	require.Equal(t, "com.atproto.repo.strongRef", out.Subject.Type)
	require.Equal(t, subject.URI, out.Subject.URI)
	require.Equal(t, subject.CID, out.Subject.CID)
	require.Equal(t, reporterDID, out.ReportedBy)
	_, err := time.Parse(time.RFC3339Nano, out.CreatedAt)
	require.NoError(t, err, "createdAt must be an RFC 3339 datetime")
}

// TestAppealIntakeCreateReportContract files appeals of instance nsfw labels
// through com.atproto.moderation.createReport on both entry paths: author A
// calls the AppView directly with a PDS-issued service JWT (and a second open
// appeal is refused), and author B calls its own PDS with atproto-proxy naming
// the instance labeler, so the PDS resolves the instance DID document and
// forwards the report with its own service JWT.
func TestAppealIntakeCreateReportContract(t *testing.T) {
	p := newPipeline(t)
	authorA := p.IndexedAccount(t, "apla")
	authorB := p.IndexedAccount(t, "aplb")
	community := indexedCommunity(t, p, "apl", authorA.DID)
	admin := testkit.ModerationAdmin(t, 1)

	// A's subject: a comment on an accepted post.
	post := indexedPost(t, p, community, authorA, "appeal intake post "+testkit.UniqueID(t))
	commentRkey := testkit.TID()
	commentSubject := strongRef{URI: commentURI(authorA.DID, commentRkey)}
	commentSubject.CID = authorA.PutRecord(t, commentCollection, commentRkey,
		commentRecord(post, post, "appeal intake comment "+testkit.UniqueID(t))).CID
	p.Await(t, "A's comment to appear in the thread", func() (bool, error) {
		var response struct {
			Comments []struct {
				Comment struct {
					URI string `json:"uri"`
					CID string `json:"cid"`
				} `json:"comment"`
			} `json:"comments"`
		}
		err := p.AppView.Query(context.Background(), "social.coves.community.comment.getComments",
			url.Values{"post": {post.URI}, "sort": {"new"}, "depth": {"1"}, "limit": {"50"}}, &response)
		if err != nil {
			return false, err
		}
		for _, node := range response.Comments {
			if node.Comment.URI == commentSubject.URI && node.Comment.CID == commentSubject.CID {
				return true, nil
			}
		}
		return false, nil
	}, withReadCadence())

	// B's subject: a post in the same community.
	postRkey := testkit.TID()
	postSubject := strongRef{URI: authorPostURI(authorB.DID, postRkey)}
	postSubject.CID = authorB.PutRecord(t, postV2Collection, postRkey, postV2Record(community.DID,
		"appeal intake proxied "+testkit.UniqueID(t), "appeal intake content "+testkit.UniqueID(t))).CID
	awaitStatus(t, p, postSubject.URI, community.DID, "pending", "B's post to be indexed")

	labelSubjectNSFW(t, p, admin, commentSubject)
	labelSubjectNSFW(t, p, admin, postSubject)

	// Step 2: A appeals directly at the AppView with a PDS-issued service JWT.
	const reasonA = "this comment is not adult content"
	var appealA createReportOutput
	err := p.AppView.As(authorA.ServiceAuth(t, communityInstanceDID, createReportMethod)).Procedure(
		t.Context(), createReportMethod, appealInput(commentSubject, reasonA), &appealA)
	require.NoError(t, err)
	requireAppealOutput(t, appealA, commentSubject, authorA.DID, reasonA)

	// Step 3: a second appeal while the first is open is refused.
	err = p.AppView.As(authorA.ServiceAuth(t, communityInstanceDID, createReportMethod)).Procedure(
		t.Context(), createReportMethod, appealInput(commentSubject, reasonA), nil)
	_ = requireXRPCRefusal(t, err, http.StatusBadRequest, "AppealAlreadyOpen",
		"a second appeal while the first is open")

	// Step 4: B appeals through its own PDS, proxied to the instance labeler.
	const reasonB = "this post is not adult content"
	var appealB createReportOutput
	err = authorB.XRPC().WithHeader("atproto-proxy", instanceLabelerProxy).Procedure(
		t.Context(), createReportMethod, appealInput(postSubject, reasonB), &appealB)
	require.NoError(t, err, "the PDS must forward createReport to the instance labeler")
	requireAppealOutput(t, appealB, postSubject, authorB.DID, reasonB)
	require.NotEqual(t, appealA.ID, appealB.ID, "the proxied appeal is a separate stored report")
}
