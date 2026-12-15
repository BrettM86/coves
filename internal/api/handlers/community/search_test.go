package community

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"Coves/internal/core/communities"

	"github.com/lib/pq"
)

// The tests in this file capture the process-wide slog and log output, so they
// are serial top-level tests with no t.Parallel.

// searchTestService reuses mockCommunityService's stubs (create_test.go) and
// overrides only the method the search handler calls.
type searchTestService struct {
	*mockCommunityService
	searchErr error
}

func (s *searchTestService) SearchCommunities(context.Context, communities.SearchCommunitiesRequest) ([]*communities.Community, int, error) {
	return nil, 0, s.searchErr
}

func runCommunitySearch(t *testing.T, searchErr error, rawQuery string) *httptest.ResponseRecorder {
	t.Helper()
	handler := NewSearchHandler(&searchTestService{mockCommunityService: &mockCommunityService{}, searchErr: searchErr}, &listTestRepo{})
	rec := httptest.NewRecorder()
	handler.HandleSearch(rec, httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.community.search?"+rawQuery, nil))
	return rec
}

// captureHandlerLogs sends slog (at debug level) and the log package to one
// buffer for the rest of the test, restoring both afterwards.
func captureHandlerLogs(t *testing.T) *bytes.Buffer {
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

func assertCommunityXRPCError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Errorf("status = %d, want %d (body: %s)", rec.Code, wantStatus, rec.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error response: %v (body: %q)", err, rec.Body.String())
	}
	if body.Error != wantCode {
		t.Errorf("error = %q, want %q (body: %s)", body.Error, wantCode, rec.Body.String())
	}
}

// B5: an unclassified service failure, whose text can echo the search query,
// answers 500 without the query in the body or in any log line, while the
// failure is still logged at ERROR.
func TestCommunitySearch_UnmappedServiceErrorKeepsTheQueryOutOfLogs(t *testing.T) {
	const marker = "zq7marker11"
	logs := captureHandlerLogs(t)

	rec := runCommunitySearch(t, fmt.Errorf("search %s failed", marker), "q="+marker)

	assertCommunityXRPCError(t, rec, http.StatusInternalServerError, "InternalServerError")
	if strings.Contains(rec.Body.String(), marker) {
		t.Errorf("the 500 response contains the query: %s", rec.Body.String())
	}
	if strings.Contains(logs.String(), marker) {
		t.Errorf("handler logs contain the query. Logs:\n%s", logs.String())
	}
	assertUnmappedErrorLine(t, logs.String(), "error_types=*errors.errorString")
}

// B5c: a wrapped Postgres driver error is logged by its type chain and its
// SQLSTATE, never by its message, detail or where text.
func TestCommunitySearch_UnmappedDriverErrorLogsTypesAndSQLState(t *testing.T) {
	const marker = "zq7marker14"
	logs := captureHandlerLogs(t)

	driverErr := &pq.Error{
		Code:    "57014",
		Message: "canceling statement due to statement timeout " + marker,
		Detail:  "detail " + marker,
		Where:   "where " + marker,
	}
	rec := runCommunitySearch(t, fmt.Errorf("search communities: %w", driverErr), "q="+marker)

	assertCommunityXRPCError(t, rec, http.StatusInternalServerError, "InternalServerError")
	if strings.Contains(logs.String(), marker) {
		t.Errorf("handler logs contain driver error text or the query. Logs:\n%s", logs.String())
	}
	assertUnmappedErrorLine(t, logs.String(), "error_types=\"*fmt.wrapError > *pq.Error\"", "sqlstate=57014")
}

// assertUnmappedErrorLine requires one ERROR record for an unmapped community
// error carrying each of the wanted fields.
func assertUnmappedErrorLine(t *testing.T, logs string, wantFields ...string) {
	t.Helper()
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, "level=ERROR") || !strings.Contains(line, `msg="unmapped handler error"`) || !strings.Contains(line, "domain=community") {
			continue
		}
		for _, field := range wantFields {
			if !strings.Contains(line, field) {
				t.Errorf("unmapped error line lacks %s. Line:\n%s", field, line)
			}
		}
		return
	}
	t.Errorf("no ERROR \"unmapped handler error\" record with domain=community. Logs:\n%s", logs)
}

// B5b: classified service errors keep their mapping on the search endpoint.
func TestCommunitySearch_ClassifiedServiceErrorKeepsItsMapping(t *testing.T) {
	rec := runCommunitySearch(t, fmt.Errorf("service: %w", communities.ErrInvalidInput), "q=zq7marker12")

	assertCommunityXRPCError(t, rec, http.StatusBadRequest, "InvalidRequest")
}

