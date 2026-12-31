package tests

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"Coves/internal/validation"

	"github.com/bluesky-social/indigo/atproto/atdata"
	lexicon "github.com/bluesky-social/indigo/atproto/lexicon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Literal values shared by the saves contract cases. saveVersion is opaque,
// bounded at 4096 UTF-8 bytes; "€" is three bytes.
const (
	savesPostURI    = "at://did:plc:aaaaaaaaaaaaaaaaaaaaaaaa/social.coves.community.postv2/3k7a3dmb5bk2c"
	savesCommentURI = "at://did:plc:bbbbbbbbbbbbbbbbbbbbbbbb/social.coves.community.comment/3k7a3dmb5bk2d"
	savesLegacyURI  = "at://did:plc:cccccccccccccccccccccccc/social.coves.community.post/3k7a3dmb5bk2e"
	savesCID        = "bafyreigj3fwnwjuzr35k2kuzmb5dixxczrzjhqkr5srlqplsh6gq3bj3si"

	// Enriched views; both also validate as the current post and comment views.
	savesPostView    = `{"uri":"` + savesPostURI + `","cid":"` + savesCID + `","author":{"did":"did:plc:aaaaaaaaaaaaaaaaaaaaaaaa","handle":"alice.test"},"record":{"$type":"social.coves.community.postv2","community":"did:plc:dddddddddddddddddddddddd","content":"Saved post","createdAt":"2026-12-01T00:00:00Z"},"community":{"did":"did:plc:dddddddddddddddddddddddd","name":"example"},"createdAt":"2026-12-01T00:00:00Z","indexedAt":"2026-12-01T00:00:01Z","viewer":{"saved":true,"saveVersion":"version-1"}}`
	savesCommentView = `{"uri":"` + savesCommentURI + `","cid":"` + savesCID + `","author":{"did":"did:plc:bbbbbbbbbbbbbbbbbbbbbbbb","handle":"bob.test"},"post":{"uri":"` + savesPostURI + `","cid":"` + savesCID + `"},"createdAt":"2026-12-02T00:00:00Z","indexedAt":"2026-12-02T00:00:01Z","stats":{"upvotes":1,"downvotes":0,"score":1,"replyCount":0},"viewer":{"saved":true,"saveVersion":"version-2"}}`
)

var (
	savesVersion4096 = strings.Repeat("€", 1365) + "a"
	savesVersion4097 = strings.Repeat("€", 1365) + "ab"
)

// savesJSON decodes a literal JSON fixture into the atproto data model.
func savesJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	data, err := atdata.UnmarshalJSON([]byte(raw))
	require.NoError(t, err, "fixture must be valid JSON: %s", raw)
	return data
}

