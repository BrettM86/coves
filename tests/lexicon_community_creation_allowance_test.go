package tests

import (
	"testing"

	"github.com/bluesky-social/indigo/atproto/atdata"
	lexicon "github.com/bluesky-social/indigo/atproto/lexicon"
	"github.com/stretchr/testify/require"
)

// social.coves.community.getCreationAllowance is an authenticated query with
// no parameters. Its output always says whether the viewer may create a
// community, and, when the per-account limit applies, how many creates are
// left and when the next frees up.
func TestCommunityGetCreationAllowanceLexicon_Contract(t *testing.T) {
	const nsid = "social.coves.community.getCreationAllowance"
	catalog := lexicon.NewBaseCatalog()
	require.NoError(t, catalog.LoadDirectory(lexiconDir))

	resolved, err := catalog.Resolve(nsid)
	require.NoError(t, err, "%s lexicon must resolve", nsid)
	query, ok := resolved.Def.(lexicon.SchemaQuery)
	require.Truef(t, ok, "%s must be a query, got %T", nsid, resolved.Def)
	if query.Parameters != nil {
		require.Empty(t, query.Parameters.Properties, "%s takes no parameters", nsid)
	}
	var errorNames []string
	for _, declared := range query.Errors {
		errorNames = append(errorNames, declared.Name)
	}
	// RequireAuth answers an unauthenticated caller with AuthenticationRequired.
	require.Contains(t, errorNames, "AuthenticationRequired")
	require.NotContains(t, errorNames, "AuthRequired")

	require.NotNil(t, query.Output, "%s must declare an output", nsid)
	require.Equal(t, "application/json", query.Output.Encoding)
	require.NotNil(t, query.Output.Schema, "%s output must declare a schema", nsid)
	output, ok := query.Output.Schema.Inner.(lexicon.SchemaObject)
	if !ok {
		ref, isRef := query.Output.Schema.Inner.(lexicon.SchemaRef)
		require.Truef(t, isRef, "%s output must be an object or a ref, got %T", nsid, query.Output.Schema.Inner)
		target := ref.Ref
		if target[0] == '#' {
			target = nsid + target
		}
		referenced, err := catalog.Resolve(target)
		require.NoError(t, err, "resolving %s output reference %s", nsid, target)
		output, ok = referenced.Def.(lexicon.SchemaObject)
		require.Truef(t, ok, "%s output reference must be an object, got %T", nsid, referenced.Def)
	}
	require.Equal(t, []string{"canCreate"}, output.Required, "only canCreate is always present")
	_, isBoolean := output.Properties["canCreate"].Inner.(lexicon.SchemaBoolean)
	require.True(t, isBoolean, "canCreate must be a boolean")
	for _, name := range []string{"limit", "remaining"} {
		_, isInteger := output.Properties[name].Inner.(lexicon.SchemaInteger)
		require.Truef(t, isInteger, "%s must be an integer", name)
	}
	nextAvailableAt, isString := output.Properties["nextAvailableAt"].Inner.(lexicon.SchemaString)
	require.True(t, isString, "nextAvailableAt must be a string")
	require.NotNil(t, nextAvailableAt.Format, "nextAvailableAt must declare a format")
	require.Equal(t, "datetime", *nextAvailableAt.Format)
	require.Len(t, output.Properties, 4, "the output must not expose any other field, such as the instance hourly limit")

	const wrapperID = "test.coves.community.getCreationAllowanceOutput"
	addPreferencesRecord(t, catalog, wrapperID, output)
	for _, test := range []struct {
		name  string
		body  string
		valid bool
	}{
		{"limited viewer", `{"canCreate": true, "limit": 4, "remaining": 0, "nextAvailableAt": "2026-11-27T10:00:00Z"}`, true},
		{"unlimited viewer", `{"canCreate": true}`, true},
		{"nextAvailableAt is not a datetime", `{"canCreate": true, "limit": 4, "remaining": 0, "nextAvailableAt": "tomorrow"}`, false},
		{"canCreate missing", `{"limit": 4, "remaining": 3}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := atdata.UnmarshalJSON([]byte(test.body))
			require.NoError(t, err)
			body["$type"] = wrapperID
			err = lexicon.ValidateRecord(catalog, body, wrapperID, 0)
			if test.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
