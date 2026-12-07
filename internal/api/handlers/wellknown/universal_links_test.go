package wellknown

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// collectPaths returns every string inside any "paths" entry, at any depth of
// a decoded JSON document.
func collectPaths(t *testing.T, node any) []string {
	t.Helper()
	var out []string
	switch value := node.(type) {
	case map[string]any:
		for key, child := range value {
			if key == "paths" {
				entries, ok := child.([]any)
				require.True(t, ok, "paths must be a JSON array, got %T", child)
				for _, entry := range entries {
					path, ok := entry.(string)
					require.True(t, ok, "paths entry must be a string, got %T", entry)
					out = append(out, path)
				}
				continue
			}
			out = append(out, collectPaths(t, child)...)
		}
	case []any:
		for _, child := range value {
			out = append(out, collectPaths(t, child)...)
		}
	}
	return out
}

// The apple-app-site-association document must no longer claim the removed
// https mobile sign-in callback.
func TestHandleAppleAppSiteAssociation_NoOAuthCallbackPath(t *testing.T) {
	rec := httptest.NewRecorder()
	HandleAppleAppSiteAssociation(rec, httptest.NewRequest(http.MethodGet, "/.well-known/apple-app-site-association", nil))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var document any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &document))
	for _, path := range collectPaths(t, document) {
		assert.False(t, strings.Contains(path, "/app/oauth/callback"), "paths entry %q claims the removed callback", path)
	}
}
