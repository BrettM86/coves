package emailverification

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	readerTestDID      = "did:plc:emailreadertest"
	readerTestPassword = "admin-password-sentinel-5tr"
	readerTestAddress  = "reader-sentinel-2kd@example.com"
)

// adminReadRequest is one request the fake PDS received.
type adminReadRequest struct {
	method       string
	path         string
	did          string
	user         string
	password     string
	hasBasicAuth bool
}

// startAdminReadPDS answers every request with status and body, and records
// each request.
func startAdminReadPDS(t *testing.T, status int, body string) (*httptest.Server, func() []adminReadRequest) {
	t.Helper()
	var (
		mu       sync.Mutex
		requests []adminReadRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		mu.Lock()
		requests = append(requests, adminReadRequest{
			method:       r.Method,
			path:         r.URL.Path,
			did:          r.URL.Query().Get("did"),
			user:         user,
			password:     password,
			hasBasicAuth: ok,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, func() []adminReadRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]adminReadRequest(nil), requests...)
	}
}

func TestPDSAccountEmailReader_ReadsTheAddressWithTheAdminCredential(t *testing.T) {
	server, requests := startAdminReadPDS(t, http.StatusOK,
		`{"did":"did:plc:emailreadertest","handle":"erin.coves.social","email":"reader-sentinel-2kd@example.com","emailConfirmedAt":"2026-11-30T09:00:00Z","indexedAt":"2026-11-30T09:00:00Z"}`)
	reader := NewPDSAccountEmailReader(server.URL, readerTestPassword, server.Client())

	address, err := reader.AccountEmail(context.Background(), readerTestDID)
	if err != nil {
		t.Fatalf("AccountEmail() error = %v, want nil", err)
	}
	if address != readerTestAddress {
		t.Errorf("AccountEmail() returned the wrong address (len %d), want the account's email", len(address))
	}
	got := requests()
	if len(got) != 1 {
		t.Fatalf("PDS requests = %d, want 1", len(got))
	}
	want := adminReadRequest{
		method:       http.MethodGet,
		path:         "/xrpc/com.atproto.admin.getAccountInfo",
		did:          readerTestDID,
		user:         "admin",
		password:     readerTestPassword,
		hasBasicAuth: true,
	}
	if got[0] != want {
		t.Errorf("request = {method:%s path:%s did:%s user:%s basic:%v password-matches:%v}, want GET getAccountInfo?did=%s with Basic admin:<password>",
			got[0].method, got[0].path, got[0].did, got[0].user, got[0].hasBasicAuth, got[0].password == readerTestPassword, readerTestDID)
	}
}

func TestPDSAccountEmailReader_FailuresReturnErrorsWithoutTheAddress(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"PDS answers 500", http.StatusInternalServerError, `{"error":"InternalServerError","message":"lookup failed for reader-sentinel-2kd@example.com"}`},
		{"PDS answers 404", http.StatusNotFound, `{"error":"NotFound","message":"Account not found"}`},
		{"200 without an email", http.StatusOK, `{"did":"did:plc:emailreadertest","handle":"erin.coves.social"}`},
		{"200 with an empty email", http.StatusOK, `{"did":"did:plc:emailreadertest","handle":"erin.coves.social","email":""}`},
		{"200 with an undecodable body", http.StatusOK, `reader-sentinel-2kd@example.com is not JSON`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, _ := startAdminReadPDS(t, tt.status, tt.body)
			reader := NewPDSAccountEmailReader(server.URL, readerTestPassword, server.Client())

			_, err := reader.AccountEmail(context.Background(), readerTestDID)

			if err == nil {
				t.Fatal("AccountEmail() error = nil, want an error")
			}
			if strings.Contains(err.Error(), readerTestAddress) {
				t.Error("AccountEmail() error text carries the email address")
			}
			if strings.Contains(err.Error(), readerTestPassword) {
				t.Error("AccountEmail() error text carries the admin password")
			}
		})
	}
}
