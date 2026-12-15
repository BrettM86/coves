package postgres

import (
	"math"
	"testing"
	"time"

	"Coves/internal/core/comments"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const commentSearchCursorSecret = "comment-search-cursor-secret"

// commentSearchCursorFixtureKey has a microsecond timestamp and a rank that
// float32 cannot represent exactly, so a lossy codec cannot round-trip it.
var commentSearchCursorFixtureKey = commentSearchCursorKey{
	CreatedAt: time.Date(2026, 12, 1, 10, 20, 30, 123456000, time.UTC),
	URI:       "at://did:plc:commenter/social.coves.community.comment/3k7a3dmb5bk2c",
	Score:     -7,
	Rank:      float32(0.1),
}

// mutateCursorAt replaces the cursor character at index with another
// character of the base64 and hex alphabets, so the result is still well
// formed but carries different bytes there.
func mutateCursorAt(cursor string, index int) string {
	replacement := byte('A')
	if cursor[index] == 'A' {
		replacement = 'B'
	}
	mutated := []byte(cursor)
	mutated[index] = replacement
	return string(mutated)
}

func TestCommentSearchCursor_RoundTripsTheKeyExactly(t *testing.T) {
	scopes := []struct {
		name  string
		scope commentSearchScope
	}{
		{name: "with a community", scope: commentSearchScope{Query: "quick brown", CommunityDID: "did:plc:community", Sort: "relevance"}},
		// A cursor minted with no community decodes under the same empty scope.
		{name: "without a community", scope: commentSearchScope{Query: "quick brown", CommunityDID: "", Sort: "top"}},
	}
	for _, test := range scopes {
		t.Run(test.name, func(t *testing.T) {
			cursor := encodeCommentSearchCursor(commentSearchCursorSecret, test.scope, commentSearchCursorFixtureKey)
			require.NotEmpty(t, cursor, "encoding must mint a cursor")

			decoded, err := decodeCommentSearchCursor(commentSearchCursorSecret, test.scope, cursor)

			require.NoError(t, err)
			assert.True(t, decoded.CreatedAt.Equal(commentSearchCursorFixtureKey.CreatedAt),
				"CreatedAt = %s, want %s to the microsecond", decoded.CreatedAt.Format(time.RFC3339Nano), commentSearchCursorFixtureKey.CreatedAt.Format(time.RFC3339Nano))
			assert.Equal(t, "at://did:plc:commenter/social.coves.community.comment/3k7a3dmb5bk2c", decoded.URI)
			assert.Equal(t, -7, decoded.Score)
			assert.Equal(t, math.Float32bits(float32(0.1)), math.Float32bits(decoded.Rank),
				"Rank = %v, want float32(0.1) bit for bit: the page predicate compares the exact float4 rank", decoded.Rank)
		})
	}
}

func TestCommentSearchCursor_RejectsAnotherScopeOrATamperedCursor(t *testing.T) {
	minted := commentSearchScope{Query: "quick brown", CommunityDID: "did:plc:community", Sort: "relevance"}
	mintedWithoutCommunity := commentSearchScope{Query: "quick brown", CommunityDID: "", Sort: "relevance"}
	cursor := encodeCommentSearchCursor(commentSearchCursorSecret, minted, commentSearchCursorFixtureKey)
	require.NotEmpty(t, cursor, "encoding must mint a cursor")
	require.GreaterOrEqual(t, len(cursor), 8, "the cursor must be long enough to tamper with")
	cursorWithoutCommunity := encodeCommentSearchCursor(commentSearchCursorSecret, mintedWithoutCommunity, commentSearchCursorFixtureKey)
	require.NotEmpty(t, cursorWithoutCommunity, "encoding must mint a cursor")

	tests := []struct {
		name   string
		secret string
		scope  commentSearchScope
		cursor string
	}{
		{name: "another query", secret: commentSearchCursorSecret, scope: commentSearchScope{Query: "quick red", CommunityDID: "did:plc:community", Sort: "relevance"}, cursor: cursor},
		{name: "another community", secret: commentSearchCursorSecret, scope: commentSearchScope{Query: "quick brown", CommunityDID: "did:plc:othercommunity", Sort: "relevance"}, cursor: cursor},
		{name: "minted with a community, used without one", secret: commentSearchCursorSecret, scope: mintedWithoutCommunity, cursor: cursor},
		{name: "minted without a community, used with one", secret: commentSearchCursorSecret, scope: minted, cursor: cursorWithoutCommunity},
		{name: "another sort", secret: commentSearchCursorSecret, scope: commentSearchScope{Query: "quick brown", CommunityDID: "did:plc:community", Sort: "new"}, cursor: cursor},
		{name: "another secret", secret: "another-secret", scope: minted, cursor: cursor},
		// The first character always encodes payload bytes; one five from the
		// end is clear of base64 padding bits and lies in the trailing bytes.
		{name: "modified payload", secret: commentSearchCursorSecret, scope: minted, cursor: mutateCursorAt(cursor, 0)},
		{name: "flipped signature byte", secret: commentSearchCursorSecret, scope: minted, cursor: mutateCursorAt(cursor, len(cursor)-5)},
		{name: "not base64", secret: commentSearchCursorSecret, scope: minted, cursor: "not-base64%%"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := decodeCommentSearchCursor(test.secret, test.scope, test.cursor)

			assert.ErrorIs(t, err, comments.ErrInvalidCursor)
		})
	}
}
