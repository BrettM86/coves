//go:build integration

package jetstream

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// These tests exercise ingestion of the social.coves.community.bridgedStats
// record (rkey "self", in a bridged community's own repo) through
// CommunityEventConsumer.HandleEvent against real Postgres, with the rev gate
// on and https://pds.tdpl.io as the only trusted bridge PDS.

const (
	communityBridgedStatsCollection = "social.coves.community.bridgedStats"

	// trustedStatsDomain is under trustedBridgePDS's registrable domain
	// (tdpl.io), so a community with this handle domain on that PDS is a
	// trusted bridge community.
	trustedStatsDomain = "lemmy-world.tdpl.io"

	// Successive commits of one community repo, lexically ordered.
	statsRev1 = "3lcstats00001"
	statsRev2 = "3lcstats00002"
	statsRev3 = "3lcstats00003"
	statsRev4 = "3lcstats00004"
	statsRev5 = "3lcstats00005"

	// seededStatsJSON is the valid record trusted rows are seeded with.
	seededStatsJSON = `{"$type":"social.coves.community.bridgedStats","subscribers":1234,"posts":56,"comments":78,"activeUsersMonth":90,"asOf":"2026-12-01T00:00:00Z"}`
)

// communityBridgedStats is the five bridged_* columns of one communities row.
type communityBridgedStats struct {
	subscribers      int64
	posts            *int64
	comments         *int64
	activeUsersMonth *int64
	asOf             *time.Time
}

func statsCount(n int64) *int64 { return &n }

func statsTime(t *testing.T, value string) *time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return &parsed
}

// seededStats is what seededStatsJSON stores.
func seededStats(t *testing.T) communityBridgedStats {
	return communityBridgedStats{
		subscribers: 1234, posts: statsCount(56), comments: statsCount(78),
		activeUsersMonth: statsCount(90), asOf: statsTime(t, "2026-12-01T00:00:00Z"),
	}
}

// clearedStats is a row with no bridged stats: zero subscribers, the rest NULL.
func clearedStats() communityBridgedStats { return communityBridgedStats{} }

type communityStatsHarness struct {
	f        *hostingGateFixture
	consumer *CommunityEventConsumer
}

func newCommunityStatsHarness(t *testing.T) *communityStatsHarness {
	t.Helper()
	f := newHostingGateFixture(t)
	return &communityStatsHarness{
		f: f,
		consumer: f.consumer(
			WithCommunityRevGate(NewRevGate(f.db)),
			WithCommunityBridgeTrust(trustingBridge()),
		),
	}
}

// newDID returns a community DID unique to this test.
func (h *communityStatsHarness) newDID(t *testing.T) (did, id string) {
	t.Helper()
	id = testkit.UniqueID(t)
	return fixtures.DID("cstats" + id), id
}

// seedCommunity inserts a communities row whose handle is under handleDomain
// and whose stored PDS is pdsURL.
func (h *communityStatsHarness) seedCommunity(t *testing.T, handleDomain, pdsURL string) string {
	t.Helper()
	did, id := h.newDID(t)
	h.insertCommunity(t, did, id, handleDomain, pdsURL)
	return did
}

func (h *communityStatsHarness) insertCommunity(t *testing.T, did, id, handleDomain, pdsURL string) {
	t.Helper()
	insertBridgedCommunityOnPDS(t, h.f.db, did, "c-s"+id+"."+handleDomain, fixtures.DID("owner"+id), pdsURL)
}

// statsEvent is a bridgedStats commit; recordJSON is decoded the way the
// Jetstream reader decodes a record (numbers become float64). A delete passes "".
func statsEvent(t *testing.T, did, operation, rkey, rev, recordJSON string) *JetstreamEvent {
	t.Helper()
	var record map[string]interface{}
	cid := ""
	if recordJSON != "" {
		require.NoError(t, json.Unmarshal([]byte(recordJSON), &record))
		cid = gateRecordCID
	}
	return revCommitEvent(did, communityBridgedStatsCollection, operation, rkey, rev, cid, time.Now().UnixMicro(), record)
}

func (h *communityStatsHarness) handle(t *testing.T, event *JetstreamEvent) {
	t.Helper()
	require.NoError(t, h.consumer.HandleEvent(context.Background(), event),
		"%s %s/%s at %s", event.Commit.Operation, event.Commit.Collection, event.Commit.RKey, event.Commit.Rev)
}

