//go:build integration

package jetstream

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/communities"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	_ "github.com/lib/pq"
)

// The community creation gate: an account is indexed as a community only when
// its profile names hostedBy AND that host's repo holds
// social.coves.community.hosting/<account DID>. A profile without one is
// silently not indexed (HandleEvent returns nil, nothing dead-lettered).
// Communities admitted by BridgeTrust are exempt. The gate runs even with
// skipVerification, which every consumer here is built with.
//
// Real Postgres, because the outcomes are rows: the communities row and the
// community_hosting_records row. Each PDS is an httptest server answering
// com.atproto.repo.getRecord; a missing record is the atproto RecordNotFound
// answer (HTTP 400).

const (
	gateCovesHost    = "did:web:coves.social"
	gateOtherHost    = "did:web:other.example"
	gateBridgeHost   = "did:web:tdpl.io"
	gateRecordCID    = "bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi"
	gateMismatchedID = "did:plc:hostingmismatchedcommunity"
)

// hostingTestPDS serves getRecord from an in-memory set of records.
type hostingTestPDS struct {
	srv     *httptest.Server
	mu      sync.Mutex
	records map[string]map[string]interface{}
	// beforeServe, when set, runs after a found record's body is read and
	// before it is written, so a test can change state while the reader
	// holds a copy that is about to go stale.
	beforeServe func(key string)
}

func newHostingTestPDS(t *testing.T) *hostingTestPDS {
	t.Helper()
	p := &hostingTestPDS{records: map[string]map[string]interface{}{}}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/xrpc/com.atproto.repo.getRecord" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"MethodNotImplemented","message":"not served"}`))
			return
		}
		q := r.URL.Query()
		p.mu.Lock()
		key := q.Get("repo") + "/" + q.Get("collection") + "/" + q.Get("rkey")
		body, ok := p.records[key]
		hook := p.beforeServe
		p.mu.Unlock()
		if ok && hook != nil {
			hook(key)
		}
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"RecordNotFound","message":"Could not locate record"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *hostingTestPDS) put(repo, collection, rkey string, value map[string]interface{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.records[repo+"/"+collection+"/"+rkey] = map[string]interface{}{
		"uri":   "at://" + repo + "/" + collection + "/" + rkey,
		"cid":   gateRecordCID,
		"value": value,
	}
}

func (p *hostingTestPDS) remove(repo, collection, rkey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.records, repo+"/"+collection+"/"+rkey)
}

func (p *hostingTestPDS) setBeforeServe(hook func(key string)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.beforeServe = hook
}

func gateHostingValue(communityDID string) map[string]interface{} {
	return map[string]interface{}{
		"$type":     "social.coves.community.hosting",
		"community": communityDID,
		"createdAt": "2026-12-01T00:00:00Z",
	}
}

func gateProfileValue(hostedBy, displayName string) map[string]interface{} {
	return map[string]interface{}{
		"$type":       "social.coves.community.profile",
		"name":        "hosting",
		"displayName": displayName,
		"description": "hosting gate fixture",
		"createdBy":   "did:plc:hostinggatecreator",
		"hostedBy":    hostedBy,
		"visibility":  "public",
		"federation":  map[string]interface{}{"allowExternalDiscovery": true},
		"createdAt":   "2026-12-01T00:00:00Z",
	}
}

func gateProfileEvent(did, operation, rev, hostedBy, displayName string) *JetstreamEvent {
	return &JetstreamEvent{
		Did:    did,
		TimeUS: time.Now().UnixMicro(),
		Kind:   "commit",
		Commit: &CommitEvent{
			Rev:        rev,
			Operation:  operation,
			Collection: "social.coves.community.profile",
			RKey:       "self",
			CID:        gateRecordCID,
			Record:     gateProfileValue(hostedBy, displayName),
		},
	}
}

type hostingGateFixture struct {
	db        *sql.DB
	repo      communities.Repository
	coves     *hostingTestPDS
	other     *hostingTestPDS
	community *hostingTestPDS
	resolver  *mockIdentityResolverForUser
}

func newHostingGateFixture(t *testing.T) *hostingGateFixture {
	t.Helper()
	db := testkit.DB(t)
	f := &hostingGateFixture{
		db:        db,
		repo:      postgres.NewCommunityRepository(db, credentialciphertest.Fixed()),
		coves:     newHostingTestPDS(t),
		other:     newHostingTestPDS(t),
		community: newHostingTestPDS(t),
	}
	f.resolver = &mockIdentityResolverForUser{identities: map[string]*identity.Identity{
		gateCovesHost:  {DID: gateCovesHost, Handle: "coves.social", PDSURL: f.coves.srv.URL},
		gateOtherHost:  {DID: gateOtherHost, Handle: "other.example", PDSURL: f.other.srv.URL},
		gateBridgeHost: {DID: gateBridgeHost, Handle: "tdpl.io", PDSURL: f.coves.srv.URL},
	}}
	return f
}

