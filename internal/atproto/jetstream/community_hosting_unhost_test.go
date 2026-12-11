//go:build integration

package jetstream

import (
	"context"
	"errors"
	"testing"
	"time"

	"Coves/internal/core/communities"
	"Coves/internal/core/feedgen"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"
)

// Unhosting on a hosting-record delete: when the host a community names as
// hostedBy deletes its social.coves.community.hosting record, the community is
// marked unhosted (communities.unhosted_at) and drops out of the discovery and
// name-resolution reads, while its DID-keyed row, posts, feed and
// subscriptions stay. An accepted create or update from that same host clears
// the mark. Rows are seeded with SQL; events go through HandleEvent.

// unhostCommunity is a communities row seeded for these tests.
type unhostCommunity struct {
	did    string
	name   string
	handle string // the bare handle, <name>.coves.social
}

// seedIndexedCommunity inserts a public communities row named namePrefix+id,
// hosted by hostDID, with handle <name>.<handleDomain>, origin origin and
// pds_url pdsURL. Its owner is a seeded user.
func (f *hostingGateFixture) seedIndexedCommunity(t *testing.T, namePrefix, hostDID, handleDomain, origin, pdsURL string) unhostCommunity {
	t.Helper()
	id := testkit.UniqueID(t)
	c := unhostCommunity{did: fixtures.DID(namePrefix + id), name: namePrefix + id}
	c.handle = c.name + "." + handleDomain
	ownerDID := fixtures.DID("owner" + id)
	insertBridgedUser(t, f.db, ownerDID, "owner"+id+".test")
	if _, err := f.db.ExecContext(context.Background(),
		`INSERT INTO communities (did, handle, name, display_name, description, owner_did, created_by_did,
			hosted_by_did, pds_url, origin, visibility, created_at)
		 VALUES ($1, $2, $3, 'Unhost fixture', 'hosting record fixture', $4, $4, $5, $6, $7, 'public', NOW())`,
		c.did, c.handle, c.name, ownerDID, hostDID, pdsURL, origin); err != nil {
		t.Fatalf("seed community %s: %v", c.did, err)
	}
	return c
}

// hostingEvent is a hosting record commit from hostRepo for rkey. A create or
// update carries a record naming recordCommunity.
func hostingEvent(hostRepo, operation, rev, rkey, recordCommunity string) *JetstreamEvent {
	commit := &CommitEvent{
		Rev:        rev,
		Operation:  operation,
		Collection: communities.HostingCollection,
		RKey:       rkey,
	}
	if operation != "delete" {
		commit.CID = gateRecordCID
		commit.Record = gateHostingValue(recordCommunity)
	}
	return &JetstreamEvent{Did: hostRepo, TimeUS: time.Now().UnixMicro(), Kind: "commit", Commit: commit}
}

func (f *hostingGateFixture) handle(t *testing.T, consumer *CommunityEventConsumer, event *JetstreamEvent) {
	t.Helper()
	if err := consumer.HandleEvent(context.Background(), event); err != nil {
		t.Fatalf("%s %s from %s at %s: HandleEvent: expected nil, got %v",
			event.Commit.Operation, event.Commit.RKey, event.Did, event.Commit.Rev, err)
	}
}

// assertUnhosted checks whether did's communities.unhosted_at is set.
func (f *hostingGateFixture) assertUnhosted(t *testing.T, did string, want bool) {
	t.Helper()
	var unhosted bool
	if err := f.db.QueryRowContext(context.Background(),
		`SELECT unhosted_at IS NOT NULL FROM communities WHERE did = $1`, did).Scan(&unhosted); err != nil {
		t.Errorf("query unhosted_at of %s: %v", did, err)
		return
	}
	if unhosted != want {
		t.Errorf("expected unhosted_at set = %v for %s, got %v", want, did, unhosted)
	}
}

