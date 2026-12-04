package users

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"sync"
	"testing"
	"time"

	"Coves/internal/atproto/pds"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	createRecordPath = "/xrpc/com.atproto.repo.createRecord"
	getRecordPath    = "/xrpc/com.atproto.repo.getRecord"
	deleteRecordPath = "/xrpc/com.atproto.repo.deleteRecord"
	putRecordPath    = "/xrpc/com.atproto.repo.putRecord"
	applyWritesPath  = "/xrpc/com.atproto.repo.applyWrites"

	profileRecordDID       = "did:plc:profilerec4k"
	profileRecordSessionID = "session-profile-1"
	profileRecordToken     = "profile-access-token-2mz"

	// profileLogSentinel rides in PDS error bodies and factory errors; it must
	// never reach a log line.
	profileLogSentinel = "sentinel-secret-7f3a"
)

// profileRecordCreatedAt is 2025-03-04T12:06:07Z expressed in a -07:00 zone.
var profileRecordCreatedAt = time.Date(2025, 3, 4, 5, 6, 7, 0, time.FixedZone("x", -7*3600))

// profilePDSAnswer is one canned PDS answer. A zero status is answered 500.
type profilePDSAnswer struct {
	status int
	body   string
}

func xrpcErrorAnswer(status int, name, message string) profilePDSAnswer {
	return profilePDSAnswer{status: status, body: fmt.Sprintf(`{"error":%q,"message":%q}`, name, message)}
}

func createdProfileAnswer(did string) profilePDSAnswer {
	return profilePDSAnswer{status: http.StatusOK, body: fmt.Sprintf(
		`{"uri":"at://%s/social.coves.actor.profile/self","cid":"bafyreicreatedprofile"}`, did)}
}

func storedProfileAnswer(did, cid, valueJSON string) profilePDSAnswer {
	return profilePDSAnswer{status: http.StatusOK, body: fmt.Sprintf(
		`{"uri":"at://%s/social.coves.actor.profile/self","cid":%q,"value":%s}`, did, cid, valueJSON)}
}

// profilePDSBehavior is how the fake PDS answers one repo.
type profilePDSBehavior struct {
	create profilePDSAnswer
	get    profilePDSAnswer
	delete profilePDSAnswer
}

// profilePDSRequest is one request the fake PDS received.
type profilePDSRequest struct {
	Path          string
	Authorization string
	Query         url.Values
	Body          map[string]any
}

// fakeProfilePDS answers createRecord, getRecord and (when allowDelete is
// set) deleteRecord per repo, records every request, and fails the test on
// putRecord, applyWrites, or a deleteRecord it does not allow.
type fakeProfilePDS struct {
	t           *testing.T
	mu          sync.Mutex
	behaviors   map[string]profilePDSBehavior
	allowDelete bool
	requests    []profilePDSRequest
	server      *httptest.Server
}

