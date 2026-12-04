package lexicon_test

import (
	"os"
	"path/filepath"
	"testing"

	covesLexicon "Coves/internal/atproto/lexicon"

	indigoLexicon "github.com/bluesky-social/indigo/atproto/lexicon"
	"github.com/stretchr/testify/require"
)

// imagesSchema defines social.coves.embed.images with a main def and a view def,
// the targets the rows below reference (correctly or with a typo).
const imagesSchema = `{
  "lexicon": 1,
  "id": "social.coves.embed.images",
  "defs": {
    "main": {"type": "object", "properties": {"alt": {"type": "string"}}},
    "view": {"type": "object", "properties": {"alt": {"type": "string"}}}
  }
}`

// TestValidateCrossReferences pins that every ref and refs value anywhere in a
// schema tree is resolved against the catalog, rather than a hand-kept list.
func TestValidateCrossReferences(t *testing.T) {
	tests := []struct {
		name        string
		files       map[string]string
		wantErrText string // empty means ValidateCrossReferences must return nil
	}{
		{
			name: "typo'd union ref inside a query output is reported",
			files: map[string]string{
				"social/coves/embed/images.json": imagesSchema,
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
            "embed": {"type": "union", "refs": ["social.coves.embed.images#view", "social.coves.embed.imagez#view"]}
          }
        }
      }
    }
  }
}`,
			},
			wantErrText: "social.coves.embed.imagez#view",
		},
		{
			name: "dangling local ref in a nested object property is reported",
			files: map[string]string{
				"social/coves/feed/defs.json": `{
  "lexicon": 1,
  "id": "social.coves.feed.defs",
  "defs": {
    "thingView": {
      "type": "object",
      "properties": {
        "outer": {
          "type": "object",
          "properties": {
            "inner": {"type": "ref", "ref": "#nope"}
          }
        }
      }
    }
  }
}`,
			},
			wantErrText: "nope",
		},
		{
			name: "dangling ref inside a property named ref is reported",
			files: map[string]string{
				"social/coves/moderation/defs.json": `{
  "lexicon": 1,
  "id": "social.coves.moderation.defs",
  "defs": {
    "actionView": {
      "type": "object",
      "properties": {
        "ref": {"type": "ref", "ref": "#targetOfRefProperty"}
      }
    }
  }
}`,
			},
			wantErrText: "targetOfRefProperty",
		},
		{
			name: "dangling ref inside a property named refs is reported",
			files: map[string]string{
				"social/coves/moderation/defs.json": `{
  "lexicon": 1,
  "id": "social.coves.moderation.defs",
  "defs": {
    "actionView": {
      "type": "object",
      "properties": {
        "refs": {"type": "union", "refs": ["#targetOfRefsProperty"]}
      }
    }
  }
}`,
			},
			wantErrText: "targetOfRefsProperty",
		},
		{
			name: "local, cross-file and bare nsid refs that all resolve pass",
			files: map[string]string{
				"social/coves/embed/images.json": imagesSchema,
				"social/coves/feed/defs.json": `{
  "lexicon": 1,
  "id": "social.coves.feed.defs",
  "defs": {
    "statsView": {"type": "object", "properties": {"count": {"type": "integer"}}},
    "thingView": {
      "type": "object",
      "properties": {
        "stats": {"type": "ref", "ref": "#statsView"},
        "image": {"type": "ref", "ref": "social.coves.embed.images#view"},
        "embed": {"type": "union", "refs": ["social.coves.embed.images", "social.coves.embed.images#view"]}
      }
    }
  }
}`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for relPath, body := range tt.files {
				fullPath := filepath.Join(dir, relPath)
				require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
				require.NoError(t, os.WriteFile(fullPath, []byte(body), 0o644))
			}
			catalog := indigoLexicon.NewBaseCatalog()
			require.NoError(t, catalog.LoadDirectory(dir), "synthetic schemas must load into the catalog")

			err := covesLexicon.ValidateCrossReferences(os.DirFS(dir), catalog)

			if tt.wantErrText == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err, "a dangling ref must fail cross-reference validation")
			require.Contains(t, err.Error(), tt.wantErrText, "the error must name the dangling ref")
		})
	}
}
