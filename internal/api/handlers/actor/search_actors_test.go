package actor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"Coves/internal/api/middleware"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/blobs"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
)

// fakeActorSearchRepository records the queries the real people-search
// service hands it and answers with canned rows, cursor and error. It never
// reaches a database, so the whole file is T0.
type fakeActorSearchRepository struct {
	mu      sync.Mutex
	queries []users.ActorSearchQuery
	rows    []*users.User
	cursor  *string
	err     error
}

func (f *fakeActorSearchRepository) SearchActors(_ context.Context, query users.ActorSearchQuery) ([]*users.User, *string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, query)
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.rows, f.cursor, nil
}

func (f *fakeActorSearchRepository) received() []users.ActorSearchQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]users.ActorSearchQuery(nil), f.queries...)
}

// actorSearchEndpoint describes one of the two people-search handlers.
type actorSearchEndpoint struct {
	name         string
	path         string
	defaultLimit int
	maxLimit     int
	serve        func(*SearchActorsHandler, http.ResponseWriter, *http.Request)
}

var (
	searchActorsEndpoint = actorSearchEndpoint{
		name: "searchActors", path: "/xrpc/social.coves.actor.searchActors", defaultLimit: 25, maxLimit: 50,
		serve: (*SearchActorsHandler).HandleSearchActors,
	}
	searchActorsTypeaheadEndpoint = actorSearchEndpoint{
		name: "searchActorsTypeahead", path: "/xrpc/social.coves.actor.searchActorsTypeahead", defaultLimit: 10, maxLimit: 100,
		serve: (*SearchActorsHandler).HandleSearchActorsTypeahead,
	}
	actorSearchEndpoints = []actorSearchEndpoint{searchActorsEndpoint, searchActorsTypeaheadEndpoint}
)

// runActorSearch drives one handler, built over the real service and repo,
// with a raw query string, as viewerDID when it is set.
func runActorSearch(t *testing.T, endpoint actorSearchEndpoint, repo *fakeActorSearchRepository, rawQuery, viewerDID string) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, endpoint.path+"?"+rawQuery, nil)
	if viewerDID != "" {
		req = req.WithContext(middleware.SetTestUserDID(req.Context(), viewerDID))
	}
	endpoint.serve(NewSearchActorsHandler(users.NewActorSearchService(repo)), rec, req)
	return rec
}

// actorSearchQueryString encodes name/value pairs so long and multibyte
// values travel exactly.
func actorSearchQueryString(pairs ...string) string {
	values := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		values.Set(pairs[i], pairs[i+1])
	}
	return values.Encode()
}

func assertActorSearchXRPCError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()

	if rec.Code != wantStatus {
		t.Errorf("status = %d, want %d (body: %s)", rec.Code, wantStatus, rec.Body.String())
	}
	var body xrpc.Error
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Errorf("body is not an XRPC error: %v (body: %q)", err, rec.Body.String())
		return
	}
	if body.Error != wantCode {
		t.Errorf("error code = %q, want %q", body.Error, wantCode)
	}
}