func startFakeProfilePDS(t *testing.T, allowDelete bool, behaviors map[string]profilePDSBehavior) *fakeProfilePDS {
	t.Helper()
	p := &fakeProfilePDS{t: t, behaviors: behaviors, allowDelete: allowDelete}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		repo := r.URL.Query().Get("repo")
		if repoInBody, ok := body["repo"].(string); ok {
			repo = repoInBody
		}

		p.mu.Lock()
		p.requests = append(p.requests, profilePDSRequest{
			Path:          r.URL.Path,
			Authorization: r.Header.Get("Authorization"),
			Query:         r.URL.Query(),
			Body:          body,
		})
		behavior := p.behaviors[repo]
		p.mu.Unlock()

		var answer profilePDSAnswer
		switch r.URL.Path {
		case createRecordPath:
			answer = behavior.create
		case getRecordPath:
			answer = behavior.get
		case deleteRecordPath:
			if !p.allowDelete {
				p.t.Errorf("the profile record writer must never call deleteRecord (repo %s)", repo)
			}
			answer = behavior.delete
		case putRecordPath, applyWritesPath:
			p.t.Errorf("the profile record code must never call %s (repo %s)", r.URL.Path, repo)
		default:
			p.t.Errorf("unexpected PDS request %s", r.URL.Path)
		}
		if answer.status == 0 {
			answer = xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "no answer configured")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(answer.status)
		_, _ = w.Write([]byte(answer.body))
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *fakeProfilePDS) requestsTo(path string) []profilePDSRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []profilePDSRequest
	for _, r := range p.requests {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func (p *fakeProfilePDS) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// createdAtsByRepo maps each repo to the createdAt of its createRecord bodies.
func (p *fakeProfilePDS) createdAtsByRepo() map[string]string {
	out := map[string]string{}
	for _, r := range p.requestsTo(createRecordPath) {
		record, _ := r.Body["record"].(map[string]any)
		createdAt, _ := record["createdAt"].(string)
		repo, _ := r.Body["repo"].(string)
		out[repo] = createdAt
	}
	return out
}

// newProfileSessionClient builds the real pds client against the fake.
func newProfileSessionClient(t *testing.T, p *fakeProfilePDS, did string) CovesProfileRecordSessionClient {
	t.Helper()
	client, err := pds.NewFromAccessToken(p.server.URL, did, profileRecordToken, pds.WithPrivateHostsAllowed())
	require.NoError(t, err)
	sessionClient, ok := client.(CovesProfileRecordSessionClient)
	require.True(t, ok, "the pds client must provide the guarded delete")
	return sessionClient
}

// profileClientCall is one call to the fake session client factory.
type profileClientCall struct {
	DID       string
	SessionID string
}

// fakeProfileClientFactory builds real pds clients against the fake PDS and
// records each call; errs makes the factory fail for a DID.
type fakeProfileClientFactory struct {
	t     *testing.T
	pds   *fakeProfilePDS
	errs  map[string]error
	mu    sync.Mutex
	calls []profileClientCall
}

func (f *fakeProfileClientFactory) build(_ context.Context, did, sessionID string) (CovesProfileRecordSessionClient, error) {
	f.mu.Lock()
	f.calls = append(f.calls, profileClientCall{DID: did, SessionID: sessionID})
	err := f.errs[did]
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return newProfileSessionClient(f.t, f.pds, did), nil
}

func (f *fakeProfileClientFactory) recordedCalls() []profileClientCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]profileClientCall(nil), f.calls...)
}

// profileRecordMark is one MarkCovesProfileRecordSeen call.
type profileRecordMark struct {
	DID string
	At  time.Time
}

// fakeProfileRecordRepo serves candidates from a DID-ordered list and records
// marks.
type fakeProfileRecordRepo struct {
	mu         sync.Mutex
	candidates []CovesProfileRecordCandidate
	getErr     error
	listErr    error
	listCalls  int
	marks      []profileRecordMark
	clearErr   error
	clears     []string
}

func newFakeProfileRecordRepo(candidates ...CovesProfileRecordCandidate) *fakeProfileRecordRepo {
	sorted := append([]CovesProfileRecordCandidate(nil), candidates...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].DID < sorted[j].DID })
	return &fakeProfileRecordRepo{candidates: sorted}
}

func (r *fakeProfileRecordRepo) GetCovesProfileRecordCandidate(_ context.Context, did string) (*CovesProfileRecordCandidate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.getErr != nil {
		return nil, r.getErr
	}
	for _, c := range r.candidates {
		if c.DID == did {
			found := c
			found.SessionID = ""
			return &found, nil
		}
	}
	return nil, ErrUserNotFound
}

func (r *fakeProfileRecordRepo) ListCovesProfileRecordCandidates(_ context.Context, afterDID string, limit int) ([]CovesProfileRecordCandidate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listCalls++
	if r.listErr != nil {
		return nil, r.listErr
	}
	if limit <= 0 {
		return nil, fmt.Errorf("limit must be positive, got %d", limit)
	}
	if r.listCalls > 20 {
		return nil, errors.New("listed more pages than the fixture holds; pagination is not advancing")
	}
	var page []CovesProfileRecordCandidate
	for _, c := range r.candidates {
		if c.DID > afterDID && len(page) < limit {
			page = append(page, c)
		}
	}
	return page, nil
}

func (r *fakeProfileRecordRepo) MarkCovesProfileRecordSeen(_ context.Context, did string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.marks = append(r.marks, profileRecordMark{DID: did, At: at})
	return nil
}

func (r *fakeProfileRecordRepo) ClearCovesProfileRecordSeen(_ context.Context, did string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clears = append(r.clears, did)
	return r.clearErr
}

func (r *fakeProfileRecordRepo) clearedDIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.clears...)
}

func (r *fakeProfileRecordRepo) markedDIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, m := range r.marks {
		out = append(out, m.DID)
	}
	return out
}

