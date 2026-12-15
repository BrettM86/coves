package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"Coves/internal/core/comments"
)

// commentSearchScope is what a comment search cursor is bound to.
type commentSearchScope struct {
	Query        string
	CommunityDID string
	Sort         string
}

// commentSearchCursorKey is the key tuple of the last row of a comment search
// page.
type commentSearchCursorKey struct {
	CreatedAt time.Time
	URI       string
	Score     int
	Rank      float32
}

// commentSearchCursorKind opens every comment search cursor payload, so a
// cursor minted by another endpoint under the same secret never decodes here.
const commentSearchCursorKind = "commentsearch"

// commentSearchScopeHash binds a cursor to the result set it pages through.
// Each value is length-prefixed so no two scopes share an encoding. Optional
// filters enter only when present, so a later filter leaves the hash of a
// request that does not use it unchanged.
func commentSearchScopeHash(scope commentSearchScope) string {
	values := []string{scope.Query, scope.Sort}
	if scope.CommunityDID != "" {
		values = append(values, "community", scope.CommunityDID)
	}
	hash := sha256.New()
	for _, value := range values {
		hash.Write([]byte(strconv.Itoa(len(value))))
		hash.Write([]byte{':'})
		hash.Write([]byte(value))
	}
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

// encodeCommentSearchCursor mints a signed cursor for key, bound to scope.
// The rank is written with float32 precision so it decodes bit for bit, and
// the URI goes last because it is the only free-form field.
func encodeCommentSearchCursor(secret string, scope commentSearchScope, key commentSearchCursorKey) string {
	payload := strings.Join([]string{
		commentSearchCursorKind,
		commentSearchScopeHash(scope),
		strconv.FormatFloat(float64(key.Rank), 'g', -1, 32),
		strconv.Itoa(key.Score),
		key.CreatedAt.UTC().Format(time.RFC3339Nano),
		key.URI,
	}, cursorDelimiter)
	return NewCursorSigner(secret).Sign(payload)
}

// decodeCommentSearchCursor verifies and decodes a cursor minted for scope.
// Every failure wraps comments.ErrInvalidCursor.
func decodeCommentSearchCursor(secret string, scope commentSearchScope, cursor string) (commentSearchCursorKey, error) {
	payload, err := NewCursorSigner(secret).Verify(cursor)
	if err != nil {
		return commentSearchCursorKey{}, fmt.Errorf("comment search cursor signature: %w", comments.ErrInvalidCursor)
	}
	parts := strings.SplitN(payload, cursorDelimiter, 6)
	if len(parts) != 6 || parts[0] != commentSearchCursorKind {
		return commentSearchCursorKey{}, fmt.Errorf("comment search cursor envelope: %w", comments.ErrInvalidCursor)
	}
	if parts[1] != commentSearchScopeHash(scope) {
		return commentSearchCursorKey{}, fmt.Errorf("comment search cursor result set mismatch: %w", comments.ErrInvalidCursor)
	}
	rank, err := strconv.ParseFloat(parts[2], 32)
	if err != nil {
		return commentSearchCursorKey{}, fmt.Errorf("comment search cursor rank: %w", comments.ErrInvalidCursor)
	}
	score, err := strconv.Atoi(parts[3])
	if err != nil {
		return commentSearchCursorKey{}, fmt.Errorf("comment search cursor score: %w", comments.ErrInvalidCursor)
	}
	createdAt, err := time.Parse(time.RFC3339Nano, parts[4])
	if err != nil {
		return commentSearchCursorKey{}, fmt.Errorf("comment search cursor timestamp: %w", comments.ErrInvalidCursor)
	}
	if !strings.HasPrefix(parts[5], "at://") {
		return commentSearchCursorKey{}, fmt.Errorf("comment search cursor URI: %w", comments.ErrInvalidCursor)
	}
	return commentSearchCursorKey{CreatedAt: createdAt, URI: parts[5], Score: score, Rank: float32(rank)}, nil
}
