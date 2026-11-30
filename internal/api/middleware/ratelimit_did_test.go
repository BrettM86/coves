package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// B4: the DID limiter keys its budget on the viewer DID in the request
// context, not on the client IP: one viewer's budget follows them across
// addresses, and a second viewer behind the same address has their own.
func TestDIDRateLimiter_BudgetFollowsTheViewerDID(t *testing.T) {
	clock := newTestClock()
	rl := newDIDRateLimiterWithClock("sendInteractions", 30, time.Minute, clock.Now)
	t.Cleanup(rl.Stop)
	handler := rl.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	send := func(viewerDID, clientIP string) int {
		req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.feed.sendInteractions", nil)
		req.Header.Set("X-Real-IP", clientIP)
		req = req.WithContext(SetTestUserDID(req.Context(), viewerDID))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	const (
		viewerA = "did:plc:viewera"
		viewerB = "did:plc:viewerb"
		ipOne   = "10.0.0.1"
		ipTwo   = "10.0.0.2"
	)

	for sent := 1; sent <= 30; sent++ {
		if status := send(viewerA, ipOne); status != http.StatusOK {
			t.Fatalf("viewer A request %d from %s = %d, want 200 (budget 30)", sent, ipOne, status)
		}
	}
	if status := send(viewerA, ipOne); status != http.StatusTooManyRequests {
		t.Errorf("viewer A request 31 from %s = %d, want 429", ipOne, status)
	}
	if status := send(viewerA, ipTwo); status != http.StatusTooManyRequests {
		t.Errorf("exhausted viewer A from a different address %s = %d, want 429: the budget must follow the DID", ipTwo, status)
	}
	if status := send(viewerB, ipOne); status != http.StatusOK {
		t.Errorf("viewer B from viewer A's address %s = %d, want 200: viewer B has its own budget", ipOne, status)
	}

	clock.Advance(time.Minute + time.Second)

	if status := send(viewerA, ipOne); status != http.StatusOK {
		t.Errorf("viewer A after the window = %d, want 200", status)
	}
}
