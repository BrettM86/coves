package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"Coves/internal/config"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The main identity resolver must honour DID_WEB_HOSTS, as the service-JWT
// directory already does (service_jwt_identity_test.go). In CI the server
// account lives under did:web:coves.social, whose document is served by a
// local front rather than by the real host; a resolver that ignores the
// mapping cannot resolve the instance's own DID there.
func TestBuildIdentity_MainResolverHonoursDIDWebHosts(t *testing.T) {
	const (
		mappedHost = "example.test"
		mappedDID  = "did:web:" + mappedHost
		// The fixture's PDS endpoint is the value read back through the
		// resolver: it can only come from this server's document.
		fixturePDSEndpoint = "https://pds.example.invalid"
	)

	var (
		mu       sync.Mutex
		requests []struct{ host, path string }
	)
	documentServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, struct{ host, path string }{r.Host, r.URL.Path})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		// No alsoKnownAs: a declared handle would be verified over the network,
		// which would leave the machine.
		_, _ = w.Write([]byte(`{"id":"` + mappedDID + `","service":[{"id":"#atproto_pds",` +
			`"type":"AtprotoPersonalDataServer","serviceEndpoint":"` + fixturePDSEndpoint + `"}]}`))
	}))
	t.Cleanup(documentServer.Close)

	config.ClearEnvForTest(t)
	t.Setenv("IS_DEV_ENV", "true")
	t.Setenv("DATABASE_URL", "postgres://unused.invalid/unused")
	t.Setenv("IMAGE_PROXY_ENABLED", "false")
	t.Setenv("TELEGRAM_ALERTS_ENABLED", "")
	t.Setenv("TELEGRAM_ALERT_REASONS", "")
	cfg, err := config.Load()
	require.NoError(t, err)
	cfg.Identity.DIDWebHosts = map[string]string{mappedHost: documentServer.Listener.Addr().String()}

	// The identity cache read fails against this database, so resolution
	// falls through to the network.
	db := sql.OpenDB(&unreachableDatabaseConnector{})
	t.Cleanup(func() { assert.NoError(t, db.Close()) })

	app, err := buildApplication(context.Background(), cfg, db, db, db, db, credentialciphertest.Fixed())
	require.NoError(t, err)
	t.Cleanup(app.Close)

	document, err := app.identityResolver.ResolveDID(context.Background(), mappedDID)

	require.NoErrorf(t, err, "the main resolver could not resolve %s with DID_WEB_HOSTS mapping %s to %s; "+
		"it must fetch the document from the mapped address", mappedDID, mappedHost, documentServer.Listener.Addr())
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, requests, "the mapped document server was never reached")
	assert.Equal(t, mappedHost, requests[0].host, "the rewritten request must keep the did:web host in its Host header")
	assert.Equal(t, "/.well-known/did.json", requests[0].path)
	require.NotNil(t, document)
	assert.Equal(t, mappedDID, document.DID)
	var pdsEndpoints []string
	for _, service := range document.Service {
		pdsEndpoints = append(pdsEndpoints, service.ServiceEndpoint)
	}
	assert.Equal(t, []string{fixturePDSEndpoint}, pdsEndpoints, "the resolved document's PDS endpoint must be the mapped server's")
}
