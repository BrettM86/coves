package jetstream

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/communities"
)

// The creation gate's read of the hosting record from the host's PDS. A read
// that fails for any reason other than RecordNotFound is ErrUnresolvedReference:
// the event is dead-lettered with the unresolved-reference redrive budget, and
// nothing is indexed. Only a missing record is acknowledged without a dead
// letter. The read goes through the consumer's SSRF guard, so a host PDS on a
// private address is never read.

const (
	readGateHost      = "did:web:coves.social"
	readGateCommunity = "did:plc:hostinggatereadfailure"
)

// memoryHostingRecords is an in-memory communities.HostingRecordRepository.
type memoryHostingRecords struct {
	mu   sync.Mutex
	rows map[[2]string]communities.HostingRecord
}

func newMemoryHostingRecords() *memoryHostingRecords {
	return &memoryHostingRecords{rows: map[[2]string]communities.HostingRecord{}}
}

func (m *memoryHostingRecords) UpsertHostingRecord(_ context.Context, record communities.HostingRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[[2]string{record.HostDID, record.CommunityDID}] = record
	return nil
}

func (m *memoryHostingRecords) DeleteHostingRecord(_ context.Context, hostDID, communityDID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, [2]string{hostDID, communityDID})
	return nil
}

func (m *memoryHostingRecords) HostingRecordExists(_ context.Context, hostDID, communityDID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.rows[[2]string{hostDID, communityDID}]
	return ok, nil
}

// MarkCommunityUnhosted and ClearCommunityUnhosted keep no unhosted mark: the
// tests using this store do not read one.
func (m *memoryHostingRecords) MarkCommunityUnhosted(context.Context, string, string, func(handle, pdsURL string) bool) error {
	return nil
}

func (m *memoryHostingRecords) ClearCommunityUnhosted(context.Context, string, string) error {
	return nil
}

