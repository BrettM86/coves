package postgres

import (
	"math"
	"testing"

	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const actorSearchCursorSecret = "actor-search-cursor-secret"

func TestActorSearchCursor_RoundTripsTheKeyExactly(t *testing.T) {
	scope := actorSearchScope{Query: "alice"}
	tests := []struct {
		name string
		key  actorSearchCursorKey
	}{
		{name: "native row with similarity 0.1", key: actorSearchCursorKey{Tier: 2, Native: true, Similarity: float32(0.1), Handle: "alice.coves.social", DID: "did:plc:alice"}},
		{name: "bridged row with similarity one third", key: actorSearchCursorKey{Tier: 3, Native: false, Similarity: float32(1) / 3, Handle: "al-ice.lemmy.world.tdpl.io", DID: "did:plc:bridged"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cursor := encodeActorSearchCursor(actorSearchCursorSecret, scope, test.key)
			require.NotEmpty(t, cursor, "encoding must mint a cursor")

			decoded, err := decodeActorSearchCursor(actorSearchCursorSecret, scope, cursor)

			require.NoError(t, err)
			assert.Equal(t, test.key.Tier, decoded.Tier)
			assert.Equal(t, test.key.Native, decoded.Native)
			assert.Equal(t, test.key.Handle, decoded.Handle)
			assert.Equal(t, test.key.DID, decoded.DID)
			assert.Equal(t, math.Float32bits(test.key.Similarity), math.Float32bits(decoded.Similarity),
				"Similarity = %v, want %v bit for bit: the page predicate compares the exact float4 similarity", decoded.Similarity, test.key.Similarity)
		})
	}
}

func TestActorSearchCursor_RejectsAnotherScopeOrATamperedCursor(t *testing.T) {
	minted := actorSearchScope{Query: "alice"}
	key := actorSearchCursorKey{Tier: 2, Native: true, Similarity: float32(0.1), Handle: "alice.coves.social", DID: "did:plc:alice"}
	cursor := encodeActorSearchCursor(actorSearchCursorSecret, minted, key)
	require.NotEmpty(t, cursor, "encoding must mint a cursor")
	require.GreaterOrEqual(t, len(cursor), 8, "the cursor must be long enough to tamper with")

	tests := []struct {
		name   string
		secret string
		scope  actorSearchScope
		cursor string
	}{
		{name: "another query", secret: actorSearchCursorSecret, scope: actorSearchScope{Query: "bob"}, cursor: cursor},
		{name: "another secret", secret: "another-secret", scope: minted, cursor: cursor},
		// mutateCursorAt (comment_search_cursor_test.go) keeps the cursor well
		// formed: the first character carries payload bytes, one five from
		// the end lies in the signature.
		{name: "modified payload", secret: actorSearchCursorSecret, scope: minted, cursor: mutateCursorAt(cursor, 0)},
		{name: "flipped signature byte", secret: actorSearchCursorSecret, scope: minted, cursor: mutateCursorAt(cursor, len(cursor)-5)},
		{name: "not base64", secret: actorSearchCursorSecret, scope: minted, cursor: "not-base64%%"},
		{name: "empty", secret: actorSearchCursorSecret, scope: minted, cursor: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := decodeActorSearchCursor(test.secret, test.scope, test.cursor)

			assert.ErrorIs(t, err, users.ErrInvalidCursor)
		})
	}
}
