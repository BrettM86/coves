package comments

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
	"strings"
	"testing"

	"Coves/internal/api/middleware"
	"Coves/internal/core/comments"
	coreerrors "Coves/internal/core/errors"
	"Coves/internal/core/posts"
)

// fakeCommentSearchService captures the SearchComments request the handler
// built and answers with a canned response or error; the embedded nil Service
// satisfies the rest of the interface and panics if reached. It never reaches
// a database, so the whole file is T0.
type fakeCommentSearchService struct {
	comments.Service

	got      *comments.SearchCommentsRequest
	response *comments.SearchCommentsResponse
	err      error
}

func (f *fakeCommentSearchService) SearchComments(_ context.Context, req comments.SearchCommentsRequest) (*comments.SearchCommentsResponse, error) {
	captured := req
	f.got = &captured
	if f.err != nil {
		return nil, f.err
	}
	if f.response != nil {
		return f.response, nil
	}
	return &comments.SearchCommentsResponse{Comments: []*comments.CommentSearchResult{}}, nil
}

// runSearchComments drives the handler over a raw query string, as viewerDID
// when it is set, and returns the recorder.
func runSearchComments(t *testing.T, svc *fakeCommentSearchService, rawQuery, viewerDID string) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.feed.searchComments?"+rawQuery, nil)
	if viewerDID != "" {
		req = req.WithContext(middleware.SetTestUserDID(req.Context(), viewerDID))
	}
	NewSearchCommentsHandler(svc, nil, nil).HandleSearchComments(rec, req)
	return rec
}

// searchQuery encodes name/value pairs as a query string, so long and
// whitespace-only values travel exactly.
func searchQuery(pairs ...string) string {
	values := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		values.Set(pairs[i], pairs[i+1])
	}
	return values.Encode()
}

// invalidSearchMarker is embedded in rejected parameter values, so a test can
// check the error response never quotes them.
const invalidSearchMarker = "zq7csmarker"

func TestSearchComments_RejectsInvalidParameters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		rawQuery string
	}{
		{name: "q missing", rawQuery: searchQuery("limit", "10")},
		{name: "q empty", rawQuery: searchQuery("q", "")},
		{name: "q whitespace only", rawQuery: searchQuery("q", "   \t ")},
		{name: "q of 501 characters", rawQuery: searchQuery("q", strings.Repeat("a", 501))},
		{name: "limit 0", rawQuery: searchQuery("q", "rust", "limit", "0")},
		{name: "limit 51", rawQuery: searchQuery("q", "rust", "limit", "51")},
		{name: "limit not a number", rawQuery: searchQuery("q", "rust", "limit", "abc")},
		{name: "sort hot", rawQuery: searchQuery("q", "rust", "sort", "hot")},
		{name: "community of 321 characters", rawQuery: searchQuery("q", "rust", "community", strings.Repeat("c", 321))},
		{name: "cursor of 4097 characters", rawQuery: searchQuery("q", "rust", "cursor", strings.Repeat("k", 4097))},
		// Lexicon maxLength counts UTF-8 bytes: "é" is 2 bytes, so 251 of them
		// are within 500 characters but 502 bytes, over the limit.
		{name: "q of 251 two-byte characters (502 bytes)", rawQuery: searchQuery("q", strings.Repeat("é", 251))},
		{name: "community of 161 two-byte characters (322 bytes)", rawQuery: searchQuery("q", "rust", "community", strings.Repeat("é", 161))},
		{name: "cursor of 2049 two-byte characters (4098 bytes)", rawQuery: searchQuery("q", "rust", "cursor", strings.Repeat("é", 2049))},
		// The byte bound applies to q as sent, before trimming.
		{name: "whitespace-padded q of 501 bytes", rawQuery: searchQuery("q", " "+strings.Repeat("a", 500))},
		// Postgres rejects NUL in text and invalid UTF-8 is not text: both are
		// client errors, answered without quoting the value.
		{name: "q with a NUL byte", rawQuery: searchQuery("q", invalidSearchMarker+"\x00abc")},
		{name: "q with a leading NUL byte", rawQuery: "q=%00" + invalidSearchMarker},
		{name: "q with invalid UTF-8", rawQuery: "q=%FF" + invalidSearchMarker},
		{name: "community with a NUL byte", rawQuery: searchQuery("q", "rust", "community", invalidSearchMarker+"\x00abc")},
		{name: "community with a leading NUL byte", rawQuery: "q=rust&community=%00" + invalidSearchMarker},
		{name: "community with invalid UTF-8", rawQuery: "q=rust&community=%FF" + invalidSearchMarker},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			svc := &fakeCommentSearchService{}
			rec := runSearchComments(t, svc, test.rawQuery, "")

			assertXRPCError(t, rec, http.StatusBadRequest, "InvalidRequest")
			if strings.Contains(rec.Body.String(), invalidSearchMarker) {
				t.Errorf("error response quotes the parameter: %s", rec.Body.String())
			}
			if svc.got != nil {
				t.Errorf("the service was reached with a request the handler must reject: %+v", *svc.got)
			}
		})
	}
}

