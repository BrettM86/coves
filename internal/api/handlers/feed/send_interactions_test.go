package feed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"Coves/internal/api/middleware"
	"Coves/internal/core/feedgen"
)

// sendInteractions over a registry built from the real builtin constructors
// and an in-test seen-post writer. No infrastructure. T0.

const (
	commentsHotFeedURI = "at://did:web:instance.test/social.coves.feed.generator/comments-hot"
	interactionSeen    = "social.coves.feed.defs#interactionSeen"
	clickthroughItem   = "social.coves.feed.defs#clickthroughItem"
)

// seenWrite is one StoreSeenPosts call.
type seenWrite struct {
	viewerDID string
	postURIs  []string
}

// recordingSeenWriter records every StoreSeenPosts call it receives.
type recordingSeenWriter struct {
	mu     sync.Mutex
	writes []seenWrite
}

func (w *recordingSeenWriter) StoreSeenPosts(_ context.Context, viewerDID string, postURIs []string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, seenWrite{viewerDID: viewerDID, postURIs: append([]string(nil), postURIs...)})
	return nil
}

func (w *recordingSeenWriter) received() []seenWrite {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]seenWrite(nil), w.writes...)
}

// failingSeenWriter fails every StoreSeenPosts call with err.
type failingSeenWriter struct{ err error }

func (w failingSeenWriter) StoreSeenPosts(context.Context, string, []string) error {
	return w.err
}

// sendInteractionsRegistry registers the four post builtins and one comment
// builtin.
func sendInteractionsRegistry() *feedgen.Registry {
	return feedgen.NewRegistry(testInstanceDID,
		feedgen.HotBuiltin(nil),
		feedgen.NewBuiltin(nil),
		feedgen.TopBuiltin(nil),
		feedgen.DiscoverHotBuiltin(nil),
		feedgen.CommentsHotBuiltin(nil),
	)
}

// postSendInteractions posts body as viewerDID and returns the response.
func postSendInteractions(t *testing.T, writer SeenPostWriter, viewerDID string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.feed.sendInteractions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(middleware.SetTestUserDID(req.Context(), viewerDID))
	NewSendInteractionsHandler(sendInteractionsRegistry(), writer).HandleSendInteractions(rec, req)
	return rec
}

// requireEmptyAcknowledgement requires a 200 whose body is the lexicon-valid
// empty object.
func requireEmptyAcknowledgement(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	requireValidOutput(t, rec, "social.coves.feed.sendInteractions#output")
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not a JSON object: %v (body: %q)", err, rec.Body.String())
	}
	if len(body) != 0 {
		t.Fatalf("body = %s, want {}", rec.Body.String())
	}
}

// requireNothingStored requires that the writer received no call.
func requireNothingStored(t *testing.T, writer *recordingSeenWriter) {
	t.Helper()
	if writes := writer.received(); len(writes) != 0 {
		t.Fatalf("writer received %d StoreSeenPosts calls (%v), want none", len(writes), writes)
	}
}

// seenItems is n interactionSeen events on distinct postv2 URIs.
func seenItems(n int) []map[string]any {
	items := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		items = append(items, map[string]any{
			"item":  fmt.Sprintf("at://did:plc:author/social.coves.community.postv2/p%d", i),
			"event": interactionSeen,
		})
	}
	return items
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	return raw
}