func (f *hostingGateFixture) consumer(opts ...CommunityConsumerOption) *CommunityEventConsumer {
	base := []CommunityConsumerOption{
		WithCommunityHostingRecords(postgres.NewCommunityHostingRecordRepository(f.db)),
		WithPrivateHostsAllowed(),
	}
	return NewCommunityEventConsumer(f.repo, gateCovesHost, true, f.resolver, append(base, opts...)...)
}

// newCommunity registers a fresh community DID with the resolver.
func (f *hostingGateFixture) newCommunity(t *testing.T, handlePrefix, handleDomain, pdsURL string) (string, string) {
	t.Helper()
	id := testkit.UniqueID(t)
	did := fixtures.DID(id)
	handle := handlePrefix + id + "." + handleDomain
	f.resolver.identities[did] = &identity.Identity{DID: did, Handle: handle, PDSURL: pdsURL}
	return did, handle
}

func (f *hostingGateFixture) communityIndexed(t *testing.T, did string) bool {
	t.Helper()
	var n int
	if err := f.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM communities WHERE did = $1`, did).Scan(&n); err != nil {
		t.Fatalf("query communities: %v", err)
	}
	return n > 0
}

// hostingRow reports whether (host, community) is in community_hosting_records.
func (f *hostingGateFixture) hostingRow(t *testing.T, hostDID, communityDID string) (bool, error) {
	t.Helper()
	var n int
	err := f.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM community_hosting_records WHERE host_did = $1 AND community_did = $2`,
		hostDID, communityDID).Scan(&n)
	return n > 0, err
}

func (f *hostingGateFixture) seedHostingRow(t *testing.T, hostDID, communityDID string) {
	t.Helper()
	if _, err := f.db.ExecContext(context.Background(),
		`INSERT INTO community_hosting_records (host_did, community_did, record_uri, record_cid)
		 VALUES ($1, $2, $3, $4)`,
		hostDID, communityDID,
		"at://"+hostDID+"/social.coves.community.hosting/"+communityDID, gateRecordCID); err != nil {
		t.Fatalf("seed hosting row (%s, %s): %v", hostDID, communityDID, err)
	}
}

func (f *hostingGateFixture) assertHostingRows(t *testing.T, communityDID string, present, absent []string) {
	t.Helper()
	for _, host := range present {
		ok, err := f.hostingRow(t, host, communityDID)
		if err != nil {
			t.Errorf("query community_hosting_records: %v", err)
			continue
		}
		if !ok {
			t.Errorf("expected hosting row (%s, %s) but it is absent", host, communityDID)
		}
	}
	for _, host := range absent {
		ok, err := f.hostingRow(t, host, communityDID)
		if err != nil {
			t.Errorf("query community_hosting_records: %v", err)
			continue
		}
		if ok {
			t.Errorf("expected no hosting row (%s, %s) but one was stored", host, communityDID)
		}
	}
}

