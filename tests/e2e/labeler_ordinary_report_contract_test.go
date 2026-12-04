//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// TestLabelerOrdinaryReportContract is the production wiring of ordinary
// reports filed through the instance labeler. The owner creates a hosted
// community and an author's post in it is accepted; reporter R, a PDS account
// that never signed up at the AppView, calls com.atproto.moderation.createReport
// directly at the AppView with a PDS-issued service JWT and reasonSpam. The
// report is accepted, and the owner's social.coves.community.listReports then
// lists the post with reason spam.
func TestLabelerOrdinaryReportContract(t *testing.T) {
	p := newPipeline(t)
	owner := p.IndexedAccount(t, "lroo")
	author := p.IndexedAccount(t, "lroa")
	reporterLabel := testkit.UniqueIDWithPrefix(t, "lror")
	reporter := p.PDS.CreateAccount(t,
		testkit.WithHandle(p.PDS.Endpoint.Handle(reporterLabel)),
		testkit.WithEmail(reporterLabel+"@reporter.test.coves.dev"))
	ownerClient := p.AppView.As(p.AppView.SignIn(t, owner))
	authorClient := p.AppView.As(p.AppView.SignIn(t, author))
	ctx, cancel := context.WithTimeout(context.Background(), 6*contractBudget)
	defer cancel()

	var created struct {
		DID string `json:"did"`
	}
	require.NoError(t, ownerClient.Procedure(ctx, "social.coves.community.create", map[string]any{
		"name": testkit.UniqueIDWithPrefix(t, "lro"), "description": "a community that receives labeler reports",
	}, &created), "the owner creates a community through the AppView, which hosts it")
	require.NotEmpty(t, created.DID)
	communityDID := created.DID

	var post strongRef
	require.NoError(t, authorClient.Procedure(ctx, "social.coves.community.post.create", map[string]any{
		"community": communityDID,
		"title":     "a post a stranger will report " + testkit.UniqueID(t),
		"content":   "a post in a hosted community",
	}, &post), "the author posts in the hosted community")
	require.NotEmpty(t, post.URI)
	require.NotEmpty(t, post.CID)
	awaitStatus(t, p, post.URI, communityDID, "accepted", "the hosted community to accept the author's post")
	p.Await(t, "the author's post to be indexed", func() (bool, error) {
		var response struct {
			Posts []map[string]any `json:"posts"`
		}
		if err := authorClient.Query(context.Background(), "social.coves.community.post.get",
			url.Values{"uris": {post.URI}}, &response); err != nil {
			return false, err
		}
		return len(response.Posts) == 1 && response.Posts[0]["uri"] == post.URI && response.Posts[0]["record"] != nil, nil
	})

	const reasonSpam = "com.atproto.moderation.defs#reasonSpam"
	var filed createReportOutput
	err := p.AppView.As(reporter.ServiceAuth(t, communityInstanceDID, createReportMethod)).Procedure(
		ctx, createReportMethod, map[string]any{
			"reasonType": reasonSpam,
			"reason":     "the same link posted in every thread",
			"subject": map[string]any{
				"$type": "com.atproto.repo.strongRef",
				"uri":   post.URI,
				"cid":   post.CID,
			},
		}, &filed)
	require.NoError(t, err, "an ordinary spam report through the instance labeler is accepted")
	require.Equal(t, reasonSpam, filed.ReasonType)
	require.Equal(t, post.URI, filed.Subject.URI)
	require.Equal(t, post.CID, filed.Subject.CID)

	var raw json.RawMessage
	require.NoError(t, ownerClient.Query(ctx, "social.coves.community.listReports",
		url.Values{"community": {communityDID}}, &raw), "the owner reads the community's report queue")
	var queue struct {
		Reports []struct {
			Subject string   `json:"subject"`
			Reasons []string `json:"reasons"`
		} `json:"reports"`
	}
	require.NoError(t, json.Unmarshal(raw, &queue))
	require.Len(t, queue.Reports, 1, "the queue holds the reported post: %s", raw)
	require.Equal(t, post.URI, queue.Reports[0].Subject)
	require.Equal(t, []string{"spam"}, queue.Reports[0].Reasons)
}
