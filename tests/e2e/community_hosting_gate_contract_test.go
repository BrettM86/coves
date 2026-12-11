//go:build e2e

package e2e

import (
	"context"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// TestCommunityIndexedOnlyOnceItsHostVouches is the pipeline proof for
// social.coves.community.hosting.
//
// coves:ingestion-contract social.coves.community.hosting
//
// The AppView indexes an account as a community only when its
// social.coves.community.profile/self names hostedBy H AND H's repo holds
// social.coves.community.hosting/<account DID>. A profile alone leaves the
// account an ordinary account, and a hosting record that arrives later turns it
// into a community.
//
//	profile, no hosting record → community.get answers not-found, and stays so
//	server writes hosting record → community.get serves the community
//
// # HOW THE NEGATIVE IS BOUNDED
//
// As in TestFederatedIdentityIsNotIndexed: the profile is followed by a
// deliberately malformed social.coves.community.block written into the SAME
// repo, which the SAME consumer (communities) takes and dead-letters
// (createBlock rejects a subject-less record as ErrPermanentEvent). When the
// communities dead-letter counter moves by exactly one, the profile that
// preceded the block in the repo's commit order has already been through the
// handler, so the not-found below is the consumer's verdict rather than a
// verdict it has not reached yet. Holds then shows nothing later changes it.
func TestCommunityIndexedOnlyOnceItsHostVouches(t *testing.T) {
	p := newPipeline(t)

	creator := p.IndexedAccount(t, "hgc")
	community := provisionCommunityRepo(t, p, "hg")
	displayName := "hosting gate " + testkit.UniqueID(t)

	// ---- a profile with no hosting record ------------------------------------
	before := p.counters(t, "communities")

	community.PutRecord(t, communityProfileCollection, "self",
		communityProfile(community, creator.DID, displayName, "waits for its host to vouch for it", "public"))

	// THE BOUND: written second, into the same repo, consumed by the same
	// consumer as the profile.
	community.PutRecord(t, communityBlockCollection, testkit.TID(),
		malformedBlockRecord(communityBlockCollection))

	var window blockDelivery
	p.Await(t, "the communities consumer to dead-letter the malformed block that bounds the profile",
		func() (bool, error) {
			after, err := p.countersOrErr("communities")
			if err != nil {
				return false, err
			}
			window = blockDelivery{before: before, after: after}
			return after.DeadLettered > before.DeadLettered, nil
		})
	// Exactly one: the malformed block. A second dead letter would mean the
	// profile without a hosting record failed rather than being left alone.
	window.requireRejected(t,
		"a subject-less community block written into the community's repo, bounding the profile")

	notACommunity := func() (bool, error) {
		_, err := p.Community(context.Background(), community.DID)
		if err == nil {
			return false, nil
		}
		if testkit.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	ok, err := notACommunity()
	require.NoError(t, err)
	require.Truef(t, ok,
		"the AppView indexed %s as a community from its profile alone: no "+
			"social.coves.community.hosting/%s exists in the did:web:coves.social repo, so the "+
			"account must stay an ordinary account", community.DID, community.DID)
	p.Holds(t, "the community without a hosting record to STAY unindexed", notACommunity)

	// ---- the host vouches ----------------------------------------------------
	writeHostingRecord(t, p, community.DID)

	var view communityView
	p.Await(t, "the hosting record to get the community indexed and served by social.coves.community.get",
		func() (bool, error) {
			served, err := p.Community(context.Background(), community.DID)
			if done, err := testkit.PendingIfNotFound(err); !done || err != nil {
				return done, err
			}
			view = served
			return true, nil
		})

	require.Equal(t, community.DID, view.DID)
	require.Equal(t, community.Handle, view.Handle)
	require.Equal(t, displayName, view.DisplayName)
	require.Equal(t, "did:web:coves.social", view.HostedBy)
}
