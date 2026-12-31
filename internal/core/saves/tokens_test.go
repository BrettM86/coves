package saves

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"
)

func foreignEnrollments() []GrantWork {
	owner, site, generation, incarnation := pageGrant(), pageGrant(), pageGrant(), pageGrant()
	owner.OwnerDID = "did:web:other.example"
	site.Origin = "https://b.example"
	generation.Generation++
	incarnation.Incarnation = "later"
	return []GrantWork{owner, site, generation, incarnation}
}

func tamperedPageToken(value string) string {
	i := len(value) / 2
	if value[i] == 'A' {
		return value[:i] + "B" + value[i+1:]
	}
	return value[:i] + "A" + value[i+1:]
}

func TestSavedProjectionCursor(t *testing.T) {
	tokens := PageTokens{1, 2, 3}
	w := pageGrant()
	pos := Position{Key: pageKey, SavedAt: time.Unix(1750000000, 123000).UTC()}
	seal := func() string {
		v, err := tokens.sealCursor(w, "posts", "newest", pos)
		require.NoError(t, err)
		require.NotEmpty(t, v)
		return v
	}
	cursor := seal()
	require.LessOrEqual(t, len(cursor), 1024)
	require.NotContains(t, cursor, pageKey)
	require.NotEqual(t, cursor, seal())
	got, err := tokens.openCursor(w, "posts", "newest", cursor)
	require.NoError(t, err)
	require.Equal(t, pos, got)
	reject := func(key PageTokens, work GrantWork, filter, order, value string) {
		t.Helper()
		_, err := key.openCursor(work, filter, order, value)
		require.ErrorIs(t, err, ErrInvalidCursor)
	}
	for _, other := range foreignEnrollments() {
		reject(tokens, other, "posts", "newest", cursor)
	}
	reject(tokens, w, "comments", "newest", cursor)
	reject(tokens, w, "posts", "oldest", cursor)
	reject(PageTokens{9}, w, "posts", "newest", cursor)
	reject(tokens, w, "posts", "newest", tamperedPageToken(cursor))
}

func TestSavedProjectionVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tokens := PageTokens{3, 2, 1}
		w := pageGrant()
		ids := make([]Identity, 2048)
		for i := range ids {
			ids[i] = Identity{Key: syntax.NewTID(1720000000000000+int64(i), 1).String(), CID: pageCID}
		}
		version := tokens.Version(w, pageSubject, ids)
		require.NotEmpty(t, version)
		require.LessOrEqual(t, len(version), 4096)
		require.Len(t, tokens.Version(w, pageSubject, ids[:1]), len(version))
		require.NotContains(t, version, ids[0].Key)
		<-time.After(365 * 24 * time.Hour)
		slices.Reverse(ids)
		require.NoError(t, tokens.CheckVersion(w, pageSubject, ids, version))
		stale := func(work GrantWork, subject string, current []Identity, v string) {
			t.Helper()
			require.ErrorIs(t, tokens.CheckVersion(work, subject, current, v), ErrStaleVersion)
		}
		for _, other := range foreignEnrollments() {
			stale(other, pageSubject, ids, version)
		}
		stale(w, pageSubject+"2", ids, version)
		stale(w, pageSubject, ids, tamperedPageToken(version))
		stale(w, pageSubject, ids, pageKey)
		stale(w, pageSubject, nil, version)
		stale(w, pageSubject, ids[1:], version)
		stale(w, pageSubject, append(slices.Clone(ids), Identity{Key: pageKey, CID: pageCID}), version)
		replaced := slices.Clone(ids)
		replaced[101].Key = pageKey
		stale(w, pageSubject, replaced, version)
		replaced[101] = Identity{Key: ids[101].Key, CID: "bafyreiaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
		stale(w, pageSubject, replaced, version)
		require.ErrorIs(t, (PageTokens{8}).CheckVersion(w, pageSubject, ids, version), ErrStaleVersion)
	})
}