var _ CovesProfileRecordRepository = (*fakeProfileRecordRepo)(nil)

// B1: the writer sends one createRecord for social.coves.actor.profile/self
// whose record holds exactly $type and createdAt, createdAt in UTC RFC 3339.
func TestWriteCovesProfileRecord_BodyIsTypeAndCreatedAtOnly(t *testing.T) {
	p := startFakeProfilePDS(t, false, map[string]profilePDSBehavior{
		profileRecordDID: {create: createdProfileAnswer(profileRecordDID)},
	})
	client := newProfileSessionClient(t, p, profileRecordDID)

	outcome, err := WriteCovesProfileRecord(context.Background(), client, profileRecordDID, profileRecordCreatedAt)

	require.NoError(t, err)
	assert.Equal(t, CovesProfileRecordWritten, outcome)
	creates := p.requestsTo(createRecordPath)
	require.Len(t, creates, 1)
	assert.Equal(t, profileRecordDID, creates[0].Body["repo"])
	assert.Equal(t, "social.coves.actor.profile", creates[0].Body["collection"])
	assert.Equal(t, "self", creates[0].Body["rkey"])
	assert.Equal(t, map[string]any{
		"$type":     "social.coves.actor.profile",
		"createdAt": "2025-03-04T12:06:07Z",
	}, creates[0].Body["record"])
}

// B2: create-only outcomes. A swap or conflict answer means the record exists
// without a read; any other create error is settled by reading self. Failures
// are logged with the DID and never with the PDS's error text.
func TestWriteCovesProfileRecord_Outcomes(t *testing.T) {
	bareRecord := `{"$type":"social.coves.actor.profile","createdAt":"2024-05-06T07:08:09Z"}`
	cases := []struct {
		name           string
		behavior       profilePDSBehavior
		want           CovesProfileRecordOutcome
		wantErr        bool
		wantFailureLog bool
	}{
		{
			name:     "create answers 200",
			behavior: profilePDSBehavior{create: createdProfileAnswer(profileRecordDID)},
			want:     CovesProfileRecordWritten,
		},
		{
			name: "create answers 400 InvalidSwap and the read fails",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusBadRequest, "InvalidSwap", "Record already exists"),
				get:    xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "read down"),
			},
			want: CovesProfileRecordAlreadyExisted,
		},
		{
			name: "create answers 409 InvalidSwap and the read fails",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusConflict, "InvalidSwap", "Record already exists"),
				get:    xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "read down"),
			},
			want: CovesProfileRecordAlreadyExisted,
		},
		{
			name: "create answers 409 Conflict and the read fails",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusConflict, "Conflict", "Record already exists "+profileLogSentinel),
				get:    xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "read down "+profileLogSentinel),
			},
			want:           CovesProfileRecordFailed,
			wantErr:        true,
			wantFailureLog: true,
		},
		{
			name: "create answers 409 Conflict and the record is there",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusConflict, "Conflict", "Record already exists"),
				get:    storedProfileAnswer(profileRecordDID, "bafyreiexistingprofile", bareRecord),
			},
			want: CovesProfileRecordAlreadyExisted,
		},
		{
			name: "create answers 500 and the read answers 200 with an empty object",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "write failed "+profileLogSentinel),
				get:    profilePDSAnswer{status: http.StatusOK, body: `{}`},
			},
			want:           CovesProfileRecordFailed,
			wantErr:        true,
			wantFailureLog: true,
		},
		{
			name: "create answers 500 and the read answers 200 null",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "write failed "+profileLogSentinel),
				get:    profilePDSAnswer{status: http.StatusOK, body: `null`},
			},
			want:           CovesProfileRecordFailed,
			wantErr:        true,
			wantFailureLog: true,
		},
		{
			name: "create answers 500 and the read answers 200 with a CID but no value",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "write failed "+profileLogSentinel),
				get: profilePDSAnswer{status: http.StatusOK, body: fmt.Sprintf(
					`{"uri":"at://%s/social.coves.actor.profile/self","cid":"bafyreiexistingprofile"}`, profileRecordDID)},
			},
			want:           CovesProfileRecordFailed,
			wantErr:        true,
			wantFailureLog: true,
		},
		{
			name: "create answers 400 InvalidRequest and the record is there",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusBadRequest, "InvalidRequest", "Record already exists"),
				get:    storedProfileAnswer(profileRecordDID, "bafyreiexistingprofile", bareRecord),
			},
			want: CovesProfileRecordAlreadyExisted,
		},
		{
			name: "create answers 500 and the record is there",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "commit lost"),
				get:    storedProfileAnswer(profileRecordDID, "bafyreiexistingprofile", bareRecord),
			},
			want: CovesProfileRecordAlreadyExisted,
		},
		{
			name: "create answers 500 and the record is absent",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "write failed "+profileLogSentinel),
				get:    xrpcErrorAnswer(http.StatusNotFound, "RecordNotFound", "Could not locate record "+profileLogSentinel),
			},
			want:           CovesProfileRecordFailed,
			wantErr:        true,
			wantFailureLog: true,
		},
		{
			name: "create answers 500 and the read answers 500",
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "write failed "+profileLogSentinel),
				get:    xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "read failed "+profileLogSentinel),
			},
			want:           CovesProfileRecordFailed,
			wantErr:        true,
			wantFailureLog: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startFakeProfilePDS(t, false, map[string]profilePDSBehavior{profileRecordDID: tc.behavior})
			client := newProfileSessionClient(t, p, profileRecordDID)
			logs := captureServiceLogs(t)

			outcome, err := WriteCovesProfileRecord(context.Background(), client, profileRecordDID, profileRecordCreatedAt)

			assert.Equal(t, tc.want, outcome)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Len(t, p.requestsTo(createRecordPath), 1, "exactly one createRecord")
			if tc.wantFailureLog {
				out := logs.String()
				assert.Contains(t, out, profileRecordDID, "the failure must be logged with the DID")
				assert.NotContains(t, out, profileLogSentinel, "the PDS's error text must not be logged")
			}
		})
	}
}