// assertCommunityReads checks that c is (visible) or is not (!visible)
// returned by the list, search and name-resolution reads of the real repo.
// subscriberDID, when set, also checks the subscriber-filtered list.
func (f *hostingGateFixture) assertCommunityReads(t *testing.T, c unhostCommunity, visible bool, subscriberDID string) {
	t.Helper()
	ctx := context.Background()

	listed := func(label string, req communities.ListCommunitiesRequest) {
		rows, err := f.repo.List(ctx, req)
		if err != nil {
			t.Errorf("%s: List: %v", label, err)
			return
		}
		found := false
		for _, row := range rows {
			if row.DID == c.did {
				found = true
			}
		}
		if found != visible {
			t.Errorf("%s: expected %s listed = %v, got %v", label, c.did, visible, found)
		}
	}
	listed("List", communities.ListCommunitiesRequest{Limit: 100})
	if subscriberDID != "" {
		listed("List by subscriber", communities.ListCommunitiesRequest{SubscriberDID: subscriberDID, Limit: 100})
	}

	wantTotal := 0
	if visible {
		wantTotal = 1
	}
	rows, total, err := f.repo.Search(ctx, communities.SearchCommunitiesRequest{Query: c.name, Limit: 50})
	if err != nil {
		t.Errorf("Search: %v", err)
	} else {
		found := false
		for _, row := range rows {
			if row.DID == c.did {
				found = true
			}
		}
		if found != visible {
			t.Errorf("Search %q: expected %s in results = %v, got %v", c.name, c.did, visible, found)
		}
		if total != wantTotal {
			t.Errorf("Search %q: expected total %d, got %d", c.name, wantTotal, total)
		}
	}

	checkDID := func(label, got string, err error) {
		if visible {
			if err != nil || got != c.did {
				t.Errorf("%s: expected %s, got %q (err %v)", label, c.did, got, err)
			}
			return
		}
		if !errors.Is(err, communities.ErrCommunityNotFound) {
			t.Errorf("%s: expected ErrCommunityNotFound, got %q (err %v)", label, got, err)
		}
	}
	byHandle, err := f.repo.GetByHandle(ctx, c.handle)
	checkDID("GetByHandle", communityDIDOf(byHandle), err)
	byName, err := f.repo.GetByNameAndOrigin(ctx, c.name, "coves.social")
	checkDID("GetByNameAndOrigin", communityDIDOf(byName), err)
	did, err := communities.LookupDIDByHandle(ctx, f.repo, c.handle)
	checkDID("LookupDIDByHandle (bare)", did, err)
	did, err = communities.LookupDIDByHandle(ctx, f.repo, "c-"+c.handle)
	checkDID("LookupDIDByHandle (legacy c-)", did, err)
	did, err = f.repo.GetDIDByNameAndOrigin(ctx, c.name, "coves.social")
	checkDID("GetDIDByNameAndOrigin", did, err)
}

func communityDIDOf(c *communities.Community) string {
	if c == nil {
		return ""
	}
	return c.DID
}