func savesQuote(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// validateEndpointBody validates data against the named object an endpoint's
// main input or output schema refers to. Procedures carry input and output;
// queries carry output only.
func validateEndpointBody(t *testing.T, catalog *lexicon.BaseCatalog, nsid, bodyName string, data map[string]any) error {
	t.Helper()
	return validation.ValidateData(catalog, data, endpointBodyRef(t, catalog, nsid, bodyName), 0)
}

func endpointBodyRef(t *testing.T, catalog *lexicon.BaseCatalog, nsid, bodyName string) string {
	t.Helper()
	schema, err := catalog.Resolve(nsid)
	require.NoError(t, err, "%s must resolve", nsid)
	var declared *lexicon.SchemaBody
	if bodyName == "query output" {
		query, ok := schema.Def.(lexicon.SchemaQuery)
		require.True(t, ok, "%s must be a query, got %T", nsid, schema.Def)
		declared = query.Output
	} else {
		procedure, ok := schema.Def.(lexicon.SchemaProcedure)
		require.True(t, ok, "%s must be a procedure, got %T", nsid, schema.Def)
		declared = procedure.Output
		if bodyName == "input" {
			declared = procedure.Input
		}
	}
	require.NotNil(t, declared, "%s declares no %s", nsid, bodyName)
	require.NotNil(t, declared.Schema, "%s %s has no schema", nsid, bodyName)
	ref, ok := declared.Schema.Inner.(lexicon.SchemaRef)
	require.True(t, ok, "%s %s must ref a named object, got %T", nsid, bodyName, declared.Schema.Inner)
	target := ref.Ref
	if strings.HasPrefix(target, "#") {
		target = nsid + target
	}
	return target
}

// validateWrappedObject registers object once as a test-local record and
// validates data against it. Indigo validates records, not query parameters.
func validateWrappedObject(t *testing.T, catalog *lexicon.BaseCatalog, recordID string, object lexicon.SchemaObject, data map[string]any) error {
	t.Helper()
	if _, err := catalog.Resolve(recordID); err != nil {
		require.NoError(t, catalog.AddSchemaFile(lexicon.SchemaFile{
			Lexicon: 1,
			ID:      recordID,
			Defs: map[string]lexicon.SchemaDef{
				"main": {Inner: lexicon.SchemaRecord{Type: "record", Key: "any", Record: object}},
			},
		}), "wrapping %s for record validation", recordID)
	}
	record := make(map[string]any, len(data)+1)
	for key, value := range data {
		record[key] = value
	}
	record["$type"] = recordID
	return lexicon.ValidateRecord(catalog, record, recordID, 0)
}

// TestSavesSpaceDeclaration checks the resolved personal Space type through its
// JSON form, independent of the Go type that holds it. Personal policy, owner
// authority and writer are enforced at runtime.
func TestSavesSpaceDeclaration(t *testing.T) {
	catalog := loadFixtureCatalog(t)
	schema, err := catalog.Resolve("social.coves.feed.saves")
	require.NoError(t, err)
	encoded, err := json.Marshal(schema.Def)
	require.NoError(t, err)
	var space struct {
		Type        string   `json:"type"`
		Key         string   `json:"key"`
		Collections []string `json:"collections"`
	}
	require.NoError(t, json.Unmarshal(encoded, &space))
	require.Equal(t, "space", space.Type)
	require.Equal(t, "literal:self", space.Key)
	require.Equal(t, []string{"social.coves.feed.bookmark"}, space.Collections)
}

// TestSavesBookmarkRecord validates bookmark payloads. DID authority, fresh
// keys, immutability and forbidden snapshot content are runtime checks.
func TestSavesBookmarkRecord(t *testing.T) {
	catalog := loadFixtureCatalog(t)
	require.Equal(t, "tid", resolveRecordSchema(t, catalog, "social.coves.feed.bookmark").Key)

	tests := []struct {
		name    string
		record  string
		wantErr bool
	}{
		{name: "post subject", record: `{"$type":"social.coves.feed.bookmark","subject":"` + savesPostURI + `","createdAt":"2026-12-23T10:00:00.000Z"}`},
		{name: "comment subject", record: `{"$type":"social.coves.feed.bookmark","subject":"` + savesCommentURI + `","createdAt":"2026-12-23T10:00:00Z"}`},
		{name: "missing subject", record: `{"$type":"social.coves.feed.bookmark","createdAt":"2026-12-23T10:00:00Z"}`, wantErr: true},
		{name: "missing createdAt", record: `{"$type":"social.coves.feed.bookmark","subject":"` + savesPostURI + `"}`, wantErr: true},
		{name: "strongRef subject", record: `{"$type":"social.coves.feed.bookmark","subject":{"uri":"` + savesPostURI + `","cid":"` + savesCID + `"},"createdAt":"2026-12-23T10:00:00Z"}`, wantErr: true},
		{name: "web URL subject", record: `{"$type":"social.coves.feed.bookmark","subject":"https://example.test/p/1","createdAt":"2026-12-23T10:00:00Z"}`, wantErr: true},
		{name: "non-datetime createdAt", record: `{"$type":"social.coves.feed.bookmark","subject":"` + savesPostURI + `","createdAt":"yesterday"}`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validation.ValidateData(catalog, savesJSON(t, tc.record), "social.coves.feed.bookmark", 0)
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
		})
	}
}

// Validation permits undeclared fields, so successful exchanges alone cannot
// distinguish removal of requestId from making it optional.
func TestSavesActionInputs(t *testing.T) {
	catalog := loadFixtureCatalog(t)
	_, err := catalog.Resolve("social.coves.feed.bookmark#requestId")
	assert.Error(t, err, "obsolete requestId definition still resolves")
	for _, tc := range []struct {
		nsid   string
		fields []string
	}{
		{"social.coves.feed.bookmark.create", []string{"subject"}},
		{"social.coves.feed.bookmark.delete", []string{"subject", "saveVersion"}},
	} {
		t.Run(tc.nsid, func(t *testing.T) {
			schema, err := catalog.Resolve(endpointBodyRef(t, catalog, tc.nsid, "input"))
			require.NoError(t, err)
			input, ok := schema.Def.(lexicon.SchemaObject)
			require.True(t, ok, "expected input object, got %T", schema.Def)
			assert.ElementsMatch(t, tc.fields, slices.Collect(maps.Keys(input.Properties)))
			assert.ElementsMatch(t, tc.fields, input.Required)
		})
	}
}