func (h *communityStatsHarness) read(t *testing.T, did string) communityBridgedStats {
	t.Helper()
	var got communityBridgedStats
	err := h.f.db.QueryRowContext(context.Background(), `
		SELECT bridged_subscriber_count, bridged_post_count, bridged_comment_count,
		       bridged_active_users_month, bridged_stats_as_of
		FROM communities WHERE did = $1`, did).
		Scan(&got.subscribers, &got.posts, &got.comments, &got.activeUsersMonth, &got.asOf)
	require.NoError(t, err)
	return got
}

func (h *communityStatsHarness) assertStats(t *testing.T, did string, want communityBridgedStats) {
	t.Helper()
	got := h.read(t, did)
	require.Equal(t, want.subscribers, got.subscribers, "bridged_subscriber_count")
	require.Equal(t, want.posts, got.posts, "bridged_post_count")
	require.Equal(t, want.comments, got.comments, "bridged_comment_count")
	require.Equal(t, want.activeUsersMonth, got.activeUsersMonth, "bridged_active_users_month")
	if want.asOf == nil {
		require.Nil(t, got.asOf, "bridged_stats_as_of")
		return
	}
	require.NotNil(t, got.asOf, "bridged_stats_as_of")
	require.True(t, want.asOf.Equal(*got.asOf), "bridged_stats_as_of: want %s, got %s", want.asOf, got.asOf)
}

// B1, R3: a trusted community's stats are stored, and each newer rev replaces
// them wholesale, even when its asOf is earlier or far in the future.
func TestCommunityBridgedStats_TrustedIndexAndUpdate(t *testing.T) {
	h := newCommunityStatsHarness(t)
	did := h.seedCommunity(t, trustedStatsDomain, trustedBridgePDS)

	h.handle(t, statsEvent(t, did, "create", "self", statsRev1, seededStatsJSON))
	h.assertStats(t, did, seededStats(t))

	h.handle(t, statsEvent(t, did, "update", "self", statsRev2,
		`{"$type":"social.coves.community.bridgedStats","subscribers":2000,"asOf":"2026-11-01T00:00:00Z"}`))
	h.assertStats(t, did, communityBridgedStats{subscribers: 2000, asOf: statsTime(t, "2026-11-01T00:00:00Z")})

	h.handle(t, statsEvent(t, did, "update", "self", statsRev3,
		`{"$type":"social.coves.community.bridgedStats","subscribers":100000000,"posts":0,"asOf":"2999-01-01T00:00:00Z"}`))
	h.assertStats(t, did, communityBridgedStats{
		subscribers: 100000000, posts: statsCount(0), asOf: statsTime(t, "2999-01-01T00:00:00Z"),
	})
}