func TestSearchActors_RejectsInvalidParameters(t *testing.T) {
	t.Parallel()

	type invalidCase struct {
		name     string
		rawQuery string
	}
	shared := []invalidCase{
		{name: "q missing", rawQuery: actorSearchQueryString("limit", "5")},
		{name: "q empty", rawQuery: actorSearchQueryString("q", "")},
		{name: "q of 501 characters", rawQuery: actorSearchQueryString("q", strings.Repeat("a", 501))},
		// maxLength counts UTF-8 bytes: 251 "é" are 502 bytes.
		{name: "q of 251 two-byte characters (502 bytes)", rawQuery: actorSearchQueryString("q", strings.Repeat("é", 251))},
		{name: "q empty after normalization", rawQuery: actorSearchQueryString("q", "  @ ")},
		{name: "limit 0", rawQuery: actorSearchQueryString("q", "alice", "limit", "0")},
		{name: "limit not a number", rawQuery: actorSearchQueryString("q", "alice", "limit", "abc")},
	}
	perEndpoint := map[string][]invalidCase{
		"searchActors": {
			{name: "limit 51", rawQuery: actorSearchQueryString("q", "alice", "limit", "51")},
			{name: "cursor of 4097 characters", rawQuery: actorSearchQueryString("q", "alice", "cursor", strings.Repeat("k", 4097))},
		},
		"searchActorsTypeahead": {
			{name: "limit 101", rawQuery: actorSearchQueryString("q", "alice", "limit", "101")},
		},
	}
	for _, endpoint := range actorSearchEndpoints {
		for _, test := range append(append([]invalidCase(nil), shared...), perEndpoint[endpoint.name]...) {
			endpoint, test := endpoint, test
			t.Run(endpoint.name+" "+test.name, func(t *testing.T) {
				t.Parallel()
				repo := &fakeActorSearchRepository{}
				rec := runActorSearch(t, endpoint, repo, test.rawQuery, "")

				assertActorSearchXRPCError(t, rec, http.StatusBadRequest, "InvalidRequest")
				if got := repo.received(); len(got) != 0 {
					t.Errorf("the repository was reached with a request the handler must reject: %+v", got)
				}
			})
		}
	}
}

// TestSearchActors_RejectsNULAndInvalidUTF8Query covers query bytes Postgres
// refuses (NUL) or that are not text (invalid UTF-8): they are client errors,
// answered without quoting the query and without reaching the repository.
func TestSearchActors_RejectsNULAndInvalidUTF8Query(t *testing.T) {
	t.Parallel()

	const marker = "zq7nulmarker"
	tests := []struct {
		name     string
		rawQuery string
	}{
		{name: "q with a NUL byte", rawQuery: actorSearchQueryString("q", marker+"\x00abc")},
		{name: "q with a leading NUL byte", rawQuery: "q=%00" + marker},
		{name: "q with invalid UTF-8", rawQuery: "q=%FF" + marker},
	}
	for _, endpoint := range actorSearchEndpoints {
		for _, test := range tests {
			endpoint, test := endpoint, test
			t.Run(endpoint.name+" "+test.name, func(t *testing.T) {
				t.Parallel()
				repo := &fakeActorSearchRepository{}
				rec := runActorSearch(t, endpoint, repo, test.rawQuery, "")

				assertActorSearchXRPCError(t, rec, http.StatusBadRequest, "InvalidRequest")
				if strings.Contains(rec.Body.String(), marker) {
					t.Errorf("error response quotes the query: %s", rec.Body.String())
				}
				if got := repo.received(); len(got) != 0 {
					t.Errorf("the repository was reached with a request the handler must reject: %+v", got)
				}
			})
		}
	}
}

// TestSearchActors_LongestMintedCursorRoundTrips builds a cursor the way the
// people-search repository mints one (same payload layout and signer) for a
// last row with a 253-byte handle, the atproto maximum, and a 2048-byte
// did:web, the longest DID the handlers accept. The handler must accept it as
// the next page's cursor and write it back out.
func TestSearchActors_LongestMintedCursorRoundTrips(t *testing.T) {
	t.Parallel()

	label := strings.Repeat("a", 63)
	handle := label + "." + label + "." + label + "." + strings.Repeat("b", 61) // 253 bytes
	if len(handle) != 253 {
		t.Fatalf("handle length = %d, want 253", len(handle))
	}
	longDID := "did:web:" + strings.Repeat("d", 2048-len("did:web:"))
	payload := strings.Join([]string{
		"actorsearch",
		strings.Repeat("0", 32), // 16-byte scope hash in hex
		"3",
		"false",
		"0.123456789",
		handle,
		longDID,
	}, "::")
	cursor := postgres.NewCursorSigner("test-secret").Sign(payload)
	if len(cursor) <= 3000 {
		t.Fatalf("cursor length = %d, want over 3000 to cover the long-handle, long-DID case", len(cursor))
	}

	repo := &fakeActorSearchRepository{rows: []*users.User{{DID: "did:plc:alice", Handle: "alice.coves.social"}}, cursor: &cursor}
	envelope := decodeActorSearchEnvelope(t, runActorSearch(t, searchActorsEndpoint, repo, actorSearchQueryString("q", "alice", "cursor", cursor), ""))

	got := repo.received()
	if len(got) != 1 || got[0].Cursor == nil || *got[0].Cursor != cursor {
		t.Fatalf("repository did not receive the %d-byte cursor unchanged: %+v", len(cursor), got)
	}
	var written string
	if err := json.Unmarshal(envelope["cursor"], &written); err != nil || written != cursor {
		t.Errorf("response cursor = %s, want the %d-byte cursor (decode error: %v)", envelope["cursor"], len(cursor), err)
	}
}