// B3: sign-in writes the record for an eligible user with the users row's
// creation time and marks it seen; excluded users get no client at all; a
// failure leaves the user unmarked and is logged by DID only.
func TestCovesProfileRecords_EnsureAtSignIn(t *testing.T) {
	eligible := CovesProfileRecordCandidate{DID: profileRecordDID, CreatedAt: profileRecordCreatedAt}
	excluded := func(exclusion CovesProfileRecordExclusion) *CovesProfileRecordCandidate {
		c := eligible
		c.Exclusion = exclusion
		return &c
	}
	signInCall := []profileClientCall{{DID: profileRecordDID, SessionID: profileRecordSessionID}}
	cases := []struct {
		name           string
		candidate      *CovesProfileRecordCandidate
		getErr         error
		behavior       profilePDSBehavior
		factoryErr     error
		want           []CovesProfileRecordOutcome
		wantCalls      []profileClientCall
		wantMarked     bool
		wantCreatedAt  string
		wantFailureLog bool
	}{
		{
			name:          "eligible user gets the record written",
			candidate:     &eligible,
			behavior:      profilePDSBehavior{create: createdProfileAnswer(profileRecordDID)},
			want:          []CovesProfileRecordOutcome{CovesProfileRecordWritten},
			wantCalls:     signInCall,
			wantMarked:    true,
			wantCreatedAt: "2025-03-04T12:06:07Z",
		},
		{
			name:      "eligible user whose record already exists",
			candidate: &eligible,
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusConflict, "InvalidSwap", "Record already exists"),
			},
			want:          []CovesProfileRecordOutcome{CovesProfileRecordAlreadyExisted},
			wantCalls:     signInCall,
			wantMarked:    true,
			wantCreatedAt: "2025-03-04T12:06:07Z",
		},
		{
			name:      "already seen",
			candidate: excluded(CovesProfileRecordAlreadySeen),
			want:      []CovesProfileRecordOutcome{CovesProfileRecordSkipped},
		},
		{
			name:      "author hydration row",
			candidate: excluded(CovesProfileRecordAuthorHydration),
			want:      []CovesProfileRecordOutcome{CovesProfileRecordSkipped},
		},
		{
			name:      "bridged user",
			candidate: excluded(CovesProfileRecordBridged),
			want:      []CovesProfileRecordOutcome{CovesProfileRecordSkipped},
		},
		{
			name:      "create 500 and the record is absent",
			candidate: &eligible,
			behavior: profilePDSBehavior{
				create: xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "write failed "+profileLogSentinel),
				get:    xrpcErrorAnswer(http.StatusNotFound, "RecordNotFound", "Could not locate record "+profileLogSentinel),
			},
			want:           []CovesProfileRecordOutcome{CovesProfileRecordFailed},
			wantCalls:      signInCall,
			wantCreatedAt:  "2025-03-04T12:06:07Z",
			wantFailureLog: true,
		},
		{
			name:           "session client cannot be built",
			candidate:      &eligible,
			factoryErr:     errors.New("resume session: " + profileLogSentinel),
			want:           []CovesProfileRecordOutcome{CovesProfileRecordFailed},
			wantCalls:      signInCall,
			wantFailureLog: true,
		},
		{
			name:   "candidate lookup fails",
			getErr: errors.New("connection reset"),
			want:   []CovesProfileRecordOutcome{CovesProfileRecordFailed, CovesProfileRecordSkipped},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startFakeProfilePDS(t, false, map[string]profilePDSBehavior{profileRecordDID: tc.behavior})
			repo := newFakeProfileRecordRepo()
			if tc.candidate != nil {
				repo = newFakeProfileRecordRepo(*tc.candidate)
			}
			repo.getErr = tc.getErr
			factory := &fakeProfileClientFactory{t: t, pds: p}
			if tc.factoryErr != nil {
				factory.errs = map[string]error{profileRecordDID: tc.factoryErr}
			}
			records := NewCovesProfileRecords(repo, factory.build)
			logs := captureServiceLogs(t)

			before := time.Now()
			outcome := records.EnsureAtSignIn(context.Background(), profileRecordDID, profileRecordSessionID)
			after := time.Now()

			assert.Contains(t, tc.want, outcome)
			assert.Equal(t, tc.wantCalls, factory.recordedCalls())
			if tc.wantCreatedAt != "" {
				assert.Equal(t, map[string]string{profileRecordDID: tc.wantCreatedAt}, p.createdAtsByRepo())
			} else {
				assert.Empty(t, p.requestsTo(createRecordPath), "no record may be written")
			}
			if tc.wantMarked {
				require.Equal(t, []string{profileRecordDID}, repo.markedDIDs())
				at := repo.marks[0].At
				assert.False(t, at.Before(before), "seen at %v is before the call started %v", at, before)
				assert.False(t, at.After(after), "seen at %v is after the call returned %v", at, after)
			} else {
				assert.Empty(t, repo.markedDIDs(), "the user must not be marked")
			}
			if tc.wantFailureLog {
				out := logs.String()
				assert.Contains(t, out, profileRecordDID, "the failure must be logged with the DID")
				assert.NotContains(t, out, profileLogSentinel, "error text must not be logged")
			}
		})
	}
}

