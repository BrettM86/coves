package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/handleavailability"

	"github.com/go-chi/chi/v5"
)

// social.coves.actor.checkHandleAvailability seen from the wire, with the REAL
// checker behind the REAL route and only the PDS faked. The fake PDS counts
// every request it receives and records the handle it was asked to resolve,
// so "the PDS was not called" is an observable outcome.

const (
	haServiceDomain   = "coves.social"
	haResolveHandle   = "/xrpc/com.atproto.identity.resolveHandle"
	haQueryPath       = "/xrpc/social.coves.actor.checkHandleAvailability"
	haRegisteredDID   = "did:plc:handleavail7q"
	haRegistered      = "alice.coves.social"
	haClientIP        = "198.51.100.61"
	haSecondClientIP  = "198.51.100.62"
	haNotFoundPDSBody = `{"error":"HandleNotFound","message":"Unable to resolve handle"}`
)

// haFakePDS answers resolveHandle with respond and records each request.
type haFakePDS struct {
	respond func(w http.ResponseWriter, r *http.Request)

	mu      sync.Mutex
	hits    int
	handles []string
	server  *httptest.Server
}

func startHAFakePDS(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) *haFakePDS {
	t.Helper()
	pds := &haFakePDS{respond: respond}
	pds.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pds.mu.Lock()
		pds.hits++
		pds.handles = append(pds.handles, r.URL.Query().Get("handle"))
		pds.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != haResolveHandle {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"MethodNotImplemented"}`))
			return
		}
		pds.respond(w, r)
	}))
	t.Cleanup(pds.server.Close)
	return pds
}

// haRegistry answers like a real PDS that holds exactly haRegistered.
func haRegistry(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("handle") == haRegistered {
		_, _ = w.Write([]byte(`{"did":"` + haRegisteredDID + `"}`))
		return
	}
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(haNotFoundPDSBody))
}

func (p *haFakePDS) hitCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hits
}

func (p *haFakePDS) receivedHandles() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.handles...)
}

func newHARouter(t *testing.T, pds *haFakePDS, client *http.Client) http.Handler {
	t.Helper()
	r := chi.NewRouter()
	RegisterHandleAvailabilityRoute(r, handleavailability.NewChecker(pds.server.URL, haServiceDomain, client))
	return r
}

// haQuery sends the query from clientIP; handle is omitted when nil.
func haQuery(t *testing.T, router http.Handler, handle *string, clientIP string) *httptest.ResponseRecorder {
	t.Helper()
	target := haQueryPath
	if handle != nil {
		target += "?" + url.Values{"handle": {*handle}}.Encode()
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("X-Real-IP", clientIP)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func haDecode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response body is not a JSON object: %v; body = %q", err, rec.Body.String())
	}
	return body
}

func haString(s string) *string { return &s }

func haAssertBody(t *testing.T, got, want map[string]any) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("response body = %v, want exactly %v", got, want)
		return
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("response body = %v, want exactly %v", got, want)
			return
		}
	}
}

// B1: an invalid handle is answered unavailable with the validator's reason
// and never reaches the PDS; a missing handle is a bad request.
func TestCheckHandleAvailability_InvalidHandleNeverReachesPDS(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handle  string
		message string
	}{
		{"reserved name", "admin.coves.social", "this name is reserved"},
		{"too short", "ab.coves.social", "the name before .coves.social must be at least 3 characters"},
		{"community prefix", "c-gaming.coves.social", `handles starting with "c-" are reserved for communities on this instance`},
		{"wrong suffix", "alice.bsky.social", "handle must end in .coves.social"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pds := startHAFakePDS(t, haRegistry)
			router := newHARouter(t, pds, &http.Client{Timeout: 5 * time.Second})

			rec := haQuery(t, router, haString(tc.handle), haClientIP)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			haAssertBody(t, haDecode(t, rec), map[string]any{
				"available": false,
				"reason":    "invalid",
				"message":   tc.message,
			})
			if hits := pds.hitCount(); hits != 0 {
				t.Errorf("PDS received %d requests, want 0: an invalid handle must not be looked up", hits)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		handle *string
	}{
		{"handle omitted", nil},
		{"handle empty", haString("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pds := startHAFakePDS(t, haRegistry)
			router := newHARouter(t, pds, &http.Client{Timeout: 5 * time.Second})

			rec := haQuery(t, router, tc.handle, haClientIP)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
			}
			if got := haDecode(t, rec)["error"]; got != "InvalidRequest" {
				t.Errorf("error = %v, want InvalidRequest", got)
			}
			if hits := pds.hitCount(); hits != 0 {
				t.Errorf("PDS received %d requests, want 0", hits)
			}
		})
	}
}

// B2: the PDS's answer decides taken or available; the PDS is asked for the
// normalized handle.
func TestCheckHandleAvailability_PDSDecidesTakenOrAvailable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		handle string
	}{
		{"registered handle", haRegistered},
		{"registered handle in mixed case", "Alice.Coves.Social"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pds := startHAFakePDS(t, haRegistry)
			router := newHARouter(t, pds, &http.Client{Timeout: 5 * time.Second})

			rec := haQuery(t, router, haString(tc.handle), haClientIP)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			body := haDecode(t, rec)
			if body["available"] != false || body["reason"] != "taken" {
				t.Errorf("response body = %v, want available false with reason taken", body)
			}
			handles := pds.receivedHandles()
			if len(handles) != 1 || handles[0] != haRegistered {
				t.Errorf("PDS was asked to resolve %q, want exactly [%q]", handles, haRegistered)
			}
		})
	}

	t.Run("handle not found", func(t *testing.T) {
		pds := startHAFakePDS(t, haRegistry)
		router := newHARouter(t, pds, &http.Client{Timeout: 5 * time.Second})

		rec := haQuery(t, router, haString("bob.coves.social"), haClientIP)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		haAssertBody(t, haDecode(t, rec), map[string]any{"available": true})
		if hits := pds.hitCount(); hits != 1 {
			t.Errorf("PDS received %d requests, want 1", hits)
		}
	})
}

// B3: any PDS answer other than a DID or HandleNotFound is a server error,
// never "available".
func TestCheckHandleAvailability_PDSFailureIsUpstreamFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond func(w http.ResponseWriter, r *http.Request)
	}{
		{"timeout", func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}},
		{"server error", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"InternalServerError"}`))
		}},
		{"other bad request", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"InvalidRequest","message":"Error: handle must be a valid handle"}`))
		}},
		{"success without did", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}},
		{"success with invalid JSON", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"did":`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pds := startHAFakePDS(t, tc.respond)
			router := newHARouter(t, pds, &http.Client{Timeout: 100 * time.Millisecond})

			rec := haQuery(t, router, haString("bob.coves.social"), haClientIP)

			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
			}
			body := haDecode(t, rec)
			if body["error"] != "UpstreamFailure" {
				t.Errorf("error = %v, want UpstreamFailure", body["error"])
			}
			if _, present := body["available"]; present {
				t.Errorf("response body = %v, must not carry available when the PDS failed", body)
			}
		})
	}
}

// B5: 60 queries per minute per client IP.
func TestCheckHandleAvailability_RateLimitedPerIP(t *testing.T) {
	pds := startHAFakePDS(t, haRegistry)
	router := newHARouter(t, pds, &http.Client{Timeout: 5 * time.Second})
	handle := haString("bob.coves.social")

	for i := 1; i <= 60; i++ {
		if rec := haQuery(t, router, handle, haClientIP); rec.Code != http.StatusOK {
			t.Fatalf("request %d from %s status = %d, want 200; body = %s", i, haClientIP, rec.Code, rec.Body.String())
		}
	}
	if rec := haQuery(t, router, handle, haClientIP); rec.Code != http.StatusTooManyRequests {
		t.Errorf("request 61 from %s status = %d, want 429", haClientIP, rec.Code)
	}
	if rec := haQuery(t, router, handle, haSecondClientIP); rec.Code != http.StatusOK {
		t.Errorf("first request from %s status = %d, want 200: the limit is per IP", haSecondClientIP, rec.Code)
	}
}