// B1: a delete from the community's own host unhosts it: gone from discovery
// and name resolution, still reachable by DID with its posts, feed and
// subscriptions; another community of the same host is untouched.
func TestCommunityHostingUnhost_DeleteUnhostsCommunity(t *testing.T) {
	f := newHostingGateFixture(t)
	ctx := context.Background()
	consumer := f.consumer(WithCommunityRevGate(NewRevGate(f.db)), WithCommunityBridgeTrust(trustingBridge()))

	x := f.seedIndexedCommunity(t, "ux", gateCovesHost, "coves.social", "coves.social", f.community.srv.URL)
	y := f.seedIndexedCommunity(t, "uy", gateCovesHost, "coves.social", "coves.social", f.community.srv.URL)
	f.seedHostingRow(t, gateCovesHost, x.did)
	f.seedHostingRow(t, gateCovesHost, y.did)

	authorDID := fixtures.DID("uxauthor" + testkit.UniqueID(t))
	postURI := fixtures.Post(t, f.db, x.did, authorDID, "Unhost fixture post", 3, time.Now().Add(-time.Hour))
	subscriberDID := fixtures.DID("uxsub" + testkit.UniqueID(t))
	insertBridgedUser(t, f.db, subscriberDID, "uxsub"+testkit.UniqueID(t)+".test")
	subscriptionURI := "at://" + subscriberDID + "/" + subscriptionCollection + "/3kunhostsub1"
	if _, err := f.db.ExecContext(ctx,
		`INSERT INTO community_subscriptions (user_did, community_did, subscribed_at, record_uri, record_cid, content_visibility)
		 VALUES ($1, $2, NOW(), $3, 'bafyunhostsub1', 3)`, subscriberDID, x.did, subscriptionURI); err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	f.assertCommunityReads(t, x, true, subscriberDID) // fixture: visible before the delete

	f.handle(t, consumer, hostingEvent(gateCovesHost, "delete", "3lunhostb1a1", x.did, ""))

	f.assertCommunityReads(t, x, false, subscriberDID)
	if got, err := f.repo.GetByDID(ctx, x.did); err != nil || got.DID != x.did {
		t.Errorf("GetByDID: expected %s still returned, got %v (err %v)", x.did, communityDIDOf(got), err)
	}
	f.assertUnhosted(t, x.did, true)

	var postCount int
	if err := f.db.QueryRowContext(ctx,
		`SELECT count(*) FROM posts WHERE uri = $1 AND community_did = $2 AND title = 'Unhost fixture post' AND deleted_at IS NULL`,
		postURI, x.did).Scan(&postCount); err != nil {
		t.Fatalf("query post: %v", err)
	}
	if postCount != 1 {
		t.Errorf("expected X's post row unchanged (1 row), got %d", postCount)
	}
	var subURI, subCID string
	var subVisibility int
	if err := f.db.QueryRowContext(ctx,
		`SELECT record_uri, record_cid, content_visibility FROM community_subscriptions WHERE user_did = $1 AND community_did = $2`,
		subscriberDID, x.did).Scan(&subURI, &subCID, &subVisibility); err != nil {
		t.Errorf("expected X's subscription row unchanged: %v", err)
	} else if subURI != subscriptionURI || subCID != "bafyunhostsub1" || subVisibility != 3 {
		t.Errorf("expected subscription (%s, bafyunhostsub1, 3), got (%s, %s, %d)", subscriptionURI, subURI, subCID, subVisibility)
	}

	feed := feedgen.NewService(
		feedgen.NewRegistry(gateCovesHost, feedgen.NewBuiltin(postgres.NewNewGenerator(f.db))),
		postgres.NewPostHydrator(f.db), postgres.NewCursorSigner("unhost-test-cursor-secret"))
	page, err := feed.GetFeed(ctx, feedgen.GetFeedRequest{
		Scope: feedgen.Scope{Name: feedgen.ScopeCommunity, CommunityDID: x.did},
		Feed:  "at://" + gateCovesHost + "/" + feedgen.GeneratorCollection + "/new",
		Limit: 10,
	})
	if err != nil {
		t.Errorf("community feed of %s: %v", x.did, err)
	} else if len(page.Feed) != 1 || page.Feed[0].Post == nil || page.Feed[0].Post.URI != postURI {
		var uris []string
		for _, item := range page.Feed {
			if item.Post != nil {
				uris = append(uris, item.Post.URI)
			}
		}
		t.Errorf("community feed of %s: expected [%s], got %v", x.did, postURI, uris)
	}

	newSubscriber := fixtures.DID("uxsub2" + testkit.UniqueID(t))
	insertBridgedUser(t, f.db, newSubscriber, "uxsubtwo"+testkit.UniqueID(t)+".test")
	f.handle(t, consumer, revCommitEvent(newSubscriber, subscriptionCollection, "create", "3kunhostsub2", revA,
		"bafyunhostsub2", time.Now().UnixMicro(), subscriptionRecord(x.did, float64(2))))
	var newSubCount int
	if err := f.db.QueryRowContext(ctx,
		`SELECT count(*) FROM community_subscriptions WHERE user_did = $1 AND community_did = $2`,
		newSubscriber, x.did).Scan(&newSubCount); err != nil {
		t.Fatalf("query new subscription: %v", err)
	}
	if newSubCount != 1 {
		t.Errorf("expected a subscription to unhosted %s indexed (1 row), got %d", x.did, newSubCount)
	}

	f.assertUnhosted(t, y.did, false)
	f.assertCommunityReads(t, y, true, "")
}

// B2: an accepted create or update from the community's own host restores an
// unhosted community to every read.
func TestCommunityHostingUnhost_HostRecordRestores(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		t.Run(operation, func(t *testing.T) {
			f := newHostingGateFixture(t)
			consumer := f.consumer(WithCommunityRevGate(NewRevGate(f.db)), WithCommunityBridgeTrust(trustingBridge()))
			x := f.seedIndexedCommunity(t, "ux", gateCovesHost, "coves.social", "coves.social", f.community.srv.URL)
			f.seedHostingRow(t, gateCovesHost, x.did)

			f.handle(t, consumer, hostingEvent(gateCovesHost, "delete", "3lunhostb2a1", x.did, ""))
			f.assertUnhosted(t, x.did, true)
			f.assertCommunityReads(t, x, false, "")

			f.handle(t, consumer, hostingEvent(gateCovesHost, operation, "3lunhostb2a2", x.did, x.did))
			f.assertUnhosted(t, x.did, false)
			f.assertCommunityReads(t, x, true, "")
		})
	}
}