// backfillCandidates is the B4 fixture: seven users over four pages of two.
func backfillCandidates() []CovesProfileRecordCandidate {
	return []CovesProfileRecordCandidate{
		{DID: "did:plc:backfilla", SessionID: "session-a", CreatedAt: time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)},
		{DID: "did:plc:backfillb", SessionID: "session-b", CreatedAt: time.Date(2024, 2, 3, 4, 5, 6, 0, time.UTC)},
		{DID: "did:plc:backfillc", SessionID: "session-c", CreatedAt: time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC), Exclusion: CovesProfileRecordAlreadySeen},
		{DID: "did:plc:backfilld", SessionID: "session-d", CreatedAt: time.Date(2024, 4, 5, 6, 7, 8, 0, time.UTC), Exclusion: CovesProfileRecordBridged},
		{DID: "did:plc:backfille", SessionID: "session-e", CreatedAt: time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)},
		{DID: "did:plc:backfillf", SessionID: "session-f", CreatedAt: time.Date(2024, 6, 7, 8, 9, 10, 0, time.UTC)},
		{DID: "did:plc:backfillg", SessionID: "session-g", CreatedAt: time.Date(2024, 7, 8, 9, 10, 11, 0, time.FixedZone("x", -7*3600))},
	}
}

func backfillBehaviors() map[string]profilePDSBehavior {
	return map[string]profilePDSBehavior{
		"did:plc:backfilla": {create: createdProfileAnswer("did:plc:backfilla")},
		"did:plc:backfillb": {create: xrpcErrorAnswer(http.StatusConflict, "InvalidSwap", "Record already exists")},
		"did:plc:backfillf": {
			create: xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "write failed"),
			get:    xrpcErrorAnswer(http.StatusNotFound, "RecordNotFound", "Could not locate record"),
		},
		"did:plc:backfillg": {create: createdProfileAnswer("did:plc:backfillg")},
	}
}