func TestSearchActors_ForwardsAcceptedParameters(t *testing.T) {
	t.Parallel()

	type acceptedCase struct {
		name      string
		rawQuery  string
		viewerDID string
		want      users.ActorSearchQuery
	}
	longCursor := strings.Repeat("k", 4096)
	cases := map[string][]acceptedCase{
		"searchActors": {
			{name: "no limit takes the default 25", rawQuery: actorSearchQueryString("q", "@Alice"), want: users.ActorSearchQuery{Query: "alice", Limit: 25}},
			{name: "q of 500 characters and limit 50", rawQuery: actorSearchQueryString("q", strings.Repeat("a", 500), "limit", "50"), want: users.ActorSearchQuery{Query: strings.Repeat("a", 500), Limit: 50}},
			{name: "q of 250 two-byte characters (500 bytes)", rawQuery: actorSearchQueryString("q", strings.Repeat("é", 250)), want: users.ActorSearchQuery{Query: strings.Repeat("é", 250), Limit: 25}},
			{name: "a 4096-character cursor", rawQuery: actorSearchQueryString("q", "alice", "cursor", longCursor), want: users.ActorSearchQuery{Query: "alice", Limit: 25, Cursor: &longCursor}},
			{name: "the viewer comes from the auth middleware", rawQuery: actorSearchQueryString("q", "alice", "viewer", "did:plc:evil"), viewerDID: "did:plc:me", want: users.ActorSearchQuery{Query: "alice", Limit: 25, ViewerDID: "did:plc:me"}},
			{name: "no viewer without auth", rawQuery: actorSearchQueryString("q", "alice", "viewer", "did:plc:evil", "viewerDid", "did:plc:evil"), want: users.ActorSearchQuery{Query: "alice", Limit: 25}},
		},
		"searchActorsTypeahead": {
			{name: "no limit takes the default 10", rawQuery: actorSearchQueryString("q", "@Alice"), want: users.ActorSearchQuery{Query: "alice", Limit: 10}},
			{name: "q of 500 characters and limit 100", rawQuery: actorSearchQueryString("q", strings.Repeat("a", 500), "limit", "100"), want: users.ActorSearchQuery{Query: strings.Repeat("a", 500), Limit: 100}},
			{name: "q of 250 two-byte characters (500 bytes)", rawQuery: actorSearchQueryString("q", strings.Repeat("é", 250)), want: users.ActorSearchQuery{Query: strings.Repeat("é", 250), Limit: 10}},
			{name: "the viewer comes from the auth middleware", rawQuery: actorSearchQueryString("q", "alice", "viewer", "did:plc:evil"), viewerDID: "did:plc:me", want: users.ActorSearchQuery{Query: "alice", Limit: 10, ViewerDID: "did:plc:me"}},
			{name: "no viewer without auth", rawQuery: actorSearchQueryString("q", "alice", "viewer", "did:plc:evil", "viewerDid", "did:plc:evil"), want: users.ActorSearchQuery{Query: "alice", Limit: 10}},
		},
	}
	for _, endpoint := range actorSearchEndpoints {
		for _, test := range cases[endpoint.name] {
			endpoint, test := endpoint, test
			t.Run(endpoint.name+" "+test.name, func(t *testing.T) {
				t.Parallel()
				repo := &fakeActorSearchRepository{}
				rec := runActorSearch(t, endpoint, repo, test.rawQuery, test.viewerDID)

				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
				}
				got := repo.received()
				if len(got) != 1 {
					t.Fatalf("repository calls = %d, want 1", len(got))
				}
				if !reflect.DeepEqual(got[0], test.want) {
					t.Errorf("query reaching the repository = %s, want %s", describeActorSearchQuery(got[0]), describeActorSearchQuery(test.want))
				}
			})
		}
	}
}

