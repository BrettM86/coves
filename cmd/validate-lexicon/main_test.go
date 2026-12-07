package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bluesky-social/indigo/atproto/lexicon"
	"github.com/stretchr/testify/require"
)

// TestIsRecordSchema pins the coverage-summary rule: only record definitions
// count toward "record types with test data", so object fixtures routed
// through ValidateData cannot inflate the ratio past 100%.
func TestIsRecordSchema(t *testing.T) {
	catalog := lexicon.NewBaseCatalog()
	require.NoError(t, catalog.LoadDirectory("../../internal/atproto/lexicon"),
		"the coverage rule cannot be tested without the repository lexicons")

	require.True(t, isRecordSchema(catalog, "social.coves.community.removal"),
		"a record definition must count toward record coverage")
	require.True(t, isRecordSchema(catalog, "social.coves.community.contentLabel"),
		"the community content label record must count toward record coverage")
	require.False(t, isRecordSchema(catalog, "social.coves.moderation.defs#banView"),
		"an object definition must not count toward record coverage")
	require.False(t, isRecordSchema(catalog, "social.coves.moderation.defs#missing"),
		"an unresolvable ref must not count toward record coverage")
}

// TestValidateCrossReferencesWalksSchemaPath pins that the CLI checks refs found
// in the schema directory itself, so a typo'd union ref in a query output fails.
func TestValidateCrossReferencesWalksSchemaPath(t *testing.T) {
	dir := t.TempDir()
	schemas := map[string]string{
		"social/coves/embed/images.json": `{
  "lexicon": 1,
  "id": "social.coves.embed.images",
  "defs": {
    "view": {"type": "object", "properties": {"alt": {"type": "string"}}}
  }
}`,
		"social/coves/feed/getThing.json": `{
  "lexicon": 1,
  "id": "social.coves.feed.getThing",
  "defs": {
    "main": {
      "type": "query",
      "output": {
        "encoding": "application/json",
        "schema": {
          "type": "object",
          "properties": {
            "embed": {"type": "union", "refs": ["social.coves.embed.imagez#view"]}
          }
        }
      }
    }
  }
}`,
	}
	for relPath, body := range schemas {
		fullPath := filepath.Join(dir, relPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
		require.NoError(t, os.WriteFile(fullPath, []byte(body), 0o644))
	}
	catalog := lexicon.NewBaseCatalog()
	require.NoError(t, catalog.LoadDirectory(dir), "synthetic schemas must load into the catalog")

	err := validateCrossReferences(catalog, dir, false)

	require.Error(t, err, "a typo'd union ref must fail cross-reference validation")
	require.Contains(t, err.Error(), "social.coves.embed.imagez#view", "the error must name the dangling ref")
}
