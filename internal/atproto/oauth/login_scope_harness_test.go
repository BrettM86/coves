package oauth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scopeLoginFixture is the in-process authorization server the login-scope
// tests drive.
//
// Every host (the account's PDS, the authorization server, and an https://
// server identifier) lands on one TLS listener; each host is answered as its
// own authorization server issuer, and the PDS's protected-resource document
// names https://example.com. No public DNS: hostnames resolve through the
// guarded transports' resolver seam.
type scopeLoginFixture struct {
	Client    *OAuthClient
	Handler   *OAuthHandler
	Directory *identity.MockDirectory
	store     *webFlowRecordingStore
	parScopes []string
	parHints  []string
}

// newScopeLoginFixture builds a production-shaped (DevMode off) OAuth client
// and handler with base scopes "atproto transition:generic".
func newScopeLoginFixture(t *testing.T) *scopeLoginFixture {
	t.Helper()
	fixture := &scopeLoginFixture{Directory: identity.NewMockDirectory()}

	server, _ := newOAuthFlowServer(t)
	original := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"resource":%q,"authorization_servers":["https://example.com"]}`, "https://"+r.Host)
		case "/.well-known/oauth-authorization-server":
			recorder := httptest.NewRecorder()
			original.ServeHTTP(recorder, r)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(strings.ReplaceAll(recorder.Body.String(), "https://example.com", "https://"+r.Host)))
		case "/par":
			if !assert.NoError(t, r.ParseForm()) {
				http.Error(w, "invalid fixture PAR form", http.StatusBadRequest)
				return
			}
			fixture.parScopes = append(fixture.parScopes, r.Form.Get("scope"))
			fixture.parHints = append(fixture.parHints, r.Form.Get("login_hint"))
			original.ServeHTTP(w, r)
		default:
			original.ServeHTTP(w, r)
		}
	})

	config := guardTestConfig("https://plc.example.invalid", true)
	config.Scopes = []string{"atproto", "transition:generic"}
	store := &webFlowRecordingStore{fakeMobileAuthStore: newFakeMobileAuthStore(), bindings: make(map[string]WebOAuthData)}
	wrapped := NewMobileAwareStoreWrapper(store)
	client, err := NewOAuthClient(config, wrapped, resolvesTo(t, "127.0.0.1")) // coves:allow-host-literal: in-process TLS fixture
	require.NoError(t, err)
	for _, guarded := range []*http.Client{client.ClientApp.Resolver.Client, client.ClientApp.Client} {
		routeGuardedClientToTLSServer(t, guarded, server)
		// The listener's certificate names example.com; verify every routed
		// host against that name so pds.coves.me / coves.me can be served.
		guarded.Transport.(*ssrfSafeTransport).base.TLSClientConfig.ServerName = "example.com"
	}
	client.ClientApp.Dir = fixture.Directory
	fixture.store = store
	fixture.Client = client
	fixture.Handler = NewOAuthHandler(client, wrapped)
	return fixture
}

// AddAccount registers an account whose DID document advertises pdsURL.
func (f *scopeLoginFixture) AddAccount(did, handle, pdsURL string) {
	f.Directory.Insert(identity.Identity{
		DID:      syntax.DID(did),
		Handle:   syntax.Handle(handle),
		Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: pdsURL}},
	})
}

// PARScopes returns each PAR request's `scope` form value split into its
// space-separated scopes, in request order.
func (f *scopeLoginFixture) PARScopes() [][]string {
	out := make([][]string, 0, len(f.parScopes))
	for _, scope := range f.parScopes {
		out = append(out, strings.Fields(scope))
	}
	return out
}

// PARLoginHints returns each PAR request's `login_hint` form value (empty when
// absent), in request order.
func (f *scopeLoginFixture) PARLoginHints() []string {
	return append([]string(nil), f.parHints...)
}

// SavedAccountDIDs returns the AccountDID of each saved auth request (empty
// when unset), in save order.
func (f *scopeLoginFixture) SavedAccountDIDs(t *testing.T) []string {
	t.Helper()
	out := make([]string, 0, len(f.store.states))
	for _, state := range f.store.states {
		info, err := f.store.ClientAuthStore.GetAuthRequestInfo(context.Background(), state)
		require.NoError(t, err)
		if info.AccountDID == nil {
			out = append(out, "")
			continue
		}
		out = append(out, info.AccountDID.String())
	}
	return out
}
