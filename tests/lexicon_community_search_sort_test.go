package tests

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLexiconCommunitySearchSort: community.search declares an optional sort
// parameter, relevance (the default) or popular, and q stays the only
// required parameter.
func TestLexiconCommunitySearchSort(t *testing.T) {
	document := readLexiconJSON(t, filepath.Join(lexiconDir, "social", "coves", "community", "search.json"))
	parameters := lookupDeclaration(t, document, []string{"defs", "main", "parameters"})

	assert.Equal(t, []interface{}{"q"}, parameters["required"], "q must stay the only required parameter")

	sort := lookupDeclaration(t, parameters, []string{"properties", "sort"})
	assert.Equal(t, "string", sort["type"])
	assert.Equal(t, []interface{}{"relevance", "popular"}, sort["knownValues"])
	assert.Equal(t, "relevance", sort["default"])
	require.Contains(t, sort, "maxLength")
	assert.Equal(t, float64(64), sort["maxLength"])
}