func describeActorSearchQuery(query users.ActorSearchQuery) string {
	cursor := "<nil>"
	if query.Cursor != nil {
		cursor = fmt.Sprintf("%q", *query.Cursor)
	}
	return fmt.Sprintf("{Query:%q Limit:%d Cursor:%s ViewerDID:%q}", query.Query, query.Limit, cursor, query.ViewerDID)
}

// decodeActorSearchEnvelope decodes a 200 response into its top-level keys.
func decodeActorSearchEnvelope(t *testing.T, rec *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode response: %v (body: %q)", err, rec.Body.String())
	}
	return envelope
}

func TestSearchActors_WritesTheCursorOnlyForSearchActors(t *testing.T) {
	t.Parallel()

	oneRow := []*users.User{{DID: "did:plc:alice", Handle: "alice.coves.social"}}
	next := "next-page"
	tests := []struct {
		name       string
		endpoint   actorSearchEndpoint
		cursor     *string
		wantCursor string // "" means the key must be absent
	}{
		{name: "searchActors writes the repository cursor", endpoint: searchActorsEndpoint, cursor: &next, wantCursor: `"next-page"`},
		{name: "searchActors omits a nil cursor", endpoint: searchActorsEndpoint, cursor: nil},
		{name: "typeahead never writes a cursor", endpoint: searchActorsTypeaheadEndpoint, cursor: &next},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repo := &fakeActorSearchRepository{rows: oneRow, cursor: test.cursor}
			envelope := decodeActorSearchEnvelope(t, runActorSearch(t, test.endpoint, repo, actorSearchQueryString("q", "alice"), ""))

			cursor, present := envelope["cursor"]
			switch {
			case test.wantCursor == "" && present:
				t.Errorf("response has cursor %s, want no cursor key", cursor)
			case test.wantCursor != "" && string(cursor) != test.wantCursor:
				t.Errorf("cursor = %s, want %s", cursor, test.wantCursor)
			}
		})
	}
}

func TestSearchActors_EmptyResultIsAnEmptyArray(t *testing.T) {
	t.Parallel()

	for _, endpoint := range actorSearchEndpoints {
		endpoint := endpoint
		t.Run(endpoint.name, func(t *testing.T) {
			t.Parallel()
			envelope := decodeActorSearchEnvelope(t, runActorSearch(t, endpoint, &fakeActorSearchRepository{}, actorSearchQueryString("q", "nobody"), ""))

			if actors, ok := envelope["actors"]; !ok || string(actors) != "[]" {
				t.Errorf("actors JSON = %s, want [] so clients never receive null", actors)
			}
		})
	}
}

func TestSearchActors_InvalidCursorFromTheRepository(t *testing.T) {
	t.Parallel()

	for _, endpoint := range actorSearchEndpoints {
		endpoint := endpoint
		t.Run(endpoint.name, func(t *testing.T) {
			t.Parallel()
			repo := &fakeActorSearchRepository{err: fmt.Errorf("decode people search cursor: %w", users.ErrInvalidCursor)}
			rec := runActorSearch(t, endpoint, repo, actorSearchQueryString("q", "alice"), "")

			assertActorSearchXRPCError(t, rec, http.StatusBadRequest, "InvalidCursor")
		})
	}
}