// TestSavesEndpointExchanges validates representative owner exchanges through
// each endpoint's declared input and output bodies.
func TestSavesEndpointExchanges(t *testing.T) {
	catalog := loadFixtureCatalog(t)

	const (
		create   = "social.coves.feed.bookmark.create"
		remove   = "social.coves.feed.bookmark.delete"
		getSaved = "social.coves.actor.getSaved"
		ready    = `"syncState":"ready"`
	)
	savedPost := `{"subject":"` + savesPostURI + `","savedAt":"2026-12-23T10:00:00Z","saveVersion":"version-1","view":{"$type":"social.coves.actor.getSaved#savedPost","post":` + savesPostView + `}}`
	savedComment := `{"subject":"` + savesCommentURI + `","savedAt":"2026-12-22T10:00:00Z","saveVersion":"version-2","view":{"$type":"social.coves.actor.getSaved#savedComment","comment":` + savesCommentView + `,"root":` + savesPostView + `}}`
	unavailableLegacy := `{"subject":"` + savesLegacyURI + `","savedAt":"2026-12-21T10:00:00Z","saveVersion":"version-3","view":{"$type":"social.coves.actor.getSaved#unavailableItem"}}`
	unavailableItem := `{"$type":"social.coves.actor.getSaved#unavailableItem"}`

	tests := []struct {
		name    string
		nsid    string
		body    string
		data    string
		wantErr bool
	}{
		{name: "create request", nsid: create, body: "input", data: `{"subject":"` + savesPostURI + `"}`},
		{name: "create missing subject", nsid: create, body: "input", data: `{}`, wantErr: true},
		{name: "create web URL subject", nsid: create, body: "input", data: `{"subject":"https://example.test/p/1"}`, wantErr: true},
		{name: "saved page with every variant", nsid: getSaved, body: "query output", data: `{"items":[` + savedPost + `,` + savedComment + `,` + unavailableLegacy + `],` + ready + `,"cursor":"opaque-cursor"}`},
		{name: "syncing empty page", nsid: getSaved, body: "query output", data: `{"items":[],"syncState":"syncing"}`},
		{name: "delayed page", nsid: getSaved, body: "query output", data: `{"items":[` + savedPost + `],"syncState":"delayed"}`},
		{name: "partial import with reason and retry", nsid: getSaved, body: "query output", data: `{"items":[` + unavailableLegacy + `],"syncState":"failed","reason":"invalid-records","retryable":true}`},
		{name: "page missing sync state", nsid: getSaved, body: "query output", data: `{"items":[]}`, wantErr: true},
		{name: "page missing items", nsid: getSaved, body: "query output", data: `{` + ready + `}`, wantErr: true},
		{name: "unknown sync state", nsid: getSaved, body: "query output", data: `{"items":[],"syncState":"broken"}`, wantErr: true},
		{name: "retry not boolean", nsid: getSaved, body: "query output", data: `{"items":[],"syncState":"failed","retryable":"yes"}`, wantErr: true},
		{name: "item missing version", nsid: getSaved, body: "query output", data: `{"items":[{"subject":"` + savesPostURI + `","savedAt":"2026-12-23T10:00:00Z","view":` + unavailableItem + `}],` + ready + `}`, wantErr: true},
		{name: "item missing saved time", nsid: getSaved, body: "query output", data: `{"items":[{"subject":"` + savesPostURI + `","saveVersion":"version-1","view":` + unavailableItem + `}],` + ready + `}`, wantErr: true},
		{name: "item version at 4097 bytes", nsid: getSaved, body: "query output", data: `{"items":[{"subject":"` + savesPostURI + `","savedAt":"2026-12-23T10:00:00Z","saveVersion":` + savesQuote(savesVersion4097) + `,"view":` + unavailableItem + `}],` + ready + `}`, wantErr: true},
		{name: "comment without root", nsid: getSaved, body: "query output", data: `{"items":[{"subject":"` + savesCommentURI + `","savedAt":"2026-12-22T10:00:00Z","saveVersion":"version-2","view":{"$type":"social.coves.actor.getSaved#savedComment","comment":` + savesCommentView + `}}],` + ready + `}`, wantErr: true},
	}
	// Both confirmations and the observed Unsave input carry the same pair.
	for _, exchange := range []struct{ nsid, body string }{{create, "output"}, {remove, "input"}, {remove, "output"}} {
		t.Run(exchange.nsid+"/"+exchange.body, func(t *testing.T) {
			validate := func(raw string) error {
				return validateEndpointBody(t, catalog, exchange.nsid, exchange.body, savesJSON(t, raw))
			}
			const prefix = `{"subject":"` + savesPostURI + `","saveVersion":`
			require.NoError(t, validate(prefix+`"v"}`))
			require.NoError(t, validate(prefix+savesQuote(savesVersion4096)+`}`))
			require.Error(t, validate(`{"saveVersion":"v"}`))
			require.Error(t, validate(`{"subject":"https://example.test/p/1","saveVersion":"v"}`))
			require.Error(t, validate(`{"subject":"`+savesPostURI+`"}`))
			require.Error(t, validate(prefix+`1}`))
			require.Error(t, validate(prefix+`""}`))
			require.Error(t, validate(prefix+savesQuote(savesVersion4097)+`}`))
		})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateEndpointBody(t, catalog, tc.nsid, tc.body, savesJSON(t, tc.data))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestSavesGetSavedParameters validates the owner-only query's filter and
// page-size parameters. The owner comes from the session, never a parameter.
func TestSavesGetSavedParameters(t *testing.T) {
	catalog := loadFixtureCatalog(t)
	schema, err := catalog.Resolve("social.coves.actor.getSaved")
	require.NoError(t, err)
	query, ok := schema.Def.(lexicon.SchemaQuery)
	require.True(t, ok, "getSaved must be a query, got %T", schema.Def)
	require.NotNil(t, query.Parameters)
	require.NotContains(t, query.Parameters.Properties, "actor")
	params := lexicon.SchemaObject{Type: "object", Properties: query.Parameters.Properties, Required: query.Parameters.Required}

	tests := []struct {
		name    string
		data    map[string]any
		wantErr bool
	}{
		{name: "defaults", data: map[string]any{}},
		{name: "all", data: map[string]any{"filter": "all"}},
		{name: "posts", data: map[string]any{"filter": "posts", "limit": int64(1)}},
		{name: "comments", data: map[string]any{"filter": "comments", "limit": int64(100), "cursor": "opaque-cursor"}},
		{name: "unknown filter", data: map[string]any{"filter": "votes"}, wantErr: true},
		{name: "limit 0", data: map[string]any{"limit": int64(0)}, wantErr: true},
		{name: "limit 101", data: map[string]any{"limit": int64(101)}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWrappedObject(t, catalog, "test.social.coves.actor.getSaved.parameters", params, tc.data)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestSavesEndpointErrors checks that each method names the outcomes clients
// must tell apart: missing consent, unsupported provider, invalid input, stale
// version, temporary failure and unknown outcome.
func TestSavesEndpointErrors(t *testing.T) {
	catalog := loadFixtureCatalog(t)
	tests := []struct {
		nsid string
		want []string
	}{
		{nsid: "social.coves.feed.bookmark.create", want: []string{"ConsentRequired", "UnsupportedProvider", "InvalidRequest", "InvalidSubject", "TemporarilyUnavailable", "OutcomeUnknown"}},
		{nsid: "social.coves.feed.bookmark.delete", want: []string{"ConsentRequired", "UnsupportedProvider", "InvalidRequest", "InvalidSubject", "StaleVersion", "TemporarilyUnavailable", "OutcomeUnknown"}},
		{nsid: "social.coves.actor.getSaved", want: []string{"ConsentRequired", "UnsupportedProvider", "InvalidRequest", "InvalidCursor", "TemporarilyUnavailable"}},
	}
	for _, tc := range tests {
		t.Run(tc.nsid, func(t *testing.T) {
			schema, err := catalog.Resolve(tc.nsid)
			require.NoError(t, err)
			var declared []lexicon.SchemaError
			switch def := schema.Def.(type) {
			case lexicon.SchemaProcedure:
				declared = def.Errors
				metadata, err := json.Marshal(def)
				require.NoError(t, err)
				assert.NotRegexp(t, `(?i)request[ _-]?id`, string(metadata))
			case lexicon.SchemaQuery:
				declared = def.Errors
			default:
				t.Fatalf("%s must be a procedure or query, got %T", tc.nsid, schema.Def)
			}
			names := make([]string, 0, len(declared))
			_, isProcedure := schema.Def.(lexicon.SchemaProcedure)
			for _, declaredError := range declared {
				names = append(names, declaredError.Name)
				switch {
				case isProcedure && declaredError.Name == "TemporarilyUnavailable":
					require.NotNil(t, declaredError.Description)
					assert.Regexp(t, `(?i)not attempted|unattempted|definitely failed|definite failure`, *declaredError.Description)
				case declaredError.Name == "OutcomeUnknown":
					require.NotNil(t, declaredError.Description)
					guidance := strings.ToLower(*declaredError.Description)
					assert.Contains(t, guidance, "refresh")
					assert.Regexp(t, `(never|do not|must not|don't) (automatically )?(retry|replay|resend|resubmit)`, guidance)
					switch tc.nsid {
					case "social.coves.feed.bookmark.delete":
						assert.Regexp(t, `partial|incomplete`, guidance)
						assert.Regexp(t, `unconfirmed|not confirmed|cannot confirm`, guidance)
					case "social.coves.feed.bookmark.create":
						assert.Regexp(t, `(may|might|could) have (been written|completed|succeeded)|uncertain|unconfirmed|unknown`, guidance)
					}
				}
			}
			if isProcedure {
				assert.NotContains(t, names, "RequestConflict")
				assert.Equal(t, tc.nsid == "social.coves.feed.bookmark.delete", slices.Contains(names, "StaleVersion"))
			}
			require.Subset(t, names, tc.want)
		})
	}
}

// TestSavesViewerStateCompatibility checks that pre-existing post and comment
// viewer states still validate and that the optional saved and saveVersion
// additions are typed and bounded.
func TestSavesViewerStateCompatibility(t *testing.T) {
	catalog := loadFixtureCatalog(t)
	const (
		post    = "social.coves.community.post.defs#viewerState"
		comment = "social.coves.community.comment.defs#commentViewerState"
		voteURI = "at://did:plc:aaaaaaaaaaaaaaaaaaaaaaaa/social.coves.feed.vote/3k7a3dmb5bk2c"
	)

	tests := []struct {
		name    string
		ref     string
		data    string
		wantErr bool
	}{
		{name: "post existing state", ref: post, data: `{"vote":"up","voteUri":"` + voteURI + `","communityModeration":["remove"]}`},
		{name: "post known unsaved", ref: post, data: `{"saved":false}`},
		{name: "post saved with version", ref: post, data: `{"vote":"up","voteUri":"` + voteURI + `","saved":true,"saveVersion":"version-1"}`},
		{name: "post version at 4096 bytes", ref: post, data: `{"saved":true,"saveVersion":` + savesQuote(savesVersion4096) + `}`},
		{name: "post numeric version", ref: post, data: `{"saved":true,"saveVersion":42}`, wantErr: true},
		{name: "post version at 4097 bytes", ref: post, data: `{"saved":true,"saveVersion":` + savesQuote(savesVersion4097) + `}`, wantErr: true},
		{name: "post view with saved viewer", ref: "social.coves.community.post.defs#postView", data: savesPostView},
		{name: "comment view with saved viewer", ref: "social.coves.community.comment.defs#commentView", data: savesCommentView},
		{name: "comment existing state", ref: comment, data: `{"vote":"up","voteUri":"` + voteURI + `","moderation":["remove"]}`},
		{name: "comment known unsaved", ref: comment, data: `{"saved":false}`},
		{name: "comment saved with version", ref: comment, data: `{"vote":"down","voteUri":"` + voteURI + `","saved":true,"saveVersion":"version-2"}`},
		{name: "comment string saved", ref: comment, data: `{"saved":"yes"}`, wantErr: true},
		{name: "comment numeric version", ref: comment, data: `{"saved":true,"saveVersion":42}`, wantErr: true},
		{name: "comment version at 4097 bytes", ref: comment, data: `{"saved":true,"saveVersion":` + savesQuote(savesVersion4097) + `}`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validation.ValidateData(catalog, savesJSON(t, tc.data), tc.ref, 0)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}
