//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/comments"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const commentSearchTestSecret = "comment-search-test-secret"

func TestSearchComments_MatchesWebsearchSyntaxAndGuardsEmptyQueries(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	world := seedCommentSearchWorld(t, db, "match")
	quickBrownFox := world.addComment(t, db, "csmatch1", "the quick brown fox", commentSearchBase.Add(3*time.Hour), 0)
	lazyDogs := world.addComment(t, db, "csmatch2", "lazy dogs sleep", commentSearchBase.Add(2*time.Hour), 0)
	quickThinking := world.addComment(t, db, "csmatch3", "quick thinking", commentSearchBase.Add(time.Hour), 0)

	repo := NewCommentSearchRepository(db, commentSearchTestSecret)
	search := func(t *testing.T, query string) ([]string, *string) {
		t.Helper()
		refs, cursor, err := repo.SearchComments(ctx, commentSearchRequest(query, "relevance", 15, nil))
		require.NoErrorf(t, err, "searching comments for %q", query)
		return commentSearchRefURIs(refs), cursor
	}

	matching := []struct {
		query    string
		expected []string
	}{
		{"quick", []string{quickBrownFox, quickThinking}},
		{`"brown fox"`, []string{quickBrownFox}},
		{"quick -fox", []string{quickThinking}},
	}
	for _, row := range matching {
		t.Run("q="+row.query, func(t *testing.T) {
			got, cursor := search(t, row.query)
			assert.ElementsMatch(t, row.expected, got, "comments matching %q", row.query)
			assert.Nil(t, cursor, "a single page of results has no cursor")
		})
	}

	t.Run("stopword-only and negation-only queries match nothing", func(t *testing.T) {
		// Control: the repository returns the one comment a plain query names,
		// so an empty answer below is the guard, not a dead repository.
		control, _ := search(t, "sleep")
		require.Equal(t, []string{lazyDogs}, control, "q=sleep must return the lazy dogs comment")

		for _, query := range []string{"the", "-fox", "fox OR -red"} {
			got, cursor := search(t, query)
			assert.Emptyf(t, got, "q=%q must match no comment; a negation-only query would otherwise match every comment without the word", query)
			assert.Nilf(t, cursor, "q=%q must have no cursor", query)
		}
	})
}

// commentSearchPagingRow is one comment of the ordering and paging fixture.
type commentSearchPagingRow struct {
	rkey    string
	content string
	hour    int
	score   int
}

// Ranks (ts_rank_cd(..., 1), float4) of the contents below for q=heron, highest
// first; none of them is exactly representable in binary:
//
//	"heron heron heron"                                         0.21640426
//	"heron heron"                                               0.18204784
//	"heron watched the quiet river"                             0.062133495
//	"heron flew over the marsh at dawn looking for small fish"  0.048089836
const (
	commentSearchHeron3    = "heron heron heron"
	commentSearchHeron2    = "heron heron"
	commentSearchHeronLong = "heron watched the quiet river"
	commentSearchHeronMost = "heron flew over the marsh at dawn looking for small fish"
)

var commentSearchPagingRows = []commentSearchPagingRow{
	{"cspg01", commentSearchHeron3, 10, 3},
	{"cspg02", commentSearchHeron3, 9, 7},
	{"cspg03", commentSearchHeron2, 8, 5},
	{"cspg04", commentSearchHeron2, 8, 5},
	{"cspg05", commentSearchHeronLong, 7, 5},
	{"cspg06", commentSearchHeronLong, 6, 5},
	{"cspg07", commentSearchHeronLong, 6, 9},
	{"cspg08", commentSearchHeronLong, 5, 2},
	{"cspg09", commentSearchHeronMost, 6, 1},
	{"cspg10", commentSearchHeronMost, 4, 1},
	{"cspg11", commentSearchHeronMost, 4, 0},
	{"cspg12", commentSearchHeronMost, 3, 2},
}