// B1: input validation rejects bad feeds and oversize batches with the
// declared XRPC errors before anything is stored; an empty batch is
// acknowledged.
func TestSendInteractions_Validation(t *testing.T) {
	tests := []struct {
		name       string
		body       map[string]any
		wantStatus int
		wantError  string // "" means the empty acknowledgement
	}{
		{
			name:       "feed missing",
			body:       map[string]any{"interactions": seenItems(1)},
			wantStatus: http.StatusBadRequest,
			wantError:  "InvalidRequest",
		},
		{
			name:       "feed not an at-uri",
			body:       map[string]any{"feed": "discover-hot", "interactions": seenItems(1)},
			wantStatus: http.StatusBadRequest,
			wantError:  "InvalidRequest",
		},
		{
			name:       "feed not a registered generator",
			body:       map[string]any{"feed": unknownFeedURI, "interactions": seenItems(1)},
			wantStatus: http.StatusBadRequest,
			wantError:  "UnknownFeed",
		},
		{
			name:       "feed registered with acceptsInteractions false",
			body:       map[string]any{"feed": commentsHotFeedURI, "interactions": seenItems(1)},
			wantStatus: http.StatusBadRequest,
			wantError:  "InvalidRequest",
		},
		{
			name:       "101 interactions",
			body:       map[string]any{"feed": discoverHotFeedURI, "interactions": seenItems(101)},
			wantStatus: http.StatusBadRequest,
			wantError:  "InvalidRequest",
		},
		{
			name:       "interactions missing",
			body:       map[string]any{"feed": discoverHotFeedURI},
			wantStatus: http.StatusBadRequest,
			wantError:  "InvalidRequest",
		},
		{
			name:       "empty interactions",
			body:       map[string]any{"feed": discoverHotFeedURI, "interactions": []any{}},
			wantStatus: http.StatusOK,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			writer := &recordingSeenWriter{}
			rec := postSendInteractions(t, writer, viewerOneDID, mustJSON(t, tc.body))
			if tc.wantError == "" {
				requireEmptyAcknowledgement(t, rec)
				return
			}
			requireXRPCError(t, rec, tc.wantStatus, tc.wantError)
			requireNothingStored(t, writer)
		})
	}
}

// B2: the body limit is LimitLarge. A full batch of 100 items carrying
// maximum-length feedContext and reqId exceeds LimitMedium and is accepted; a
// body over 1 MiB is refused with 413 before anything is stored.
func TestSendInteractions_BodyLimit(t *testing.T) {
	t.Run("100 items with 2000-byte feedContext and 100-byte reqId", func(t *testing.T) {
		items := seenItems(100)
		for _, item := range items {
			item["feedContext"] = strings.Repeat("c", 2000)
			item["reqId"] = strings.Repeat("r", 100)
		}
		body := mustJSON(t, map[string]any{"feed": discoverHotFeedURI, "interactions": items})
		if len(body) <= 102400 {
			t.Fatalf("fixture body is %d bytes, want more than LimitMedium (102400)", len(body))
		}
		rec := postSendInteractions(t, &recordingSeenWriter{}, viewerOneDID, body)
		requireEmptyAcknowledgement(t, rec)
	})

	t.Run("valid body larger than 1 MiB", func(t *testing.T) {
		body := mustJSON(t, map[string]any{
			"feed":         discoverHotFeedURI,
			"interactions": seenItems(1),
			"padding":      strings.Repeat("p", 1100000),
		})
		writer := &recordingSeenWriter{}
		rec := postSendInteractions(t, writer, viewerOneDID, body)
		requireXRPCError(t, rec, http.StatusRequestEntityTooLarge, "PayloadTooLarge")
		requireNothingStored(t, writer)
	})
}