func TestCommunityHostingGate_HostReadFailures(t *testing.T) {
	refused := httptest.NewServer(http.NotFoundHandler())
	refusedURL := refused.URL
	refused.Close()

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"InternalServerError","message":"Internal Server Error"}`))
	}))
	t.Cleanup(failing.Close)

	serving := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/xrpc/com.atproto.repo.getRecord" || q.Get("repo") != readGateHost ||
			q.Get("collection") != "social.coves.community.hosting" || q.Get("rkey") != readGateCommunity {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"RecordNotFound","message":"Could not locate record"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"uri": "at://did:web:coves.social/social.coves.community.hosting/did:plc:hostinggatereadfailure",
			"cid": "bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi",
			"value": map[string]interface{}{
				"$type":     "social.coves.community.hosting",
				"community": "did:plc:hostinggatereadfailure",
				"createdAt": "2026-12-01T00:00:00Z",
			},
		})
	}))
	t.Cleanup(serving.Close)

	tests := []struct {
		name         string
		hostPDS      string
		privateHosts bool
	}{
		{name: "connection refused is an unresolved reference", hostPDS: refusedURL, privateHosts: true},
		{name: "HTTP 500 is an unresolved reference", hostPDS: failing.URL, privateHosts: true},
		{name: "a loopback host PDS is not read without the private-hosts hatch", hostPDS: serving.URL},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newOriginRepo()
			resolver := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{
				readGateHost:      {DID: readGateHost, Handle: "coves.social", PDSURL: tc.hostPDS},
				readGateCommunity: {DID: readGateCommunity, Handle: "c-readgate.coves.social", PDSURL: "https://pds.coves.social"},
			}}
			opts := []CommunityConsumerOption{WithCommunityHostingRecords(newMemoryHostingRecords())}
			if tc.privateHosts {
				opts = append(opts, WithPrivateHostsAllowed())
			}
			consumer := NewCommunityEventConsumer(repo, readGateHost, true, resolver, opts...)

			err := consumer.HandleEvent(context.Background(), &JetstreamEvent{
				Did:    readGateCommunity,
				TimeUS: time.Now().UnixMicro(),
				Kind:   "commit",
				Commit: &CommitEvent{
					Rev:        "3lreadgate0001",
					Operation:  "create",
					Collection: "social.coves.community.profile",
					RKey:       "self",
					CID:        "bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi",
					Record: map[string]interface{}{
						"$type":       "social.coves.community.profile",
						"name":        "readgate",
						"displayName": "Read gate",
						"createdBy":   "did:plc:hostinggatecreator",
						"hostedBy":    readGateHost,
						"visibility":  "public",
						"createdAt":   "2026-12-01T00:00:00Z",
					},
				},
			})

			if !errors.Is(err, ErrUnresolvedReference) {
				t.Errorf("HandleEvent: expected ErrUnresolvedReference, got %v", err)
			}
			if errors.Is(err, ErrPermanentEvent) {
				t.Errorf("HandleEvent: expected a redrivable error, got a permanent one: %v", err)
			}
			if _, ok := repo.byDID[readGateCommunity]; ok {
				t.Errorf("expected no community but %s was indexed", readGateCommunity)
			}
		})
	}
}

// countingHostPDS serves a hosting record naming whatever community it is
// asked about, and counts the reads.
func countingHostPDS(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	var mu sync.Mutex
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reads++
		mu.Unlock()
		rkey := r.URL.Query().Get("rkey")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"uri": "at://" + readGateHost + "/social.coves.community.hosting/" + rkey,
			"cid": "bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi",
			"value": map[string]interface{}{
				"$type":     "social.coves.community.hosting",
				"community": rkey,
				"createdAt": "2026-12-01T00:00:00Z",
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &reads
}

// A profile with no hostedBy, or from a community whose DID is not a did:plc,
// is refused by the gate without reading any host's PDS.
func TestCommunityHostingGate_RefusesWithoutReadingTheHost(t *testing.T) {
	tests := []struct {
		name         string
		communityDID string
		hostedBy     string
	}{
		{name: "an empty hostedBy is not indexed", communityDID: "did:plc:hostinggatenohost", hostedBy: ""},
		{name: "a did:web community is not indexed", communityDID: "did:web:c-web.coves.social", hostedBy: readGateHost},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hostPDS, reads := countingHostPDS(t)
			repo := newOriginRepo()
			store := newMemoryHostingRecords()
			resolver := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{
				readGateHost:    {DID: readGateHost, Handle: "coves.social", PDSURL: hostPDS.URL},
				"":              {DID: readGateHost, Handle: "coves.social", PDSURL: hostPDS.URL},
				tc.communityDID: {DID: tc.communityDID, Handle: "c-web.coves.social", PDSURL: "https://pds.coves.social"},
			}}
			consumer := NewCommunityEventConsumer(repo, readGateHost, true, resolver,
				WithCommunityHostingRecords(store), WithPrivateHostsAllowed())

			err := consumer.HandleEvent(context.Background(), &JetstreamEvent{
				Did:    tc.communityDID,
				TimeUS: time.Now().UnixMicro(),
				Kind:   "commit",
				Commit: &CommitEvent{
					Rev:        "3lrefusegate0001",
					Operation:  "create",
					Collection: "social.coves.community.profile",
					RKey:       "self",
					CID:        "bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi",
					Record: map[string]interface{}{
						"$type":       "social.coves.community.profile",
						"name":        "refused",
						"displayName": "Refused",
						"createdBy":   "did:plc:hostinggatecreator",
						"hostedBy":    tc.hostedBy,
						"visibility":  "public",
						"createdAt":   "2026-12-01T00:00:00Z",
					},
				},
			})
			if err != nil {
				t.Errorf("HandleEvent: expected nil, got %v", err)
			}
			if _, ok := repo.byDID[tc.communityDID]; ok {
				t.Errorf("expected no community but %s was indexed", tc.communityDID)
			}
			if *reads != 0 {
				t.Errorf("expected no read of the host PDS, got %d", *reads)
			}
			if len(store.rows) != 0 {
				t.Errorf("expected no hosting rows, got %v", store.rows)
			}
		})
	}
}

// failingCreateRepo is an originRepo whose Create fails with a plain error,
// the shape of a database outage.
type failingCreateRepo struct{ *originRepo }

func (failingCreateRepo) Create(context.Context, *communities.Community, ...communities.CreateOption) (*communities.Community, error) {
	return nil, errors.New("database unavailable")
}

// A hosting record's arrival indexes its community from the profile on the
// community's PDS. A failure to read that profile, or to create the community,
// is ErrUnresolvedReference: the hosting record itself was valid, so the event
// gets the unresolved-reference redrive budget rather than in-line retries or a
// permanent dead letter.
func TestCommunityHostingArrival_FailuresAreUnresolved(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"InternalServerError","message":"Internal Server Error"}`))
	}))
	t.Cleanup(failing.Close)

	profile := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"uri": "at://" + readGateCommunity + "/social.coves.community.profile/self",
			"cid": "bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi",
			"value": map[string]interface{}{
				"$type":       "social.coves.community.profile",
				"name":        "arrival",
				"displayName": "Arrival",
				"createdBy":   "did:plc:hostinggatecreator",
				"hostedBy":    readGateHost,
				"visibility":  "public",
				"createdAt":   "2026-12-01T00:00:00Z",
			},
		})
	}))
	t.Cleanup(profile.Close)

	tests := []struct {
		name           string
		communityPDS   string
		failCreate     bool
		failLookup     bool // the existing-community lookup fails: a database error, retried in line
		wantUnresolved bool
	}{
		{name: "the community PDS answering 500 is an unresolved reference", communityPDS: failing.URL, wantUnresolved: true},
		{name: "a failed create is an unresolved reference", communityPDS: profile.URL, failCreate: true, wantUnresolved: true},
		{name: "a failed community lookup is an error", communityPDS: profile.URL, failLookup: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := newOriginRepo()
			if tc.failLookup {
				base.getByDIDErr = errors.New("database unavailable")
			}
			var repo communities.Repository = base
			if tc.failCreate {
				repo = failingCreateRepo{base}
			}
			resolver := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{
				readGateHost:      {DID: readGateHost, Handle: "coves.social", PDSURL: "https://coves.social"},
				readGateCommunity: {DID: readGateCommunity, Handle: "c-arrival.coves.social", PDSURL: tc.communityPDS},
			}}
			consumer := NewCommunityEventConsumer(repo, readGateHost, true, resolver,
				WithCommunityHostingRecords(newMemoryHostingRecords()), WithPrivateHostsAllowed())

			err := consumer.HandleEvent(context.Background(), &JetstreamEvent{
				Did:    readGateHost,
				TimeUS: time.Now().UnixMicro(),
				Kind:   "commit",
				Commit: &CommitEvent{
					Rev:        "3larrivalfail0001",
					Operation:  "create",
					Collection: "social.coves.community.hosting",
					RKey:       readGateCommunity,
					CID:        "bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi",
					Record: map[string]interface{}{
						"$type":     "social.coves.community.hosting",
						"community": readGateCommunity,
						"createdAt": "2026-12-01T00:00:00Z",
					},
				},
			})
			if err == nil {
				t.Errorf("HandleEvent: expected an error, got nil")
			}
			if tc.wantUnresolved && !errors.Is(err, ErrUnresolvedReference) {
				t.Errorf("HandleEvent: expected ErrUnresolvedReference, got %v", err)
			}
			if errors.Is(err, ErrPermanentEvent) {
				t.Errorf("HandleEvent: expected a redrivable error, got a permanent one: %v", err)
			}
			if _, ok := base.byDID[readGateCommunity]; ok {
				t.Errorf("expected no community but %s was indexed", readGateCommunity)
			}
		})
	}
}
