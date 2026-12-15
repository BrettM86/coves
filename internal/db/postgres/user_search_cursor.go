package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"Coves/internal/core/users"
)

// actorSearchScope is what a people-search cursor is bound to.
type actorSearchScope struct {
	Query string
}

// actorSearchCursorKey is the key tuple of the last row of a people-search page.
type actorSearchCursorKey struct {
	Tier       int
	Native     bool
	Similarity float32
	Handle     string
	DID        string
}

// actorSearchCursorKind opens every people-search cursor payload, so a cursor
// minted by another endpoint under the same secret never decodes here.
const actorSearchCursorKind = "actorsearch"

// actorSearchCursorFields is the number of delimited fields in a payload.
const actorSearchCursorFields = 7

// actorSearchScopeHash binds a cursor to the result set it pages through.
// Each value is length-prefixed so no two scopes share an encoding; a later
// optional filter enters only when present.
func actorSearchScopeHash(scope actorSearchScope) string {
	hash := sha256.New()
	for _, value := range []string{scope.Query} {
		hash.Write([]byte(strconv.Itoa(len(value))))
		hash.Write([]byte{':'})
		hash.Write([]byte(value))
	}
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

// encodeActorSearchCursor mints a signed cursor for key, bound to scope. The
// similarity is written with float32 precision so it decodes bit for bit, and
// the DID goes last because it is the only field that can contain the
// delimiter's characters.
func encodeActorSearchCursor(secret string, scope actorSearchScope, key actorSearchCursorKey) string {
	payload := strings.Join([]string{
		actorSearchCursorKind,
		actorSearchScopeHash(scope),
		strconv.Itoa(key.Tier),
		strconv.FormatBool(key.Native),
		strconv.FormatFloat(float64(key.Similarity), 'g', -1, 32),
		key.Handle,
		key.DID,
	}, cursorDelimiter)
	return NewCursorSigner(secret).Sign(payload)
}

// decodeActorSearchCursor verifies and decodes a cursor minted for scope.
// Every failure wraps users.ErrInvalidCursor.
func decodeActorSearchCursor(secret string, scope actorSearchScope, cursor string) (actorSearchCursorKey, error) {
	payload, err := NewCursorSigner(secret).Verify(cursor)
	if err != nil {
		return actorSearchCursorKey{}, fmt.Errorf("people search cursor signature: %w", users.ErrInvalidCursor)
	}
	parts := strings.SplitN(payload, cursorDelimiter, actorSearchCursorFields)
	if len(parts) != actorSearchCursorFields || parts[0] != actorSearchCursorKind {
		return actorSearchCursorKey{}, fmt.Errorf("people search cursor envelope: %w", users.ErrInvalidCursor)
	}
	if parts[1] != actorSearchScopeHash(scope) {
		return actorSearchCursorKey{}, fmt.Errorf("people search cursor result set mismatch: %w", users.ErrInvalidCursor)
	}
	tier, err := strconv.Atoi(parts[2])
	if err != nil || tier < 1 || tier > 3 {
		return actorSearchCursorKey{}, fmt.Errorf("people search cursor tier: %w", users.ErrInvalidCursor)
	}
	native, err := strconv.ParseBool(parts[3])
	if err != nil {
		return actorSearchCursorKey{}, fmt.Errorf("people search cursor native flag: %w", users.ErrInvalidCursor)
	}
	similarity, err := strconv.ParseFloat(parts[4], 32)
	if err != nil {
		return actorSearchCursorKey{}, fmt.Errorf("people search cursor similarity: %w", users.ErrInvalidCursor)
	}
	if parts[5] == "" || !strings.HasPrefix(parts[6], "did:") {
		return actorSearchCursorKey{}, fmt.Errorf("people search cursor account: %w", users.ErrInvalidCursor)
	}
	return actorSearchCursorKey{
		Tier:       tier,
		Native:     native,
		Similarity: float32(similarity),
		Handle:     parts[5],
		DID:        parts[6],
	}, nil
}
