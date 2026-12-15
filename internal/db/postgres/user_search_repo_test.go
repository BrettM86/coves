//go:build integration

package postgres

import (
	"context"
	"testing"

	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Which accounts a normalized query matches: handle, display name and origin
// username, case-folded; substring only from 3 runes, and within the handle
// only inside its first label; LIKE metacharacters literal; name@host against
// the origin username and origin host.
func TestUserSearchRepository_Matching(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	seedActorSearchAccounts(t, db,
		nativeActorSearchAccount("alice.coves.social", "Alice Smith"),
		bridgedActorSearchAccount("bridged-one.test", "Lemmy.World", "Al_Ice"),
		nativeActorSearchAccount("fan.test", "@alice fan"),
		nativeActorSearchAccount("bob.example.com", "50% Bob"),
		nativeActorSearchAccount("fivehundred.test", "500 Club"),
		nativeActorSearchAccount("under_score.test", ""),
		nativeActorSearchAccount("rxs.test", ""),
		nativeActorSearchAccount("kal.test", ""),
		nativeActorSearchAccount("backslash-lead.test", `\lead`),
		nativeActorSearchAccount("qxy-slash.test", `Q x\y`),
		nativeActorSearchAccount("qxy-plain.test", "Q xy"),
		nativeActorSearchAccount("mc.test", "MiXed Case"),
		nativeActorSearchAccount("kbinfan.test", "ping al_ice@kbin"),
		// Handles sharing a host suffix: the fragment occurs only after the
		// first dot.
		bridgedActorSearchAccount("pz1.zephyrhost.test", "lemmy.world", "pzuser"),
		nativeActorSearchAccount("pz2.zephyrhost.test", "Pz Two"),
		// Substring strictly inside the first label.
		nativeActorSearchAccount("xquillx.test", ""),
		bridgedActorSearchAccount("pquillp.lemmyhost.test", "lemmy.world", "pq"),
		// Non-prefix substrings of a display name (after a dot) and of an
		// origin username.
		nativeActorSearchAccount("dn-dot.test", "Mr. Wobbleton"),
		bridgedActorSearchAccount("brg-ou.lemmyhost.test", "lemmy.world", "xx_Grumbleton"),
	)
	repo := NewUserSearchRepository(db, userSearchCursorSecret)

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{"substring of handle and display name", "lic", []string{"alice.coves.social", "fan.test"}},
		{"two runes match by prefix only, origin username included", "al", []string{"alice.coves.social", "bridged-one.test"}},
		{"one rune matches by prefix only", "a", []string{"alice.coves.social", "bridged-one.test"}},
		{"percent is literal", "50%", []string{"bob.example.com"}},
		{"underscore is literal", "r_s", []string{"under_score.test"}},
		{"lone backslash is literal", `\`, []string{"backslash-lead.test"}},
		{"backslash inside a query is literal", `x\y`, []string{"qxy-slash.test"}},
		{"name@host folds the stored origin username and origin", "al_ice@lemmy", []string{"bridged-one.test"}},
		{"name@host with another host does not match the bridged account", "al_ice@kbin", []string{"kbinfan.test"}},
		{"the repository does not renormalize a leading @", "@alice", []string{"fan.test"}},
		{"display-name-only match is case-folded", "ixed", []string{"mc.test"}},
		{"a whole later handle label matches no account", "zephyrhost", []string{}},
		{"a fragment inside a later handle label matches no account", "phyrho", []string{}},
		{"substring strictly inside the first handle label", "quill", []string{"xquillx.test", "pquillp.lemmyhost.test"}},
		{"non-prefix substring of a display name after a dot", "wobble", []string{"dn-dot.test"}},
		{"non-prefix substring of an origin username", "grumble", []string{"brg-ou.lemmyhost.test"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handles, _ := actorSearchPage(t, repo, users.ActorSearchQuery{Query: tc.query, Limit: 50})
			assert.ElementsMatch(t, tc.want, handles)
		})
	}
}

// Ranking: tier (exact, prefix, substring), then native first, then trigram
// similarity descending, then handle ascending.
//
// Similarity facts (pg_trgm similarity against the query, as float4) behind
// the expected orders:
//
//	"ranky": ranky.test 0.545; display "ranky" 1; rankyz.test 0.385;
//	rankyaaaaaaaaaaaa.test 0.333; ranky1 0.625; xranky.test 0.286; zranky 0.444;
//	brg-r1.test, brg-r2.test 0.059; tie-a.test, tie-b.test 0.
//	"alice": alice.coves.social 0.316; display "alice" 1.
//	"bob.example.com": display "bob.example.com" 1 (same as the exact handle).
//	"al_ice": display "al_ice" 1; display "al_ice@lemmy fan" 0.412.
//	"al_ice@lemmy": display "al_ice@lemmy fan" 0.765; bridged-one.test 0.
func TestUserSearchRepository_Ranking(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	seedActorSearchAccounts(t, db,
		// "ranky": every tier and every in-tier key.
		nativeActorSearchAccount("ranky.test", ""),                             // tier 1 by first label, similarity below the tier-2 rows at 1
		nativeActorSearchAccount("tie-a.test", "Ranky"),                        // tier 2 native, similarity 1, tied with tie-b.test
		nativeActorSearchAccount("tie-b.test", "Ranky"),                        // tier 2 native, similarity 1
		nativeActorSearchAccount("rankyz.test", ""),                            // tier 2 native, 0.385
		nativeActorSearchAccount("rankyaaaaaaaaaaaa.test", ""),                 // tier 2 native, 0.333, handle sorts before rankyz.test
		bridgedActorSearchAccount("brg-r1.test", "lemmy.world", "ranky1"),      // tier 2 bridged, 0.625
		nativeActorSearchAccount("xranky.test", ""),                            // tier 3 native, 0.286
		bridgedActorSearchAccount("brg-r2.test", "lemmy.world", "zranky"),      // tier 3 bridged, 0.444
		nativeActorSearchAccount("bob.example.com", ""),                        // exact full handle
		nativeActorSearchAccount("aaa-bobfan.test", "bob.example.com"),         // prefix by display name, similarity 1
		nativeActorSearchAccount("alice.coves.social", ""),                     // exact first label
		nativeActorSearchAccount("aaa-alicefan.test", "alice"),                 // prefix by display name, similarity 1
		bridgedActorSearchAccount("bridged-one.test", "Lemmy.World", "Al_Ice"), // exact origin username and name@host
		nativeActorSearchAccount("aaa-underfan.test", "al_ice"),                // native prefix by display name, similarity 1
		nativeActorSearchAccount("aaa-q2.test", "al_ice@lemmy fan"),            // display name containing a name@host query
	)
	repo := NewUserSearchRepository(db, userSearchCursorSecret)

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "tiers, then native, then similarity, then handle",
			query: "ranky",
			want: []string{
				"ranky.test",
				"tie-a.test", "tie-b.test",
				"rankyz.test", "rankyaaaaaaaaaaaa.test",
				"brg-r1.test",
				"xranky.test",
				"brg-r2.test",
			},
		},
		{"exact full handle above a prefix row", "bob.example.com", []string{"bob.example.com", "aaa-bobfan.test"}},
		{"exact first label above a prefix row", "alice", []string{"alice.coves.social", "aaa-alicefan.test"}},
		{"exact origin username above native prefix rows", "al_ice", []string{"bridged-one.test", "aaa-underfan.test", "aaa-q2.test"}},
		{"name@host above a display name containing it", "al_ice@lemmy", []string{"bridged-one.test", "aaa-q2.test"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handles, _ := actorSearchPage(t, repo, users.ActorSearchQuery{Query: tc.query, Limit: 50})
			require.Equal(t, tc.want, handles)
		})
	}
}

// Paging: keyset cursors over the full rank order, including rows tied on
// (tier, native, similarity) with a similarity that is not binary-exact; a
// cursor is bound to its query.
//
// Similarity facts for "pagey": pagey.test 0.545; display "pagey fan" 0.6
// (pg-tie-a.test and pg-tie-b.test handles 0.056); pagey_x 0.75;
// xpagey.test, ypagey.test 0.286; zpagey 0.444.
func TestUserSearchRepository_Paging(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	seedActorSearchAccounts(t, db,
		nativeActorSearchAccount("pagey.test", ""),
		nativeActorSearchAccount("pg-tie-a.test", "Pagey Fan"),
		nativeActorSearchAccount("pg-tie-b.test", "Pagey Fan"),
		bridgedActorSearchAccount("brg-p1.test", "lemmy.world", "pagey_x"),
		nativeActorSearchAccount("xpagey.test", ""),
		nativeActorSearchAccount("ypagey.test", ""),
		bridgedActorSearchAccount("brg-p2.test", "lemmy.world", "zpagey"),
	)
	repo := NewUserSearchRepository(db, userSearchCursorSecret)

	t.Run("pages concatenate to the full order", func(t *testing.T) {
		pages := actorSearchPages(t, repo, users.ActorSearchQuery{Query: "pagey", Limit: 2}, 10)
		require.Equal(t, [][]string{
			{"pagey.test", "pg-tie-a.test"},
			{"pg-tie-b.test", "brg-p1.test"},
			{"xpagey.test", "ypagey.test"},
			{"brg-p2.test"},
		}, pages)
	})

	t.Run("a cursor from another query is invalid", func(t *testing.T) {
		_, cursor := actorSearchPage(t, repo, users.ActorSearchQuery{Query: "pagey", Limit: 2})
		require.NotNil(t, cursor, "the first of four pages must carry a cursor")

		rows, next, err := repo.SearchActors(context.Background(), users.ActorSearchQuery{Query: "xpagey", Limit: 2, Cursor: cursor})
		require.ErrorIs(t, err, users.ErrInvalidCursor)
		assert.Empty(t, rows)
		assert.Nil(t, next)
	})
}

// Paging one row at a time across every in-group tie-break, so each key has a
// page boundary inside a single (tier, native) group: similarity dropping
// within the group, a handle tie-break whose DIDs sort the other way, and a
// hyphen-versus-letter handle pair that byte order and the en_US collation
// order differently (byte order puts kz-a-c.test first).
//
// Similarity facts for "kesty": display "Kesty" 1; kestya.test 0.417;
// kestyab.test 0.385; kestyabcd.test 0.333. Every row is tier 2 and native.
func TestUserSearchRepository_PagingTieBreaks(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	seedActorSearchAccounts(t, db,
		nativeActorSearchAccount("kestya.test", ""),
		nativeActorSearchAccount("kestyab.test", ""),
		nativeActorSearchAccount("kestyabcd.test", ""),
		nativeActorSearchAccount("kz-ab.test", "Kesty"),
		nativeActorSearchAccount("kz-a-c.test", "Kesty"),
		actorSearchAccount{Handle: "kz-tie-a.test", DisplayName: "Kesty", DID: "did:plc:as-tiebreak-z"},
		actorSearchAccount{Handle: "kz-tie-b.test", DisplayName: "Kesty", DID: "did:plc:as-tiebreak-a"},
	)
	repo := NewUserSearchRepository(db, userSearchCursorSecret)

	pages := actorSearchPages(t, repo, users.ActorSearchQuery{Query: "kesty", Limit: 1}, 10)
	require.Equal(t, [][]string{
		{"kz-a-c.test"},
		{"kz-ab.test"},
		{"kz-tie-a.test"},
		{"kz-tie-b.test"},
		{"kestya.test"},
		{"kestyab.test"},
		{"kestyabcd.test"},
	}, pages)
}

// Native precedence keys on "no origin", not on origin IS NULL: the profile
// write path stores origin = ” for a native account that has indexed or
// deleted a profile record (UpdateProfile writes the value as given). Such an
// account must still rank before a bridged one in its tier, even when the
// bridged one has the higher similarity.
//
// Similarity facts for "nativo": nativoaaaaaaaaaaaa.test 0.375; nativo1 0.667.
func TestUserSearchRepository_RankingNativeWithEmptyOrigin(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	native := seedActorSearchAccount(t, db, nativeActorSearchAccount("nativoaaaaaaaaaaaa.test", ""))  // tier 2 native, low similarity
	seedActorSearchAccount(t, db, bridgedActorSearchAccount("brg-n1.test", "lemmy.world", "nativo1")) // tier 2 bridged, higher similarity
	// Mirror what postgresUserRepo.UpdateProfile writes for a native profile.
	_, err := db.ExecContext(context.Background(), `
		UPDATE users SET origin = '', origin_username = '', origin_url = '', origin_software = ''
		WHERE did = $1
	`, native)
	require.NoError(t, err)

	repo := NewUserSearchRepository(db, userSearchCursorSecret)
	handles, _ := actorSearchPage(t, repo, users.ActorSearchQuery{Query: "nativo", Limit: 50})
	require.Equal(t, []string{"nativoaaaaaaaaaaaa.test", "brg-n1.test"}, handles)

	t.Run("the cursor carries the native rank", func(t *testing.T) {
		pages := actorSearchPages(t, repo, users.ActorSearchQuery{Query: "nativo", Limit: 1}, 5)
		require.Equal(t, [][]string{{"nativoaaaaaaaaaaaa.test"}, {"brg-n1.test"}}, pages)
	})
}