func TestSearchComments_ForwardsTheParsedRequest(t *testing.T) {
	t.Parallel()

	cursor := "abc"
	longCursor := strings.Repeat("k", 4096)
	multibyteCursor := strings.Repeat("é", 2048)
	tests := []struct {
		name     string
		rawQuery string
		want     comments.SearchCommentsRequest
	}{
		{
			name:     "absent limit and sort take their defaults",
			rawQuery: searchQuery("q", "rust"),
			want:     comments.SearchCommentsRequest{Query: "rust", Sort: "relevance", Limit: 15},
		},
		{
			name:     "q is trimmed",
			rawQuery: searchQuery("q", "  rust belt \t"),
			want:     comments.SearchCommentsRequest{Query: "rust belt", Sort: "relevance", Limit: 15},
		},
		{
			name:     "explicit values are forwarded",
			rawQuery: searchQuery("q", "rust", "community", "gaming", "sort", "new", "limit", "20", "cursor", "abc"),
			want:     comments.SearchCommentsRequest{Query: "rust", Community: "gaming", Sort: "new", Limit: 20, Cursor: &cursor},
		},
		{
			name:     "sort top is accepted",
			rawQuery: searchQuery("q", "rust", "sort", "top"),
			want:     comments.SearchCommentsRequest{Query: "rust", Sort: "top", Limit: 15},
		},
		{
			name:     "500-character q and limit 50 are accepted",
			rawQuery: searchQuery("q", strings.Repeat("a", 500), "limit", "50"),
			want:     comments.SearchCommentsRequest{Query: strings.Repeat("a", 500), Sort: "relevance", Limit: 50},
		},
		{
			name:     "limit 1, a 320-character community and a 4096-character cursor are accepted",
			rawQuery: searchQuery("q", "rust", "limit", "1", "community", strings.Repeat("c", 320), "cursor", longCursor),
			want:     comments.SearchCommentsRequest{Query: "rust", Community: strings.Repeat("c", 320), Sort: "relevance", Limit: 1, Cursor: &longCursor},
		},
		{
			name:     "q, community and cursor exactly at their byte limits in two-byte characters are accepted",
			rawQuery: searchQuery("q", strings.Repeat("é", 250), "community", strings.Repeat("é", 160), "cursor", multibyteCursor),
			want:     comments.SearchCommentsRequest{Query: strings.Repeat("é", 250), Community: strings.Repeat("é", 160), Sort: "relevance", Limit: 15, Cursor: &multibyteCursor},
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			svc := &fakeCommentSearchService{}
			rec := runSearchComments(t, svc, test.rawQuery, "")

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
			}
			if svc.got == nil {
				t.Fatal("the service was never called")
			}
			if !reflect.DeepEqual(*svc.got, test.want) {
				t.Errorf("request reaching the service = %s, want %s", describeSearchRequest(*svc.got), describeSearchRequest(test.want))
			}
		})
	}
}

func describeSearchRequest(req comments.SearchCommentsRequest) string {
	cursor := "<nil>"
	if req.Cursor != nil {
		cursor = fmt.Sprintf("%q", *req.Cursor)
	}
	return fmt.Sprintf("{Query:%q Community:%q Sort:%q Limit:%d Cursor:%s ViewerDID:%q}",
		req.Query, req.Community, req.Sort, req.Limit, cursor, req.ViewerDID)
}

// TestSearchComments_ViewerDIDComesFromTheAuthMiddleware pins that the viewer
// identity, which unlocks the commenter's and root author's own carve-outs in
// the visibility rules, comes only from the auth middleware and never from a
// query parameter.
func TestSearchComments_ViewerDIDComesFromTheAuthMiddleware(t *testing.T) {
	t.Parallel()

	adversarialQuery := searchQuery("q", "rust",
		"viewer", "did:plc:evil", "viewerDid", "did:plc:evil", "actor", "did:plc:evil", "did", "did:plc:evil")

	t.Run("an unauthenticated request carries no viewer", func(t *testing.T) {
		t.Parallel()
		svc := &fakeCommentSearchService{}
		rec := runSearchComments(t, svc, adversarialQuery, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		if svc.got == nil {
			t.Fatal("the service was never called")
		}
		if svc.got.ViewerDID != "" {
			t.Errorf("ViewerDID = %q for an unauthenticated request, want \"\"", svc.got.ViewerDID)
		}
	})

	t.Run("an authenticated request carries the context DID", func(t *testing.T) {
		t.Parallel()
		svc := &fakeCommentSearchService{}
		rec := runSearchComments(t, svc, adversarialQuery, "did:plc:me")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		if svc.got == nil {
			t.Fatal("the service was never called")
		}
		if svc.got.ViewerDID != "did:plc:me" {
			t.Errorf("ViewerDID = %q, want %q", svc.got.ViewerDID, "did:plc:me")
		}
	})
}

func TestSearchComments_MapsServiceErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "invalid cursor", err: fmt.Errorf("decode comment search cursor: %w", comments.ErrInvalidCursor), wantStatus: http.StatusBadRequest, wantCode: "InvalidCursor"},
		{name: "community not found", err: comments.ErrCommunityNotFound, wantStatus: http.StatusNotFound, wantCode: "CommunityNotFound"},
		{name: "validation error", err: coreerrors.NewValidationError("community", "community must name an instance"), wantStatus: http.StatusBadRequest, wantCode: "InvalidRequest"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			svc := &fakeCommentSearchService{err: test.err}
			rec := runSearchComments(t, svc, searchQuery("q", "rust"), "")
			assertXRPCError(t, rec, test.wantStatus, test.wantCode)
		})
	}
}