// commentSearchPagingOrders is the full expected order of the paging fixture
// for each sort, as rkeys.
//
//	relevance: rank desc, created_at desc, uri desc. 03/04 share rank and
//	  created_at; 05 | 07 06 share a rank across the first page boundary;
//	  11 | 10 share rank and created_at across the second.
//	new: created_at desc, uri desc. 09 07 06 share created_at; 11 | 10 share
//	  created_at across the second page boundary.
//	top: score desc, created_at desc, uri desc. 04 03 05 | 06 share score 5
//	  across the first page boundary; 09 | 10 share score 1 across the second.
var commentSearchPagingOrders = map[string][]string{
	"relevance": {"cspg01", "cspg02", "cspg04", "cspg03", "cspg05", "cspg07", "cspg06", "cspg08", "cspg09", "cspg11", "cspg10", "cspg12"},
	"new":       {"cspg01", "cspg02", "cspg04", "cspg03", "cspg05", "cspg09", "cspg07", "cspg06", "cspg08", "cspg11", "cspg10", "cspg12"},
	"top":       {"cspg07", "cspg02", "cspg04", "cspg03", "cspg05", "cspg06", "cspg01", "cspg08", "cspg12", "cspg09", "cspg10", "cspg11"},
}

// seedCommentSearchPagingWorld seeds the twelve heron comments plus a newer,
// higher-scored comment that does not match, and returns the world and a map
// from rkey to comment URI.
func seedCommentSearchPagingWorld(t *testing.T, db *sql.DB, label string) (commentSearchWorld, map[string]string) {
	t.Helper()

	world := seedCommentSearchWorld(t, db, label)
	uris := make(map[string]string, len(commentSearchPagingRows))
	for _, row := range commentSearchPagingRows {
		uris[row.rkey] = world.addComment(t, db, row.rkey, row.content, commentSearchBase.Add(time.Duration(row.hour)*time.Hour), row.score)
	}
	world.addComment(t, db, "cspgxx", "egret standing still", commentSearchBase.Add(20*time.Hour), 50)
	return world, uris
}

func commentSearchExpectedURIs(uris map[string]string, rkeys []string) []string {
	expected := make([]string, 0, len(rkeys))
	for _, rkey := range rkeys {
		expected = append(expected, uris[rkey])
	}
	return expected
}

func TestSearchComments_OrdersEachSort(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	_, uris := seedCommentSearchPagingWorld(t, db, "order")
	repo := NewCommentSearchRepository(db, commentSearchTestSecret)

	for _, sort := range []string{"relevance", "new", "top"} {
		t.Run(sort, func(t *testing.T) {
			refs, cursor, err := repo.SearchComments(ctx, commentSearchRequest("heron", sort, 50, nil))
			require.NoError(t, err, "searching comments for heron")
			assert.Equal(t, commentSearchExpectedURIs(uris, commentSearchPagingOrders[sort]), commentSearchRefURIs(refs),
				"sort=%s order", sort)
			assert.Nil(t, cursor, "one page holding every match has no cursor")
		})
	}
}

func TestSearchComments_PagesEachSortWithoutGapOrRepeat(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	_, uris := seedCommentSearchPagingWorld(t, db, "page")
	repo := NewCommentSearchRepository(db, commentSearchTestSecret)

	for _, sort := range []string{"relevance", "new", "top"} {
		t.Run(sort, func(t *testing.T) {
			expected := commentSearchExpectedURIs(uris, commentSearchPagingOrders[sort])

			page1, cursor1, err := repo.SearchComments(ctx, commentSearchRequest("heron", sort, 5, nil))
			require.NoError(t, err, "page 1")
			assert.Equal(t, expected[:5], commentSearchRefURIs(page1), "sort=%s page 1", sort)
			require.NotNil(t, cursor1, "page 1 must carry a cursor while matches remain")

			page2, cursor2, err := repo.SearchComments(ctx, commentSearchRequest("heron", sort, 5, cursor1))
			require.NoError(t, err, "page 2")
			assert.Equal(t, expected[5:10], commentSearchRefURIs(page2), "sort=%s page 2", sort)
			require.NotNil(t, cursor2, "page 2 must carry a cursor while matches remain")

			page3, cursor3, err := repo.SearchComments(ctx, commentSearchRequest("heron", sort, 5, cursor2))
			require.NoError(t, err, "page 3")
			assert.Equal(t, expected[10:], commentSearchRefURIs(page3), "sort=%s page 3", sort)
			assert.Nil(t, cursor3, "the last page has no cursor")
		})
	}
}