// B3: every other hosting event leaves unhosted_at alone, and a delete from the
// host marks the community even when its hosting row is already gone.
func TestCommunityHostingUnhost_OtherEventsLeaveMarkAlone(t *testing.T) {
	f := newHostingGateFixture(t)
	consumer := f.consumer(WithCommunityRevGate(NewRevGate(f.db)), WithCommunityBridgeTrust(trustingBridge()))

	tests := []struct {
		name         string
		bridged      bool   // the community is a BridgeTrust-trusted bridge community
		noHostingRow bool   // no community_hosting_records row is seeded
		unhostFirst  bool   // a delete from the host unhosts it before the event
		repo         string // the event's repo
		operation    string
		mismatched   bool // the record names another community than its rkey
		wantUnhosted bool
	}{
		{name: "a delete from another repo", repo: gateOtherHost, operation: "delete", wantUnhosted: false},
		{name: "a delete from the host of a trusted bridge community", bridged: true, repo: gateCovesHost, operation: "delete", wantUnhosted: false},
		{name: "a mismatched update from the host of a hosted community", repo: gateCovesHost, operation: "update", mismatched: true, wantUnhosted: false},
		{name: "a mismatched update from the host of an unhosted community", unhostFirst: true, repo: gateCovesHost, operation: "update", mismatched: true, wantUnhosted: true},
		{name: "a create from another host for an unhosted community", unhostFirst: true, repo: gateOtherHost, operation: "create", wantUnhosted: true},
		{name: "an update from another host for an unhosted community", unhostFirst: true, repo: gateOtherHost, operation: "update", wantUnhosted: true},
		{name: "a delete from the host with no hosting row stored", noHostingRow: true, repo: gateCovesHost, operation: "delete", wantUnhosted: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var c unhostCommunity
			if tc.bridged {
				c = f.seedIndexedCommunity(t, "ub", gateCovesHost, "lemmy-world.tdpl.io", "lemmy.world", trustedBridgePDS)
				if !trustingBridge().TrustsCommunity(c.handle, trustedBridgePDS) {
					t.Fatalf("fixture: expected BridgeTrust to trust %s on %s", c.handle, trustedBridgePDS)
				}
			} else {
				c = f.seedIndexedCommunity(t, "ux", gateCovesHost, "coves.social", "coves.social", f.community.srv.URL)
			}
			if !tc.noHostingRow {
				f.seedHostingRow(t, gateCovesHost, c.did)
			}
			if tc.unhostFirst {
				f.handle(t, consumer, hostingEvent(gateCovesHost, "delete", "3lunhostb3a1", c.did, ""))
				f.assertUnhosted(t, c.did, true)
			}

			recordCommunity := c.did
			if tc.mismatched {
				recordCommunity = gateMismatchedID
			}
			f.handle(t, consumer, hostingEvent(tc.repo, tc.operation, "3lunhostb3a2", c.did, recordCommunity))
			f.assertUnhosted(t, c.did, tc.wantUnhosted)
		})
	}
}

// B3r: the rev gate orders unhosting against restoring: a stale create does
// not restore a community a newer delete unhosted, and a stale delete does not
// unhost a community a newer create restored.
func TestCommunityHostingUnhost_RevGate(t *testing.T) {
	f := newHostingGateFixture(t)
	consumer := f.consumer(WithCommunityRevGate(NewRevGate(f.db)), WithCommunityBridgeTrust(trustingBridge()))

	type step struct {
		operation string
		rev       string
	}
	tests := []struct {
		name         string
		steps        []step
		wantUnhosted bool
	}{
		{
			name:         "a stale create after a delete leaves it unhosted",
			steps:        []step{{"delete", "3lunhostrv02"}, {"create", "3lunhostrv01"}},
			wantUnhosted: true,
		},
		{
			name:         "a stale delete after a create leaves it hosted",
			steps:        []step{{"create", "3lunhostrv03"}, {"delete", "3lunhostrv02"}},
			wantUnhosted: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := f.seedIndexedCommunity(t, "ux", gateCovesHost, "coves.social", "coves.social", f.community.srv.URL)
			f.seedHostingRow(t, gateCovesHost, c.did)
			for _, s := range tc.steps {
				f.handle(t, consumer, hostingEvent(gateCovesHost, s.operation, s.rev, c.did, c.did))
			}
			f.assertUnhosted(t, c.did, tc.wantUnhosted)
		})
	}
}