// TestSearchComments_UnmappedServiceErrorKeepsTheQueryOutOfLogs pins that an
// unclassified service failure, whose text can echo the search query, answers
// 500 without the query in the body or in any log line. It captures the
// process-wide slog and log output, so it must stay serial.
func TestSearchComments_UnmappedServiceErrorKeepsTheQueryOutOfLogs(t *testing.T) {
	const marker = "zq7commentmarker"
	logs := captureSearchCommentsLogs(t)

	svc := &fakeCommentSearchService{err: fmt.Errorf("search %s failed", marker)}
	rec := runSearchComments(t, svc, searchQuery("q", marker), "")

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), marker) {
		t.Errorf("the 500 response contains the query: %s", rec.Body.String())
	}
	if strings.Contains(logs.String(), marker) {
		t.Errorf("handler logs contain the query. Logs:\n%s", logs.String())
	}
}

// captureSearchCommentsLogs sends slog (at debug level) and the log package
// to one buffer for the rest of the test, restoring both afterwards.
func captureSearchCommentsLogs(t *testing.T) *bytes.Buffer {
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

func TestSearchComments_WritesTheResults(t *testing.T) {
	t.Parallel()

	t.Run("results pair each comment with its root post, and the cursor is written", func(t *testing.T) {
		t.Parallel()
		cursor := "next-comment-page"
		svc := &fakeCommentSearchService{response: &comments.SearchCommentsResponse{
			Comments: []*comments.CommentSearchResult{
				{
					Comment: &comments.CommentView{URI: "at://did:plc:commenter/social.coves.community.comment/c2", Author: &posts.AuthorView{DID: "did:plc:commenter"}},
					Post:    &posts.PostView{URI: "at://did:plc:author/social.coves.community.postv2/p2", Author: &posts.AuthorView{DID: "did:plc:author"}},
				},
				{
					Comment: &comments.CommentView{URI: "at://did:plc:commenter/social.coves.community.comment/c1", Author: &posts.AuthorView{DID: "did:plc:commenter"}},
					Post:    &posts.PostView{URI: "at://did:plc:author/social.coves.community.postv2/p1", Author: &posts.AuthorView{DID: "did:plc:author"}},
				},
			},
			Cursor: &cursor,
		}}
		rec := runSearchComments(t, svc, searchQuery("q", "rust"), "")

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		var body struct {
			Comments []struct {
				Comment struct {
					URI string `json:"uri"`
				} `json:"comment"`
				Post struct {
					URI string `json:"uri"`
				} `json:"post"`
			} `json:"comments"`
			Cursor *string `json:"cursor"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode response: %v (body: %s)", err, rec.Body.String())
		}
		var got []string
		for _, result := range body.Comments {
			got = append(got, result.Comment.URI+" @ "+result.Post.URI)
		}
		want := []string{
			"at://did:plc:commenter/social.coves.community.comment/c2 @ at://did:plc:author/social.coves.community.postv2/p2",
			"at://did:plc:commenter/social.coves.community.comment/c1 @ at://did:plc:author/social.coves.community.postv2/p1",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("results = %v, want %v", got, want)
		}
		if body.Cursor == nil || *body.Cursor != cursor {
			t.Errorf("cursor = %v, want %q", body.Cursor, cursor)
		}
	})

	t.Run("a nil result list is an empty array with no cursor key", func(t *testing.T) {
		t.Parallel()
		svc := &fakeCommentSearchService{response: &comments.SearchCommentsResponse{}}
		rec := runSearchComments(t, svc, searchQuery("q", "rust"), "")

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode response: %v (body: %s)", err, rec.Body.String())
		}
		if results, ok := envelope["comments"]; !ok || string(results) != "[]" {
			t.Errorf("comments JSON = %s, want [] so clients never receive null", results)
		}
		if cursor, ok := envelope["cursor"]; ok {
			t.Errorf("response contains cursor key %s, want it omitted", cursor)
		}
	})
}