func TestSearchComments_InsertAboveCursorNeitherRepeatsNorSkips(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	world, uris := seedCommentSearchPagingWorld(t, db, "insert")
	repo := NewCommentSearchRepository(db, commentSearchTestSecret)

	sorts := []string{"relevance", "new", "top"}
	cursors := make(map[string]*string, len(sorts))
	for _, sort := range sorts {
		_, cursor, err := repo.SearchComments(ctx, commentSearchRequest("heron", sort, 5, nil))
		require.NoErrorf(t, err, "sort=%s page 1", sort)
		require.NotNilf(t, cursor, "sort=%s page 1 must carry a cursor", sort)
		cursors[sort] = cursor
	}

	// Sorts above every existing match in each sort: highest rank, newest,
	// highest score.
	world.addComment(t, db, "cspg13", "heron heron heron heron", commentSearchBase.Add(11*time.Hour), 20)

	for _, sort := range sorts {
		t.Run(sort, func(t *testing.T) {
			expected := commentSearchExpectedURIs(uris, commentSearchPagingOrders[sort])

			page2, cursor2, err := repo.SearchComments(ctx, commentSearchRequest("heron", sort, 5, cursors[sort]))
			require.NoError(t, err, "page 2 after the insert")
			assert.Equal(t, expected[5:10], commentSearchRefURIs(page2), "sort=%s page 2 after an insert above the cursor", sort)
			require.NotNil(t, cursor2, "page 2 must carry a cursor while matches remain")

			page3, cursor3, err := repo.SearchComments(ctx, commentSearchRequest("heron", sort, 5, cursor2))
			require.NoError(t, err, "page 3 after the insert")
			assert.Equal(t, expected[10:], commentSearchRefURIs(page3), "sort=%s page 3 after an insert above the cursor", sort)
			assert.Nil(t, cursor3, "the last page has no cursor")
		})
	}
}

func TestSearchComments_CursorFromAnotherQueryIsInvalid(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	world, _ := seedCommentSearchPagingWorld(t, db, "scope")
	repo := NewCommentSearchRepository(db, commentSearchTestSecret)

	// Each row mints a page 1 cursor for one request and replays it on a
	// request that differs in exactly one scoped field: q, sort, or the
	// community filter (set versus unset, in both directions).
	tests := []struct {
		name                string
		mintSort, useSort   string
		mintQuery, useQuery string
		mintCommunity       string
		useCommunity        string
	}{
		{name: "q=heron replayed for q=egret", mintQuery: "heron", useQuery: "egret", mintSort: "relevance", useSort: "relevance"},
		{name: "sort=top replayed for sort=relevance", mintQuery: "heron", useQuery: "heron", mintSort: "top", useSort: "relevance"},
		{name: "sort=relevance replayed for sort=new", mintQuery: "heron", useQuery: "heron", mintSort: "relevance", useSort: "new"},
		{name: "community set replayed without a community", mintQuery: "heron", useQuery: "heron", mintSort: "relevance", useSort: "relevance", mintCommunity: world.CommunityDID},
		{name: "no community replayed with a community", mintQuery: "heron", useQuery: "heron", mintSort: "relevance", useSort: "relevance", useCommunity: world.CommunityDID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mint := commentSearchRequest(tt.mintQuery, tt.mintSort, 5, nil)
			mint.Community = tt.mintCommunity
			_, cursor, err := repo.SearchComments(ctx, mint)
			require.NoError(t, err, "page 1 of the minting request")
			require.NotNil(t, cursor, "page 1 of the minting request must carry a cursor")

			use := commentSearchRequest(tt.useQuery, tt.useSort, 5, cursor)
			use.Community = tt.useCommunity
			_, _, err = repo.SearchComments(ctx, use)
			assert.ErrorIs(t, err, comments.ErrInvalidCursor, "a cursor must be rejected for a request with a different scope")
		})
	}
}
