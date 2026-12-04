//go:build integration

package bridgedvotes_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"Coves/internal/core/bridgedvotes"
	"Coves/internal/core/notifications"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// With only the hosted setting configured, a sweep asks the configured host
// for a hosted community's post and comment and stores the counts it returns.
// A bridged community whose stored PDS is that same host gains no trust from it.
func TestPollerSweepPollsHostedCommunityFromConfiguredHost(t *testing.T) {
	t.Parallel()

	const (
		hostedCommunityDID  = "did:plc:hostedpollcommunity"
		controlCommunityDID = "did:plc:hostedpollcontrol"
		postURI             = "at://did:plc:nativeauthor/social.coves.community.postv2/native-post"
		commentURI          = "at://did:plc:nativecommenter/social.coves.community.comment/native-comment"
		controlURI          = "at://did:plc:controlauthor/social.coves.community.postv2/control-post"
		t1Text              = "2026-08-31T02:04:01.080Z"
	)

	t1 := mustParseTime(t, t1Text)
	bridge := &aggregateServer{aggregates: map[string]servedAggregate{
		postURI:    {URI: postURI, Upvotes: 5, Downvotes: 2, UpdatedAt: t1Text},
		commentURI: {URI: commentURI, Upvotes: 2, Downvotes: 0, UpdatedAt: t1Text},
		controlURI: {URI: controlURI, Upvotes: 40, Downvotes: 0, UpdatedAt: t1Text},
	}}
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)

	db := testkit.DB(t)
	ctx := context.Background()
	createdAt := time.Now().UTC()
	seedPollerCommunity(t, ctx, db, pollerCommunity{
		did: hostedCommunityDID, name: "hosted", pdsURL: testkit.Endpoints().PDS.BaseURL, hosted: true,
	}, createdAt)
	seedPollerCommunity(t, ctx, db, pollerCommunity{
		did: controlCommunityDID, name: "hostedcontrol", pdsURL: server.URL, federatedFrom: "lemmy",
	}, createdAt)
	seedPollerContent(t, ctx, db, hostedCommunityDID, controlCommunityDID, postURI, commentURI, controlURI, createdAt)
	acceptPollerPost(t, ctx, db, hostedCommunityDID, postURI, "native-post", "bafynativepost", createdAt)
	acceptPollerPost(t, ctx, db, controlCommunityDID, controlURI, "control-post", "bafycontrolpost", createdAt)

	poller, err := bridgedvotes.NewPoller(
		postgres.NewBridgedVotesRepository(db, postgres.WithBridgedVoteInstanceAuthority(pollerInstanceDID)),
		bridgedvotes.NewClient(server.Client()),
		nil,
		bridgedvotes.Options{HostedCommunityVoteBridgeHost: server.URL},
	)
	require.NoError(t, err)
	requireSweep(t, ctx, poller)

	require.ElementsMatch(t, []string{postURI, commentURI}, bridge.requestedURIs(),
		"the configured host receives exactly the hosted post and comment")
	requireVoteStats(t, ctx, db, "posts", postURI,
		expectedVoteStats{nativeUp: 3, nativeDown: 1, bridgedUp: 5, bridgedDown: 2, score: 5, asOf: &t1})
	requireVoteStats(t, ctx, db, "comments", commentURI,
		expectedVoteStats{nativeUp: 4, nativeDown: 1, bridgedUp: 2, bridgedDown: 0, score: 5, asOf: &t1})
	requireVoteStats(t, ctx, db, "posts", controlURI,
		expectedVoteStats{nativeUp: 7, nativeDown: 2, bridgedUp: 0, bridgedDown: 0, score: 5})
}

// A native author's post in a hosted community raises their upvote group when
// a hosted sweep applies a new upvote high, and the group survives every
// notification retention sweep.
func TestPollerSweepHostedUpvoteNotifiesNativeAuthorAndSurvivesRetention(t *testing.T) {
	t.Parallel()
	f := newNotificationPollerFixture(t)
	bridge := &aggregateServer{aggregates: map[string]servedAggregate{}}
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	postURI := f.hostedPost(t)
	bridge.replace(servedAggregate{URI: postURI, Upvotes: 3, UpdatedAt: f.now.Format(time.RFC3339Nano)})
	repo := f.notificationRepo()

	requireSweep(t, f.ctx, f.pollerWithHosted(t, nil, server.URL, server.Client(), repo))
	require.Equal(t, []string{postURI}, bridge.requestedURIs())
	require.Equal(t, 3, f.bridgedTotal(t, postURI))
	require.Equal(t, 1, f.groupCount(t, postURI))
	f.unread(t, repo, 1)

	sweeper, ok := postgres.NewNotificationRepository(f.db, postgres.WithBridgedUpvoteTotals()).(notifications.RetentionSweeper)
	require.True(t, ok)
	_, err := sweeper.SweepReadNotifications(f.ctx)
	require.NoError(t, err)
	_, err = sweeper.SweepUnreadOverflow(f.ctx)
	require.NoError(t, err)
	_, err = sweeper.SweepEmptyUpvoteGroups(f.ctx)
	require.NoError(t, err)
	_, err = sweeper.SweepHiddenReferenceNotifications(f.ctx)
	require.NoError(t, err)

	require.Equal(t, 1, f.groupCount(t, postURI), "the hosted upvote group survives retention")
	f.unread(t, repo, 1)
}