// B6: non-search handlers keep logging an unmapped error's text.
func TestGetHandler_UnmappedServiceErrorStillLogsItsText(t *testing.T) {
	const marker = "zq7marker13"
	logs := captureHandlerLogs(t)

	handler := newGetHandler(t, func(context.Context, string) (*communities.Community, error) {
		return nil, errors.New("boom " + marker)
	})
	rec := httptest.NewRecorder()
	handler.HandleGet(rec, httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.community.get?community=did:plc:abc123", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logs.String(), marker) {
		t.Errorf("the get handler's log no longer carries the unmapped error's text. Logs:\n%s", logs.String())
	}
}

// searchRecordingRepo is a repository whose Search records every request it
// receives. The rest of the interface comes from listTestRepo (list_test.go).
type searchRecordingRepo struct {
	*listTestRepo
	searches []communities.SearchCommunitiesRequest
}

func (r *searchRecordingRepo) Search(_ context.Context, req communities.SearchCommunitiesRequest) ([]*communities.Community, int, error) {
	r.searches = append(r.searches, req)
	return []*communities.Community{}, 0, nil
}

// runCommunitySearchThroughService drives the search handler over the real
// communities service, so the sort default and validation that the service
// owns are part of what is tested; only the repository is a fake.
func runCommunitySearchThroughService(t *testing.T, rawQuery string) (*httptest.ResponseRecorder, *searchRecordingRepo) {
	t.Helper()
	repo := &searchRecordingRepo{listTestRepo: &listTestRepo{}}
	service := communities.NewCommunityService(repo, "https://pds.coves.example", "did:web:coves.example", "coves.example",
		nil, nil, nil, nil)
	handler := NewSearchHandler(service, repo)
	rec := httptest.NewRecorder()
	handler.HandleSearch(rec, httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.community.search?"+rawQuery, nil))
	return rec, repo
}

// Search sort: relevance, popular and an omitted sort reach the repository as
// relevance, popular and relevance.
func TestCommunitySearch_PassesSortToRepository(t *testing.T) {
	for _, tc := range []struct {
		name, rawQuery, wantSort string
	}{
		{"relevance", "q=chess&sort=relevance", "relevance"},
		{"popular", "q=chess&sort=popular", "popular"},
		{"omitted", "q=chess", "relevance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, repo := runCommunitySearchThroughService(t, tc.rawQuery)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
			}
			if len(repo.searches) != 1 {
				t.Fatalf("repository Search calls = %d, want 1", len(repo.searches))
			}
			if got := repo.searches[0].Sort; got != tc.wantSort {
				t.Errorf("repository received Sort = %q, want %q", got, tc.wantSort)
			}
		})
	}
}

// Search sort: any value other than relevance or popular, including a case
// variant, blank padding or an over-long value, is 400 InvalidRequest and the
// repository is never searched.
func TestCommunitySearch_RejectsUnknownSort(t *testing.T) {
	for _, tc := range []struct{ name, sort string }{
		{"top", "top"},
		{"uppercase POPULAR", "POPULAR"},
		{"whitespace only", "   "},
		{"65 characters", strings.Repeat("p", 65)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, repo := runCommunitySearchThroughService(t, "q=chess&sort="+url.QueryEscape(tc.sort))

			assertCommunityXRPCError(t, rec, http.StatusBadRequest, "InvalidRequest")
			if len(repo.searches) != 0 {
				t.Errorf("repository Search was called for sort %q: %+v", tc.sort, repo.searches)
			}
		})
	}
}

// Search sort: the 400 for an unknown sort does not echo the search text in
// its body or in any log line.
func TestCommunitySearch_UnknownSortKeepsTheQueryOutOfBodyAndLogs(t *testing.T) {
	const marker = "zq7marker15"
	logs := captureHandlerLogs(t)

	rec, _ := runCommunitySearchThroughService(t, "q="+marker+"&sort=top")

	assertCommunityXRPCError(t, rec, http.StatusBadRequest, "InvalidRequest")
	if strings.Contains(rec.Body.String(), marker) {
		t.Errorf("the 400 response contains the query: %s", rec.Body.String())
	}
	if strings.Contains(logs.String(), marker) {
		t.Errorf("handler logs contain the query. Logs:\n%s", logs.String())
	}
}