// B3: only seen and clickthrough events on DID-authority post URIs of at most
// 512 bytes are stored, for the viewer in the request context; everything else
// is accepted and dropped.
func TestSendInteractions_StoresOnlySeenPostItems(t *testing.T) {
	const prefix = "at://did:plc:author/social.coves.community.postv2/"
	item512 := prefix + strings.Repeat("a", 512-len(prefix))
	item513 := prefix + strings.Repeat("b", 513-len(prefix))
	if len(item512) != 512 || len(item513) != 513 {
		t.Fatalf("fixture item lengths = %d and %d, want 512 and 513", len(item512), len(item513))
	}

	interactions := []map[string]any{
		// Stored.
		{"item": "at://did:plc:author/social.coves.community.postv2/seen1", "event": interactionSeen, "feedContext": "ctx", "reqId": "req"},
		{"item": "at://did:plc:author/social.coves.community.postv2/click1", "event": clickthroughItem},
		{"item": "at://did:plc:author/social.coves.community.post/legacy1", "event": interactionSeen},
		{"item": "at://did:web:community.test/social.coves.community.post/legacy2", "event": clickthroughItem},
		{"item": item512, "event": interactionSeen},
		// Dropped.
		{"item": "at://did:plc:author/social.coves.community.postv2/short1", "event": "interactionSeen"},
		{"item": "at://did:plc:author/social.coves.community.postv2/like1", "event": "social.coves.feed.defs#interactionLike"},
		{"item": "at://did:plc:author/social.coves.community.postv2/less1", "event": "social.coves.feed.defs#requestLess"},
		{"item": item513, "event": interactionSeen},
		{"item": "at://author.test/social.coves.community.postv2/handle1", "event": interactionSeen},
		{"item": "at://did:plc:author/social.coves.community.comment/comment1", "event": interactionSeen},
		{"item": "not an at-uri", "event": interactionSeen},
		{"event": interactionSeen},
		{"item": "at://did:plc:author/social.coves.community.postv2/noevent1"},
	}
	writer := &recordingSeenWriter{}
	rec := postSendInteractions(t, writer, viewerTwoDID,
		mustJSON(t, map[string]any{"feed": discoverHotFeedURI, "interactions": interactions}))
	requireEmptyAcknowledgement(t, rec)

	stored := map[string]bool{}
	for _, write := range writer.received() {
		if write.viewerDID != "did:plc:viewertwo" {
			t.Errorf("StoreSeenPosts viewerDID = %q, want did:plc:viewertwo", write.viewerDID)
		}
		for _, uri := range write.postURIs {
			stored[uri] = true
		}
	}
	got := make([]string, 0, len(stored))
	for uri := range stored {
		got = append(got, uri)
	}
	sort.Strings(got)
	want := []string{
		item512,
		"at://did:plc:author/social.coves.community.post/legacy1",
		"at://did:plc:author/social.coves.community.postv2/click1",
		"at://did:plc:author/social.coves.community.postv2/seen1",
		"at://did:web:community.test/social.coves.community.post/legacy2",
	}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stored post URIs = %v, want %v", got, want)
	}
}

// A writer failure answers 500 with an ERROR log that names neither the viewer
// nor a submitted post. A canceled or timed-out request answers the shared
// request-lifecycle errors and is not logged at ERROR.
func TestSendInteractions_WriterErrors(t *testing.T) {
	const submittedURI = "at://did:plc:author/social.coves.community.postv2/p0"
	body := func(t *testing.T) []byte {
		return mustJSON(t, map[string]any{"feed": discoverHotFeedURI, "interactions": seenItems(1)})
	}
	canceledContext := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}

	cases := []struct {
		name        string
		writerErr   error
		baseContext func() context.Context
		wantStatus  int
		wantCode    string
		wantErrLog  bool
	}{
		{"generic error", errors.New("connection reset"), context.Background, http.StatusInternalServerError, "InternalServerError", true},
		{"writer canceled", fmt.Errorf("store seen posts: %w", context.Canceled), context.Background, http.StatusBadRequest, "RequestCanceled", false},
		{"request canceled", errors.New("conn closed"), canceledContext, http.StatusBadRequest, "RequestCanceled", false},
		{"writer deadline", fmt.Errorf("store seen posts: %w", context.DeadlineExceeded), context.Background, http.StatusGatewayTimeout, "Timeout", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(previous) })

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.feed.sendInteractions", bytes.NewReader(body(t)))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(middleware.SetTestUserDID(tc.baseContext(), viewerTwoDID))
			NewSendInteractionsHandler(sendInteractionsRegistry(), failingSeenWriter{err: tc.writerErr}).HandleSendInteractions(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			var response struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatalf("body is not JSON: %v (body: %q)", err, rec.Body.String())
			}
			if response.Error != tc.wantCode {
				t.Errorf("error = %q, want %q", response.Error, tc.wantCode)
			}

			logs := logged.String()
			if got := strings.Contains(logs, "level=ERROR"); got != tc.wantErrLog {
				t.Errorf("ERROR logged = %v, want %v (logs: %q)", got, tc.wantErrLog, logs)
			}
			for _, private := range []string{viewerTwoDID, submittedURI} {
				if strings.Contains(logs, private) {
					t.Errorf("logs contain %q: %q", private, logs)
				}
			}
		})
	}
}