// B4: the backfill pages through every candidate, counts each outcome, marks
// only written or existing records, and keeps going past a per-user failure;
// a dry run touches nothing; a listing failure is returned.
func TestCovesProfileRecords_Backfill(t *testing.T) {
	t.Run("writes eligible users across pages", func(t *testing.T) {
		p := startFakeProfilePDS(t, false, backfillBehaviors())
		repo := newFakeProfileRecordRepo(backfillCandidates()...)
		factory := &fakeProfileClientFactory{t: t, pds: p, errs: map[string]error{
			"did:plc:backfille": errors.New("resume session failed"),
		}}
		records := NewCovesProfileRecords(repo, factory.build)

		counts, err := records.Backfill(context.Background(), CovesProfileRecordBackfillOptions{PageSize: 2})

		require.NoError(t, err)
		assert.Equal(t, CovesProfileRecordBackfillCounts{Written: 2, AlreadyExisted: 1, Skipped: 2, Failed: 2}, counts)
		assert.ElementsMatch(t, []string{"did:plc:backfilla", "did:plc:backfillb", "did:plc:backfillg"}, repo.markedDIDs())
		assert.ElementsMatch(t, []profileClientCall{
			{DID: "did:plc:backfilla", SessionID: "session-a"},
			{DID: "did:plc:backfillb", SessionID: "session-b"},
			{DID: "did:plc:backfille", SessionID: "session-e"},
			{DID: "did:plc:backfillf", SessionID: "session-f"},
			{DID: "did:plc:backfillg", SessionID: "session-g"},
		}, factory.recordedCalls())
		assert.Equal(t, map[string]string{
			"did:plc:backfilla": "2024-01-02T03:04:05Z",
			"did:plc:backfillb": "2024-02-03T04:05:06Z",
			"did:plc:backfillf": "2024-06-07T08:09:10Z",
			"did:plc:backfillg": "2024-07-08T16:10:11Z",
		}, p.createdAtsByRepo())
	})

	t.Run("dry run writes nothing", func(t *testing.T) {
		p := startFakeProfilePDS(t, false, backfillBehaviors())
		repo := newFakeProfileRecordRepo(backfillCandidates()...)
		factory := &fakeProfileClientFactory{t: t, pds: p}
		records := NewCovesProfileRecords(repo, factory.build)

		counts, err := records.Backfill(context.Background(), CovesProfileRecordBackfillOptions{DryRun: true, PageSize: 2})

		require.NoError(t, err)
		assert.Equal(t, CovesProfileRecordBackfillCounts{Skipped: 2, WouldWrite: 5}, counts)
		assert.Empty(t, factory.recordedCalls(), "a dry run builds no session client")
		assert.Empty(t, repo.markedDIDs(), "a dry run marks no one")
		assert.Equal(t, 0, p.requestCount(), "a dry run sends nothing to a PDS")
	})

	t.Run("listing error is returned", func(t *testing.T) {
		p := startFakeProfilePDS(t, false, backfillBehaviors())
		repo := newFakeProfileRecordRepo(backfillCandidates()...)
		listErr := errors.New("candidate query failed")
		repo.listErr = listErr
		factory := &fakeProfileClientFactory{t: t, pds: p}
		records := NewCovesProfileRecords(repo, factory.build)

		_, err := records.Backfill(context.Background(), CovesProfileRecordBackfillOptions{PageSize: 2})

		require.ErrorIs(t, err, listErr)
		assert.Empty(t, factory.recordedCalls())
		assert.Equal(t, 0, p.requestCount())
	})
}