// B5: the creation gate on a profile create (and the update path's NotFound
// fallthrough into create).
func TestCommunityHostingGate_ProfileCreation(t *testing.T) {
	f := newHostingGateFixture(t)
	consumer := f.consumer()

	tests := []struct {
		name         string
		operation    string
		hostedBy     string
		handleDomain string
		seedHost     string // hosting row already in the table, if any
		covesServes  string // "", "match" or "mismatch": the coves.social PDS's hosting record
		otherServes  bool   // the other.example PDS serves a matching hosting record
		wantIndexed  bool
		wantRows     []string
		wantNoRows   []string
	}{
		{
			name: "no hosting record anywhere is not indexed", operation: "create",
			hostedBy: gateCovesHost, handleDomain: "coves.social",
			wantIndexed: false, wantNoRows: []string{gateCovesHost},
		},
		{
			name: "record on the host PDS is indexed and stored", operation: "create",
			hostedBy: gateCovesHost, handleDomain: "coves.social", covesServes: "match",
			wantIndexed: true, wantRows: []string{gateCovesHost},
		},
		{
			name: "row already in the table is indexed without the PDS", operation: "create",
			hostedBy: gateCovesHost, handleDomain: "coves.social", seedHost: gateCovesHost,
			wantIndexed: true, wantRows: []string{gateCovesHost},
		},
		{
			name: "update for an unindexed community is gated too", operation: "update",
			hostedBy: gateCovesHost, handleDomain: "coves.social",
			wantIndexed: false, wantNoRows: []string{gateCovesHost},
		},
		{
			name: "a row for another host does not admit", operation: "create",
			hostedBy: gateCovesHost, handleDomain: "coves.social", seedHost: gateOtherHost,
			wantIndexed: false, wantRows: []string{gateOtherHost}, wantNoRows: []string{gateCovesHost},
		},
		{
			name: "profile naming another host is checked against that host", operation: "create",
			hostedBy: gateOtherHost, handleDomain: "other.example", otherServes: true,
			wantIndexed: true, wantRows: []string{gateOtherHost}, wantNoRows: []string{gateCovesHost},
		},
		{
			name: "host record naming a different community does not admit", operation: "create",
			hostedBy: gateCovesHost, handleDomain: "coves.social", covesServes: "mismatch",
			wantIndexed: false, wantNoRows: []string{gateCovesHost},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			did, _ := f.newCommunity(t, "c-g", tc.handleDomain, f.community.srv.URL)
			if tc.seedHost != "" {
				f.seedHostingRow(t, tc.seedHost, did)
			}
			switch tc.covesServes {
			case "match":
				f.coves.put(gateCovesHost, "social.coves.community.hosting", did, gateHostingValue(did))
			case "mismatch":
				f.coves.put(gateCovesHost, "social.coves.community.hosting", did, gateHostingValue(gateMismatchedID))
			}
			if tc.otherServes {
				f.other.put(gateOtherHost, "social.coves.community.hosting", did, gateHostingValue(did))
			}

			err := consumer.HandleEvent(context.Background(),
				gateProfileEvent(did, tc.operation, "", tc.hostedBy, "Gate fixture"))
			if err != nil {
				t.Fatalf("HandleEvent: expected nil, got %v", err)
			}

			indexed := f.communityIndexed(t, did)
			if tc.wantIndexed && !indexed {
				t.Errorf("expected community %s indexed but it was not", did)
			}
			if !tc.wantIndexed && indexed {
				t.Errorf("expected no community but it was indexed (%s)", did)
			}
			f.assertHostingRows(t, did, tc.wantRows, tc.wantNoRows)
		})
	}
}

// B6: a hosting record arriving after its community's profile was refused
// indexes the community from the profile its PDS currently serves.
func TestCommunityHostingGate_HostingRecordArrivalIndexesCommunity(t *testing.T) {
	f := newHostingGateFixture(t)
	consumer := f.consumer(WithCommunityRevGate(NewRevGate(f.db)))

	tests := []struct {
		name             string
		pdsServesProfile bool
		wantIndexed      bool
	}{
		{name: "profile on the community PDS is indexed", pdsServesProfile: true, wantIndexed: true},
		{name: "no profile on the community PDS indexes nothing", pdsServesProfile: false, wantIndexed: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			did, _ := f.newCommunity(t, "c-a", "coves.social", f.community.srv.URL)
			if tc.pdsServesProfile {
				f.community.put(did, "social.coves.community.profile", "self", gateProfileValue(gateCovesHost, "PDS copy"))
			}

			if err := consumer.HandleEvent(ctx,
				gateProfileEvent(did, "create", "3lgateprof0001", gateCovesHost, "Firehose copy")); err != nil {
				t.Fatalf("profile HandleEvent: expected nil, got %v", err)
			}
			if f.communityIndexed(t, did) {
				t.Errorf("expected no community but it was indexed before its hosting record arrived (%s)", did)
			}

			hostingEvent := &JetstreamEvent{
				Did:    gateCovesHost,
				TimeUS: time.Now().UnixMicro(),
				Kind:   "commit",
				Commit: &CommitEvent{
					Rev:        "3lgatehost0001",
					Operation:  "create",
					Collection: "social.coves.community.hosting",
					RKey:       did,
					CID:        gateRecordCID,
					Record:     gateHostingValue(did),
				},
			}
			if err := consumer.HandleEvent(ctx, hostingEvent); err != nil {
				t.Fatalf("hosting HandleEvent: expected nil, got %v", err)
			}

			f.assertHostingRows(t, did, []string{gateCovesHost}, nil)
			community, getErr := f.repo.GetByDID(ctx, did)
			if !tc.wantIndexed {
				if getErr == nil {
					t.Errorf("expected no community but it was indexed (%s)", did)
				}
				return
			}
			if getErr != nil {
				t.Fatalf("expected community %s indexed after its hosting record arrived: %v", did, getErr)
			}
			if community.DisplayName != "PDS copy" {
				t.Errorf("expected the profile read from the community PDS (displayName %q), got %q",
					"PDS copy", community.DisplayName)
			}
		})
	}
}

