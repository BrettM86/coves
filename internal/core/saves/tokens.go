package saves

import (
	"cmp"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash"
	"slices"
	"strconv"
)

// PageTokens is a per-instance secret. Tokens bind to an enrollment, not
// the particular session viewing it; the caller must authorize each use.
type PageTokens [32]byte

func tokenFields(mac hash.Hash, fields ...string) {
	var size [8]byte
	for _, field := range fields {
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		mac.Write(size[:])
		mac.Write([]byte(field))
	}
}

func (t PageTokens) scopedKey(w GrantWork, purpose string, fields ...string) []byte {
	mac := hmac.New(sha256.New, t[:])
	tokenFields(mac, purpose, w.Origin, w.OwnerDID.String(), w.Incarnation, strconv.FormatInt(w.Generation, 10))
	tokenFields(mac, fields...)
	return mac.Sum(nil)
}

func (t PageTokens) cursorCipher(w GrantWork, filter, order string) (cipher.AEAD, error) {
	if t == (PageTokens{}) {
		return nil, ErrInvalidCursor
	}
	block, err := aes.NewCipher(t.scopedKey(w, "saved-cursor-v1", filter, order))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (t PageTokens) sealCursor(w GrantWork, filter, order string, pos Position) (string, error) {
	aead, err := t.cursorCipher(w, filter, order)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(pos)
	if err != nil {
		return "", err
	}
	cursor := base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, data, nil))
	if len(cursor) > 1024 {
		return "", ErrInvalidCursor
	}
	return cursor, nil
}

func (t PageTokens) openCursor(w GrantWork, filter, order, cursor string) (Position, error) {
	if len(cursor) > 1024 {
		return Position{}, ErrInvalidCursor
	}
	data, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || base64.RawURLEncoding.EncodeToString(data) != cursor {
		return Position{}, ErrInvalidCursor
	}
	aead, err := t.cursorCipher(w, filter, order)
	if err != nil {
		return Position{}, err
	}
	plain, err := aead.Open(nil, nil, data, nil)
	var pos Position
	if err != nil || json.Unmarshal(plain, &pos) != nil || pos.Key == "" {
		return Position{}, ErrInvalidCursor
	}
	return pos, nil
}

func (t PageTokens) Version(w GrantWork, subject string, identities []Identity) string {
	if t == (PageTokens{}) || len(identities) == 0 {
		return ""
	}
	ids := slices.Clone(identities)
	slices.SortFunc(ids, func(a, b Identity) int { return cmp.Or(cmp.Compare(a.Key, b.Key), cmp.Compare(a.CID, b.CID)) })
	mac := hmac.New(sha256.New, t.scopedKey(w, "save-version-v1", subject))
	for _, id := range slices.Compact(ids) {
		tokenFields(mac, id.Key, id.CID)
	}
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// CheckVersion authenticates the caller's complete current set. A successful
// check covers only those identities, never a later re-read or expansion.
func (t PageTokens) CheckVersion(w GrantWork, subject string, current []Identity, version string) error {
	if version == "" || !hmac.Equal([]byte(version), []byte(t.Version(w, subject, current))) {
		return ErrStaleVersion
	}
	return nil
}
