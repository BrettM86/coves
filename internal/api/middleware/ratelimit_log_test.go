package middleware

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// captureRateLimitLog swaps the default slog logger for a JSON one writing to
// a buffer and returns the decoded "rate limit exceeded" records.
// Not parallel-safe: the default logger is process-global.
func captureRateLimitLog(t *testing.T) func() []map[string]any {
	t.Helper()
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() []map[string]any {
		var records []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(logged.String()), "\n") {
			if line == "" {
				continue
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("decode log line %q: %v", line, err)
			}
			if record["msg"] == "rate limit exceeded" {
				records = append(records, record)
			}
		}
		return records
	}
}

func exhaust(t *testing.T, rl *RateLimiter, viewerDID, clientIP string) {
	t.Helper()
	handler := rl.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for sent := 1; sent <= rl.requests+1; sent++ {
		req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.feed.sendInteractions", nil)
		req.Header.Set("X-Real-IP", clientIP)
		if viewerDID != "" {
			req = req.WithContext(SetTestUserDID(req.Context(), viewerDID))
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if sent == rl.requests+1 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("request %d = %d, want 429", sent, rec.Code)
		}
	}
}

// A DID-keyed limiter's 429 record must not tie the account to its address:
// it carries neither the viewer DID nor the client IP, only which limiter
// refused what.
func TestDIDRateLimiter_RejectLogCarriesNoIdentity(t *testing.T) {
	records := captureRateLimitLog(t)
	rl := newDIDRateLimiterWithClock("sendInteractions", 2, time.Minute, newTestClock().Now)
	t.Cleanup(rl.Stop)

	const viewerDID, clientIP = "did:plc:logviewer", "10.9.8.7"
	exhaust(t, rl, viewerDID, clientIP)

	got := records()
	if len(got) != 1 {
		t.Fatalf("got %d rate-limit records, want 1", len(got))
	}
	line, err := json.Marshal(got[0])
	if err != nil {
		t.Fatalf("re-encode record: %v", err)
	}
	if strings.Contains(string(line), clientIP) {
		t.Errorf("DID-keyed 429 record contains the client IP: %s", line)
	}
	if strings.Contains(string(line), viewerDID) {
		t.Errorf("DID-keyed 429 record contains the viewer DID: %s", line)
	}
	if got[0]["limiter"] != "sendInteractions" || got[0]["path"] != "/xrpc/social.coves.feed.sendInteractions" {
		t.Errorf("DID-keyed 429 record lost limiter or path: %s", line)
	}
}

// An IP-keyed limiter's 429 record names the client IP once, not twice.
func TestRateLimiter_RejectLogNamesTheIPOnce(t *testing.T) {
	records := captureRateLimitLog(t)
	rl := newRateLimiterWithClock("global", 2, time.Minute, newTestClock().Now)
	t.Cleanup(rl.Stop)

	const clientIP = "10.9.8.6"
	exhaust(t, rl, "", clientIP)

	got := records()
	if len(got) != 1 {
		t.Fatalf("got %d rate-limit records, want 1", len(got))
	}
	line, err := json.Marshal(got[0])
	if err != nil {
		t.Fatalf("re-encode record: %v", err)
	}
	if n := strings.Count(string(line), clientIP); n != 1 {
		t.Errorf("IP-keyed 429 record names the client IP %d times, want 1: %s", n, line)
	}
	if got[0]["client_ip"] != clientIP {
		t.Errorf("IP-keyed 429 record client_ip = %v, want %s", got[0]["client_ip"], clientIP)
	}
}