// B5: account deletion removes the profile record only when it holds nothing
// but $type and createdAt, guarding the delete with the CID it read.
func TestCovesProfileRecords_RemoveIfBare(t *testing.T) {
	const bareCID = "bafyreibareprofilecid"
	bare := `{"$type":"social.coves.actor.profile","createdAt":"2024-05-06T07:08:09Z"}`
	withDisplayName := `{"$type":"social.coves.actor.profile","createdAt":"2024-05-06T07:08:09Z","displayName":"Alice"}`
	typeAndDisplayName := `{"$type":"social.coves.actor.profile","displayName":"Alice"}`
	signInCall := []profileClientCall{{DID: profileRecordDID, SessionID: profileRecordSessionID}}
	cases := []struct {
		name           string
		behavior       profilePDSBehavior
		factoryErr     error
		clearErr       error
		want           CovesProfileRecordRemoval
		wantDeleteSwap []string
		wantCleared    []string
	}{
		{
			name: "bare record is deleted under its CID",
			behavior: profilePDSBehavior{
				get:    storedProfileAnswer(profileRecordDID, bareCID, bare),
				delete: profilePDSAnswer{status: http.StatusOK, body: `{}`},
			},
			want:           CovesProfileRecordRemoved,
			wantDeleteSwap: []string{bareCID},
			wantCleared:    []string{profileRecordDID},
		},
		{
			name: "bare record is deleted and clearing the seen mark fails",
			behavior: profilePDSBehavior{
				get:    storedProfileAnswer(profileRecordDID, bareCID, bare),
				delete: profilePDSAnswer{status: http.StatusOK, body: `{}`},
			},
			clearErr:       errors.New("clear failed"),
			want:           CovesProfileRecordRemoved,
			wantDeleteSwap: []string{bareCID},
			wantCleared:    []string{profileRecordDID},
		},
		{
			name:     "record with a display name is kept",
			behavior: profilePDSBehavior{get: storedProfileAnswer(profileRecordDID, bareCID, withDisplayName)},
			want:     CovesProfileRecordKept,
		},
		{
			name:     "record with only $type and a display name is kept",
			behavior: profilePDSBehavior{get: storedProfileAnswer(profileRecordDID, bareCID, typeAndDisplayName)},
			want:     CovesProfileRecordKept,
		},
		{
			name:     "no record answered 404",
			behavior: profilePDSBehavior{get: xrpcErrorAnswer(http.StatusNotFound, "RecordNotFound", "Could not locate record")},
			want:     CovesProfileRecordAbsent,
		},
		{
			name:     "no record answered 400 RecordNotFound",
			behavior: profilePDSBehavior{get: xrpcErrorAnswer(http.StatusBadRequest, "RecordNotFound", "Could not locate record")},
			want:     CovesProfileRecordAbsent,
		},
		{
			name:     "read answers 500",
			behavior: profilePDSBehavior{get: xrpcErrorAnswer(http.StatusInternalServerError, "InternalServerError", "read down")},
			want:     CovesProfileRecordRemovalFailed,
		},
		{
			name: "bare record read without a CID is not deleted unguarded",
			behavior: profilePDSBehavior{
				get:    storedProfileAnswer(profileRecordDID, "", bare),
				delete: profilePDSAnswer{status: http.StatusOK, body: `{}`},
			},
			want: CovesProfileRecordRemovalFailed,
		},
		{
			name: "delete loses the swap",
			behavior: profilePDSBehavior{
				get:    storedProfileAnswer(profileRecordDID, bareCID, bare),
				delete: xrpcErrorAnswer(http.StatusBadRequest, "InvalidSwap", "Record was at bafyreinewer"),
			},
			want:           CovesProfileRecordRemovalFailed,
			wantDeleteSwap: []string{bareCID},
		},
		{
			name:       "session client cannot be built",
			factoryErr: errors.New("resume session failed"),
			want:       CovesProfileRecordRemovalFailed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startFakeProfilePDS(t, true, map[string]profilePDSBehavior{profileRecordDID: tc.behavior})
			repo := newFakeProfileRecordRepo()
			repo.clearErr = tc.clearErr
			factory := &fakeProfileClientFactory{t: t, pds: p}
			if tc.factoryErr != nil {
				factory.errs = map[string]error{profileRecordDID: tc.factoryErr}
			}
			records := NewCovesProfileRecords(repo, factory.build)

			removal := records.RemoveIfBare(context.Background(), profileRecordDID, profileRecordSessionID)

			assert.Equal(t, tc.want, removal)
			assert.Equal(t, signInCall, factory.recordedCalls())
			var swaps []string
			for _, d := range p.requestsTo(deleteRecordPath) {
				assert.Equal(t, profileRecordDID, d.Body["repo"])
				assert.Equal(t, "social.coves.actor.profile", d.Body["collection"])
				assert.Equal(t, "self", d.Body["rkey"])
				swap, _ := d.Body["swapRecord"].(string)
				swaps = append(swaps, swap)
			}
			assert.Equal(t, tc.wantDeleteSwap, swaps)
			assert.Empty(t, p.requestsTo(createRecordPath), "removal must never create a record")
			assert.Empty(t, repo.markedDIDs())
			assert.Equal(t, tc.wantCleared, repo.clearedDIDs(), "only a removed record clears the seen mark")
		})
	}
}