// TestSearchActors_InternalErrorKeepsTheQueryOutOfLogs captures the
// process-wide slog and log output, so it must stay serial.
func TestSearchActors_InternalErrorKeepsTheQueryOutOfLogs(t *testing.T) {
	const marker = "zq7actormarker"
	logs := captureActorSearchLogs(t)

	for _, endpoint := range actorSearchEndpoints {
		repo := &fakeActorSearchRepository{err: fmt.Errorf("search %s failed", marker)}
		rec := runActorSearch(t, endpoint, repo, actorSearchQueryString("q", marker), "")

		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s status = %d, want 500 (body: %s)", endpoint.name, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), marker) {
			t.Errorf("%s 500 response contains the query: %s", endpoint.name, rec.Body.String())
		}
	}
	if strings.Contains(logs.String(), marker) {
		t.Errorf("handler logs contain the query. Logs:\n%s", logs.String())
	}
}

// captureActorSearchLogs sends slog (at debug level) and the log package to
// one buffer for the rest of the test, restoring both afterwards.
func captureActorSearchLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	originalSlog := slog.Default()
	originalWriter := log.Writer()
	originalFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	log.SetOutput(&buf)
	t.Cleanup(func() {
		slog.SetDefault(originalSlog)
		log.SetOutput(originalWriter)
		log.SetFlags(originalFlags)
	})
	return &buf
}

// TestSearchActors_ProfileViewKeys pins each actor object's exact key set. It
// sets the process-wide image URL configuration, so it must stay serial.
func TestSearchActors_ProfileViewKeys(t *testing.T) {
	blobs.ResetImageURLConfigForTesting()
	t.Cleanup(blobs.ResetImageURLConfigForTesting)
	blobs.SetImageURLConfig(blobs.ImageURLConfig{ProxyEnabled: true, ProxyBaseURL: "https://img.example.test"})

	rows := []*users.User{
		{
			DID: "did:plc:alice", Handle: "alice.coves.social", PDSURL: "https://pds.coves.social",
			DisplayName: "Alice Smith", Description: "bio", AvatarCID: "bafkreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy",
			BannerCID: "bafkreie5737gdxlw5i64vzichcalba3z2v5n6icifvx5xytvske7mr3hpm",
		},
		{
			DID: "did:plc:bridged", Handle: "al-ice.lemmy.world.tdpl.io", PDSURL: "https://pds.tdpl.io",
			Origin: "lemmy.world", OriginUsername: "Al_Ice", OriginURL: "https://lemmy.world/u/Al_Ice", OriginSoftware: "lemmy",
			Aggregator: true,
		},
	}
	want := [][]string{
		{"avatar", "did", "displayName", "handle"},
		{"aggregator", "did", "handle", "origin", "originSoftware", "originUrl", "originUsername"},
	}
	for _, endpoint := range actorSearchEndpoints {
		repo := &fakeActorSearchRepository{rows: rows}
		envelope := decodeActorSearchEnvelope(t, runActorSearch(t, endpoint, repo, actorSearchQueryString("q", "al"), ""))

		var actors []map[string]json.RawMessage
		if err := json.Unmarshal(envelope["actors"], &actors); err != nil {
			t.Fatalf("%s: decode actors: %v (actors: %s)", endpoint.name, err, envelope["actors"])
		}
		if len(actors) != len(want) {
			t.Fatalf("%s: actors = %d, want %d", endpoint.name, len(actors), len(want))
		}
		for i, actor := range actors {
			keys := make([]string, 0, len(actor))
			for key := range actor {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			if !reflect.DeepEqual(keys, want[i]) {
				t.Errorf("%s: actors[%d] keys = %v, want %v", endpoint.name, i, keys, want[i])
			}
		}
	}
}
