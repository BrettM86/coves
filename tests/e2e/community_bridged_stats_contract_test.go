//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// communityBridgedStatsCollection is the record a trusted bridge publishes in a
// bridged community's repo with the source instance's counts.
const communityBridgedStatsCollection = "social.coves.community.bridgedStats"

// renderBridgedStats renders a served bridgedStats object in one comparable
// line, so each step's expectation is a literal and a mismatch prints both.
// asOf is rendered in UTC, so the comparison is on the instant.
func renderBridgedStats(stats *bridgedStatsView) string {
	if stats == nil {
		return "<absent>"
	}
	optional := func(v *int) string {
		if v == nil {
			return "-"
		}
		return fmt.Sprint(*v)
	}
	return fmt.Sprintf("subscribers=%d posts=%s comments=%s activeUsersMonth=%s asOf=%s",
		stats.Subscribers, optional(stats.Posts), optional(stats.Comments),
		optional(stats.ActiveUsersMonth), stats.AsOf.UTC().Format(time.RFC3339))
}

// TestFederatedCommunityBridgedStatsIngestion is the pipeline proof for
// community bridgedStats records.
//
// coves:ingestion-contract social.coves.community.bridgedStats
//
// Every write goes straight into the community's own repo and is observed only
// through social.coves.community.get:
//
//	create (trusted pds2 community) → bridgedStats served with the record's values
//	update                          → the new values; omitted counts absent
//	delete                          → bridgedStats absent, and STAYS absent
//	                                  after a later sentinel write is observed (Holds)
//	untrusted (primary-PDS community) → the record is ignored: after a sentinel
//	                                  write is observed, bridgedStats stays absent
//
// The create step is the direct proof that the community's stored pds_url is
// https://pds2.test. The consumer admits a bridgedStats record only when
// BridgeTrust trusts the community's STORED handle and pds_url, and pds2.test is
// the only trusted host; the e2e tier reads no AppView database state, so served
// stats are the observable consequence of that stored value
// (TestTrustedHostCommunityIndexedWithoutHostingRecord defers to this test).
//
// The untrusted half uses a community on the primary PDS, admitted through the
// normal hosting-record path: indexed, but not on a trusted bridge host.
func TestFederatedCommunityBridgedStatsIngestion(t *testing.T) {
	p := newPipeline(t)
	remote := testkit.NewFederatedPDS(t)
	creator := p.IndexedAccount(t, "bsc")

	observe := func(t *testing.T, did, description string, accept func(communityView) bool) communityView {
		t.Helper()
		var observed communityView
		p.Await(t, description, func() (bool, error) {
			view, err := p.Community(context.Background(), did)
			if done, err := testkit.PendingIfNotFound(err); !done || err != nil {
				return done, err
			}
			observed = view
			return accept(view), nil
		})
		return observed
	}
	statsAre := func(want string) func(communityView) bool {
		return func(v communityView) bool { return renderBridgedStats(v.BridgedStats) == want }
	}
	statsAbsent := func(did string) testkit.Probe {
		return func() (bool, error) {
			view, err := p.Community(context.Background(), did)
			if err != nil {
				return false, err
			}
			return view.BridgedStats == nil, nil
		}
	}

	// ---- trusted pds2 community -----------------------------------------
	community := federatedCommunityRepo(t, remote, "bs")
	requireRemoteHost(t, remote, community.DID)
	community.PutRecord(t, communityProfileCollection, "self",
		federatedCommunityProfile(remote, community, creator.DID,
			"bridged "+community.Name, "a bridged community publishing source-instance counts"))
	observe(t, community.DID, "the pds2 community to be indexed", func(communityView) bool { return true })

	// ---- create -----------------------------------------------------------
	community.PutRecord(t, communityBridgedStatsCollection, "self", map[string]any{
		"$type":            communityBridgedStatsCollection,
		"subscribers":      1234,
		"posts":            56,
		"comments":         78,
		"activeUsersMonth": 90,
		"asOf":             "2026-12-01T00:00:00Z",
	})
	const created = "subscribers=1234 posts=56 comments=78 activeUsersMonth=90 asOf=2026-12-01T00:00:00Z"
	view := observe(t, community.DID,
		"the pds2 community's bridgedStats to reach social.coves.community.get "+
			"(admission reads the stored pds_url, so this proves it is https://pds2.test)",
		statsAre(created))
	require.Equalf(t, created, renderBridgedStats(view.BridgedStats),
		"served bridgedStats are the direct proof that the stored community pds_url is https://pds2.test: "+
			"the consumer admits the record only for a community whose stored handle and pds_url a "+
			"trusted bridge host vouches for")

	// ---- update -----------------------------------------------------------
	community.PutRecord(t, communityBridgedStatsCollection, "self", map[string]any{
		"$type":       communityBridgedStatsCollection,
		"subscribers": 2000,
		"asOf":        "2026-12-02T00:00:00Z",
	})
	observe(t, community.DID,
		"the updated bridgedStats to replace the previous values, with the omitted counts absent",
		statsAre("subscribers=2000 posts=- comments=- activeUsersMonth=- asOf=2026-12-02T00:00:00Z"))

	// ---- delete -----------------------------------------------------------
	community.DeleteExistingRecord(t, communityBridgedStatsCollection, "self")
	observe(t, community.DID, "the deleted bridgedStats to disappear from social.coves.community.get",
		statsAre("<absent>"))

	// A later write on the same repo, observed, so the hold below starts after
	// the consumer has moved past the delete rather than racing it.
	sentinel := "after delete " + testkit.UniqueID(t)
	community.PutRecord(t, communityProfileCollection, "self",
		federatedCommunityProfile(remote, community, creator.DID,
			sentinel, "a bridged community publishing source-instance counts"))
	observe(t, community.DID, "the sentinel profile update after the bridgedStats delete",
		func(v communityView) bool { return v.DisplayName == sentinel })
	p.Holds(t, "the deleted bridgedStats to stay deleted", statsAbsent(community.DID))

	// ---- untrusted primary-PDS community --------------------------------
	hosted := provisionCommunityRepo(t, p, "bu")
	writeHostingRecord(t, p, hosted.DID)
	hosted.PutRecord(t, communityProfileCollection, "self",
		communityProfile(hosted, creator.DID, "hosted "+hosted.Name, "not on a trusted bridge host", "public"))
	observe(t, hosted.DID, "the primary-PDS community to be indexed", func(communityView) bool { return true })

	hosted.PutRecord(t, communityBridgedStatsCollection, "self", map[string]any{
		"$type":            communityBridgedStatsCollection,
		"subscribers":      1234,
		"posts":            56,
		"comments":         78,
		"activeUsersMonth": 90,
		"asOf":             "2026-12-01T00:00:00Z",
	})
	hostedSentinel := "after stats " + testkit.UniqueID(t)
	hosted.PutRecord(t, communityProfileCollection, "self",
		communityProfile(hosted, creator.DID, hostedSentinel, "not on a trusted bridge host", "public"))
	observe(t, hosted.DID, "the sentinel profile update after the untrusted bridgedStats write",
		func(v communityView) bool { return v.DisplayName == hostedSentinel })
	p.Holds(t, "an untrusted community's bridgedStats to stay unserved", statsAbsent(hosted.DID))
}