// A hosting record's arrival does only bounded work for its own host: a repo
// that is not a did:web is not stored while verification is on, a profile
// naming another host is left to that host's own record, and a profile the
// create path refuses permanently does not fail the hosting record.
func TestCommunityHostingGate_ArrivalLimits(t *testing.T) {
	f := newHostingGateFixture(t)
	plcHost := fixtures.DID(testkit.UniqueID(t))
	f.resolver.identities[plcHost] = &identity.Identity{DID: plcHost, Handle: "plchost.coves.social", PDSURL: f.coves.srv.URL}

	tests := []struct {
		name        string
		hostRepo    string
		verify      bool // the consumer runs with did:web verification on
		profileHost string
		otherServes bool // other.example's PDS serves a hosting record for the community
		invalidName bool // the profile's name is not a string: a permanent refusal
		wantRows    []string
		wantNoRows  []string
	}{
		{
			name:     "a profile naming another host is not indexed from this host's record",
			hostRepo: gateCovesHost, profileHost: gateOtherHost, otherServes: true,
			wantRows: []string{gateCovesHost}, wantNoRows: []string{gateOtherHost},
		},
		{
			name:     "a permanently refused profile does not fail the hosting record",
			hostRepo: gateCovesHost, profileHost: gateCovesHost, invalidName: true,
			wantRows: []string{gateCovesHost},
		},
		{
			name:     "a did:plc repo's record is not stored when verification is on",
			hostRepo: plcHost, verify: true, profileHost: plcHost,
			wantNoRows: []string{plcHost},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			did, _ := f.newCommunity(t, "c-l", "coves.social", f.community.srv.URL)
			profile := gateProfileValue(tc.profileHost, "PDS copy")
			if tc.invalidName {
				profile["name"] = 12345
			}
			f.community.put(did, "social.coves.community.profile", "self", profile)
			if tc.otherServes {
				f.other.put(gateOtherHost, "social.coves.community.hosting", did, gateHostingValue(did))
			}

			consumer := NewCommunityEventConsumer(f.repo, gateCovesHost, !tc.verify, f.resolver,
				WithCommunityHostingRecords(postgres.NewCommunityHostingRecordRepository(f.db)),
				WithPrivateHostsAllowed(),
				WithCommunityRevGate(NewRevGate(f.db)))
			err := consumer.HandleEvent(ctx, &JetstreamEvent{
				Did:    tc.hostRepo,
				TimeUS: time.Now().UnixMicro(),
				Kind:   "commit",
				Commit: &CommitEvent{
					Rev:        "3lgatelimit0001",
					Operation:  "create",
					Collection: "social.coves.community.hosting",
					RKey:       did,
					CID:        gateRecordCID,
					Record:     gateHostingValue(did),
				},
			})
			if err != nil {
				t.Fatalf("hosting HandleEvent: expected nil, got %v", err)
			}
			if f.communityIndexed(t, did) {
				t.Errorf("expected no community but it was indexed (%s)", did)
			}
			f.assertHostingRows(t, did, tc.wantRows, tc.wantNoRows)
		})
	}
}

// B7: a community BridgeTrust admits needs no hosting record; a trusted PDS
// with an off-domain handle is not admitted by BridgeTrust and is gated.
func TestCommunityHostingGate_BridgeTrustExemption(t *testing.T) {
	f := newHostingGateFixture(t)
	consumer := f.consumer(WithCommunityBridgeTrust(trustingBridge()))

	tests := []struct {
		name         string
		hostedBy     string
		handleDomain string
		wantIndexed  bool
	}{
		{
			name:     "trusted bridge community is indexed without a hosting record",
			hostedBy: gateBridgeHost, handleDomain: "lemmy-world.tdpl.io", wantIndexed: true,
		},
		{
			name:     "trusted PDS with an off-domain handle is gated",
			hostedBy: gateCovesHost, handleDomain: "coves.social", wantIndexed: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			did, _ := f.newCommunity(t, "c-b", tc.handleDomain, trustedBridgePDS)

			if err := consumer.HandleEvent(context.Background(),
				gateProfileEvent(did, "create", "", tc.hostedBy, "Bridge fixture")); err != nil {
				t.Fatalf("HandleEvent: expected nil, got %v", err)
			}

			indexed := f.communityIndexed(t, did)
			if tc.wantIndexed && !indexed {
				t.Errorf("expected community %s indexed but it was not", did)
			}
			if !tc.wantIndexed && indexed {
				t.Errorf("expected no community but it was indexed (%s)", did)
			}
		})
	}
}