// B2, R1, R2: a record from an untrusted community, at a non-self rkey, or
// failing validation is ignored without error and leaves the stored stats as
// they were.
func TestCommunityBridgedStats_RejectedRecordsLeaveStatsUnchanged(t *testing.T) {
	const validUpdate = `{"$type":"social.coves.community.bridgedStats","subscribers":2000,"posts":1,"comments":2,"activeUsersMonth":3,"asOf":"2026-12-02T00:00:00Z"}`

	tests := []struct {
		name         string
		handleDomain string
		pdsURL       string
		rkey         string
		recordJSON   string
	}{
		{name: "indexed community on an untrusted PDS", handleDomain: trustedStatsDomain, pdsURL: untrustedPDS, rkey: "self", recordJSON: validUpdate},
		{name: "trusted PDS with an off-domain handle", handleDomain: "other.test", pdsURL: trustedBridgePDS, rkey: "self", recordJSON: validUpdate},
		{name: "rkey other", rkey: "other", recordJSON: validUpdate},
		{
			name: "subscribers over the ceiling", rkey: "self",
			recordJSON: `{"subscribers":100000001,"asOf":"2026-12-02T00:00:00Z"}`,
		},
		{
			name: "negative subscribers", rkey: "self",
			recordJSON: `{"subscribers":-1,"asOf":"2026-12-02T00:00:00Z"}`,
		},
		{
			name: "posts over the ceiling", rkey: "self",
			recordJSON: `{"subscribers":2000,"posts":100000001,"asOf":"2026-12-02T00:00:00Z"}`,
		},
		{
			name: "negative comments", rkey: "self",
			recordJSON: `{"subscribers":2000,"comments":-1,"asOf":"2026-12-02T00:00:00Z"}`,
		},
		{
			name: "non-integer activeUsersMonth", rkey: "self",
			recordJSON: `{"subscribers":2000,"activeUsersMonth":1.5,"asOf":"2026-12-02T00:00:00Z"}`,
		},
		{
			name: "subscribers as a string", rkey: "self",
			recordJSON: `{"subscribers":"5","asOf":"2026-12-02T00:00:00Z"}`,
		},
		{
			name: "missing subscribers", rkey: "self",
			recordJSON: `{"posts":1,"asOf":"2026-12-02T00:00:00Z"}`,
		},
		{
			name: "missing asOf", rkey: "self",
			recordJSON: `{"subscribers":2000}`,
		},
		{
			name: "unparseable asOf", rkey: "self",
			recordJSON: `{"subscribers":2000,"asOf":"not-a-date"}`,
		},
		{
			name: "asOf past year 9999 in UTC", rkey: "self",
			recordJSON: `{"subscribers":2000,"asOf":"9999-12-31T23:59:59-01:00"}`,
		},
		{
			name: "asOf before year 1 in UTC", rkey: "self",
			recordJSON: `{"subscribers":2000,"asOf":"0000-01-01T00:00:00+01:00"}`,
		},
		{
			name: "asOf with a -00:00 offset", rkey: "self",
			recordJSON: `{"subscribers":2000,"asOf":"2026-12-02T00:00:00-00:00"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newCommunityStatsHarness(t)
			handleDomain, pdsURL := tc.handleDomain, tc.pdsURL
			trusted := pdsURL == ""
			if trusted {
				handleDomain, pdsURL = trustedStatsDomain, trustedBridgePDS
			}
			did := h.seedCommunity(t, handleDomain, pdsURL)

			if trusted {
				h.handle(t, statsEvent(t, did, "create", "self", statsRev1, seededStatsJSON))
			} else {
				// An untrusted community cannot store stats through the
				// consumer, so its prior state is written directly.
				_, err := h.f.db.ExecContext(context.Background(), `
					UPDATE communities SET bridged_subscriber_count = 1234, bridged_post_count = 56,
						bridged_comment_count = 78, bridged_active_users_month = 90,
						bridged_stats_as_of = '2026-12-01T00:00:00Z'
					WHERE did = $1`, did)
				require.NoError(t, err)
			}
			h.assertStats(t, did, seededStats(t))

			h.handle(t, statsEvent(t, did, "update", tc.rkey, statsRev2, tc.recordJSON))
			h.assertStats(t, did, seededStats(t))
		})
	}
}

// B3: a record for a repo with no community row is retried later rather than
// dropped, and applies once the community is indexed.
func TestCommunityBridgedStats_RedrivesUntilCommunityIndexed(t *testing.T) {
	h := newCommunityStatsHarness(t)
	did, id := h.newDID(t)
	event := statsEvent(t, did, "create", "self", statsRev1, seededStatsJSON)

	err := h.consumer.HandleEvent(context.Background(), event)
	require.ErrorIs(t, err, ErrUnresolvedReference)

	h.insertCommunity(t, did, id, trustedStatsDomain, trustedBridgePDS)
	h.handle(t, event)
	h.assertStats(t, did, seededStats(t))
}

// B4: deleting the self record clears the stats; a non-self delete is ignored;
// a delete for a repo with no community row is a no-op.
func TestCommunityBridgedStats_Delete(t *testing.T) {
	h := newCommunityStatsHarness(t)
	did := h.seedCommunity(t, trustedStatsDomain, trustedBridgePDS)
	h.handle(t, statsEvent(t, did, "create", "self", statsRev1, seededStatsJSON))

	h.handle(t, statsEvent(t, did, "delete", "other", statsRev2, ""))
	h.assertStats(t, did, seededStats(t))

	h.handle(t, statsEvent(t, did, "delete", "self", statsRev3, ""))
	h.assertStats(t, did, clearedStats())

	unknownDID, _ := h.newDID(t)
	h.handle(t, statsEvent(t, unknownDID, "delete", "self", statsRev1, ""))
}

// B5: the rev gate orders bridgedStats creates and deletes; a stale copy from
// a lagging feed neither resurrects deleted stats nor clears newer ones.
func TestCommunityBridgedStats_RevisionGateOrdersCreateAndDelete(t *testing.T) {
	h := newCommunityStatsHarness(t)
	did := h.seedCommunity(t, trustedStatsDomain, trustedBridgePDS)

	h.handle(t, statsEvent(t, did, "create", "self", statsRev2, seededStatsJSON))
	h.handle(t, statsEvent(t, did, "delete", "self", statsRev3, ""))
	h.assertStats(t, did, clearedStats())

	h.handle(t, statsEvent(t, did, "create", "self", statsRev1, seededStatsJSON))
	h.assertStats(t, did, clearedStats())
	h.handle(t, statsEvent(t, did, "create", "self", statsRev2, seededStatsJSON))
	h.assertStats(t, did, clearedStats())

	h.handle(t, statsEvent(t, did, "create", "self", statsRev5,
		`{"$type":"social.coves.community.bridgedStats","subscribers":3000,"posts":4,"asOf":"2026-12-03T00:00:00Z"}`))
	h.handle(t, statsEvent(t, did, "delete", "self", statsRev4, ""))
	h.assertStats(t, did, communityBridgedStats{
		subscribers: 3000, posts: statsCount(4), asOf: statsTime(t, "2026-12-03T00:00:00Z"),
	})
}

// B6: a community whose profile is deleted (hard-deleting its row) and then
// re-created gets its stats back when the stats record arrives at a newer rev.
// The profile create and delete run through the real profile handler, with the
// hosting-gate fixture's resolver naming the trusted bridge PDS.
func TestCommunityBridgedStats_RestoredAfterProfileDeleteAndRecreate(t *testing.T) {
	h := newCommunityStatsHarness(t)
	did, _ := h.f.newCommunity(t, "c-s", trustedStatsDomain, trustedBridgePDS)

	h.handle(t, gateProfileEvent(did, "create", statsRev1, gateBridgeHost, "Stats fixture"))
	require.True(t, h.f.communityIndexed(t, did), "profile create must index the community")
	h.handle(t, statsEvent(t, did, "create", "self", statsRev2, seededStatsJSON))
	h.assertStats(t, did, seededStats(t))

	h.handle(t, gateProfileEvent(did, "delete", statsRev3, gateBridgeHost, "Stats fixture"))
	require.False(t, h.f.communityIndexed(t, did), "profile delete must remove the community")

	h.handle(t, gateProfileEvent(did, "create", statsRev4, gateBridgeHost, "Stats fixture"))
	require.True(t, h.f.communityIndexed(t, did), "profile re-create must index the community")

	h.handle(t, statsEvent(t, did, "update", "self", statsRev5,
		`{"$type":"social.coves.community.bridgedStats","subscribers":1300,"posts":60,"comments":80,"activeUsersMonth":95,"asOf":"2026-12-05T00:00:00Z"}`))
	h.assertStats(t, did, communityBridgedStats{
		subscribers: 1300, posts: statsCount(60), comments: statsCount(80),
		activeUsersMonth: statsCount(95), asOf: statsTime(t, "2026-12-05T00:00:00Z"),
	})
}

// R2: an asOf whose sub-microsecond digits would make Postgres round it past
// year 9999 is either dropped or stored as a value the community view can
// still marshal. Postgres rounds TIMESTAMPTZ input to microseconds, so
// 9999-12-31T23:59:59.9999999Z sent at nanosecond precision would become
// 10000-01-01, which encoding/json refuses.
func TestCommunityBridgedStats_SubMicrosecondAsOfNeverRoundsPastYear9999(t *testing.T) {
	h := newCommunityStatsHarness(t)
	did := h.seedCommunity(t, trustedStatsDomain, trustedBridgePDS)
	h.handle(t, statsEvent(t, did, "create", "self", statsRev1, seededStatsJSON))

	h.handle(t, statsEvent(t, did, "update", "self", statsRev2,
		`{"$type":"social.coves.community.bridgedStats","subscribers":2000,"asOf":"9999-12-31T23:59:59.9999999Z"}`))

	got := h.read(t, did)
	require.NotNil(t, got.asOf, "bridged_stats_as_of")
	require.LessOrEqual(t, got.asOf.UTC().Year(), 9999, "stored asOf %s", got.asOf)

	community, err := h.f.repo.GetByDID(context.Background(), did)
	require.NoError(t, err)
	_, err = json.Marshal(community.ToCommunityViewDetailed())
	require.NoError(t, err, "marshal detailed view")
	_, err = json.Marshal(community.ToCommunityView())
	require.NoError(t, err, "marshal view")
}
