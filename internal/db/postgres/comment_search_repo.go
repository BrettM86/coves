package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"

	"Coves/internal/core/comments"
)

// commentSearchRepository ranks comments for social.coves.feed.searchComments.
type commentSearchRepository struct {
	db                 *sql.DB
	cursorSecret       string
	accountRestriction accountRestriction
}

// NewCommentSearchRepository creates the comment search repository. The
// cursor secret signs the page cursors it mints.
func NewCommentSearchRepository(db *sql.DB, cursorSecret string, options ...AccountRestrictionOption) comments.SearchRepository {
	return &commentSearchRepository{db: db, cursorSecret: cursorSecret, accountRestriction: newAccountRestriction(options)}
}

// commentSearchOrders is the ORDER BY of each sort over the candidate stage's
// columns. Every order ends in created_at then uri, so the keyset in
// commentSearchKeyset is total.
var commentSearchOrders = map[string]string{
	"relevance": "search_rank DESC, created_at DESC, uri DESC",
	"new":       "created_at DESC, uri DESC",
	"top":       "score DESC, created_at DESC, uri DESC",
}

// SearchComments returns one ranked page of comments matching req.Query.
//
// A comment matches when its search_vector matches websearch_to_tsquery of the
// query; a query whose tsquery is empty or negation-only (querytree ” or 'T')
// matches nothing rather than every comment. A matching comment is returned
// to req.ViewerDID only when it is not deleted, under no active removal
// decision, has no hide_reason (whoever reads it), its commenter is not
// account-restricted for the viewer, it is served under its declared root
// (commentServedUnderDeclaredRootPredicate, the one parent-chain walk per
// candidate), and its root post is visible under visiblePostsJoin and not
// deleted. The ref's community is the root post's community, which is also
// what req.Community filters on. A signed-in viewer's blocks of the commenter
// and of the root post's author always apply; a block of the root post's
// community applies unless req.Community names a community. Every rule is in
// the page query, so hidden comments never shorten a page.
//
// Orders: relevance is ts_rank_cd (normalization 1) desc; new is created_at
// desc; top is score desc; each then created_at desc and uri desc. The cursor
// is the last row's full key tuple, signed with the cursor secret and bound to
// the query, sort and community filter; it is returned only when another row
// follows.
//
// The query runs in two stages so the expensive rules run only on the rows a
// page needs. The candidate stage applies the cheap per-row conditions (the
// text match, deletion, hide_reason, the keyset and the community filter),
// computes the sort key and sorts every candidate behind an OFFSET 0 fence.
// The outer stage reads the candidates in that order and applies every other
// visibility, block and parent-chain rule to each one before LIMIT, so it
// stops after limit+1 visible rows instead of evaluating them on every
// candidate. A cursor that fails to decode for this request wraps
// comments.ErrInvalidCursor. req.Limit is used as given (the handler bounds
// it); an unknown sort is an error.
func (r *commentSearchRepository) SearchComments(ctx context.Context, req comments.SearchCommentsRequest) ([]comments.CommentSearchRef, *string, error) {
	orderBy, ok := commentSearchOrders[req.Sort]
	if !ok {
		return nil, nil, fmt.Errorf("unknown comment search sort %q", req.Sort)
	}
	scope := commentSearchScope{Query: req.Query, CommunityDID: req.Community, Sort: req.Sort}

	args := make([]any, 0, 9)
	bind := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}

	// $1 query, $2 viewer, $3 authority; the community, cursor and limit
	// follow.
	queryParam, viewerExpr, authorityExpr := bind(req.Query), bind(req.ViewerDID), bind(r.accountRestriction.authorityDID)
	const viewerParam, authorityParam = 2, 3

	tsQuery := "websearch_to_tsquery('english', " + queryParam + ")"
	rankExpression := "ts_rank_cd(c.search_vector, " + tsQuery + ", 1)"

	visibleJoin, visibleWhere := visiblePostsJoin(viewerParam, authorityParam)
	candidateConditions := []string{
		"c.search_vector @@ " + tsQuery,
		"querytree(" + tsQuery + ") NOT IN ('', 'T')",
		"c.deleted_at IS NULL",
		"c.hide_reason IS NULL",
	}

	// The community filter joins the root post in the candidate stage so
	// only that community's comments are ranked; the outer stage joins it
	// again for the visibility rules.
	candidateJoin := ""
	surface := aggregateSurface
	if req.Community != "" {
		candidateJoin = "\n\t\t\tINNER JOIN posts candidate_post ON candidate_post.uri = c.root_uri AND candidate_post.community_did = " + bind(req.Community)
		surface = explicitSurface
	}

	if req.Cursor != nil && *req.Cursor != "" {
		key, err := decodeCommentSearchCursor(r.cursorSecret, scope, *req.Cursor)
		if err != nil {
			return nil, nil, err
		}
		candidateConditions = append(candidateConditions, commentSearchKeyset(req.Sort, key, rankExpression, bind))
	}

	conditions := []string{
		`NOT EXISTS (
				SELECT 1 FROM moderation_decisions d
				WHERE d.subject_uri = c.uri AND d.kind = 'removal' AND d.active
			)`,
		visibleToViewerUnlessRestrictedSQL("c.commenter_did", viewerExpr, authorityExpr),
		"p.deleted_at IS NULL",
		visibleWhere,
		// The one parent-chain walk per candidate.
		commentServedUnderDeclaredRootPredicate(viewerParam),
	}

	var viewerBlocks string
	if req.ViewerDID != "" {
		// viewerBlockFilters covers the root post's author and, on the
		// aggregate surface, its community; the commenter is added here.
		viewerBlocks = viewerBlockFilters(viewerParam, surface) +
			fmt.Sprintf(" AND NOT EXISTS (SELECT 1 FROM user_blocks WHERE blocker_did = %s AND blocked_did = c.commenter_did)", viewerExpr)
	}

	limit := req.Limit
	limitParam := bind(limit + 1) // +1 to check for a next page

	// The candidate stage is fenced with OFFSET 0 so it stays a separate,
	// sorted subquery. Each candidate is then checked by a LATERAL subquery,
	// itself fenced so the planner cannot flatten it into a join that would
	// apply the rules to every comment; it returns the candidate's row only
	// when every rule passes. The outer ORDER BY matches the candidate order,
	// so no second sort runs and LIMIT stops reading candidates once limit+1
	// rows pass.
	query := fmt.Sprintf(`
		SELECT candidate.uri, visible.root_uri, visible.community_did, candidate.created_at, candidate.score, candidate.search_rank
		FROM (
			SELECT c.uri, c.created_at, c.score, %s AS search_rank
			FROM comments c%s
			WHERE %s
			ORDER BY %s
			OFFSET 0
		) candidate
		CROSS JOIN LATERAL (
			SELECT c.root_uri, p.community_did
			FROM comments c
			INNER JOIN posts p ON p.uri = c.root_uri%s
			WHERE c.uri = candidate.uri
				AND %s
				%s
			OFFSET 0
		) visible
		ORDER BY %s
		LIMIT %s
	`, rankExpression, candidateJoin, strings.Join(candidateConditions, "\n\t\t\tAND "), orderBy,
		visibleJoin, strings.Join(conditions, "\n\t\t\t\tAND "), viewerBlocks, candidateOrder(orderBy), limitParam)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to query comment search: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Warn("failed to close comment search rows", "error", err)
		}
	}()

	type rankedRow struct {
		ref comments.CommentSearchRef
		key commentSearchCursorKey
	}
	var page []rankedRow
	for rows.Next() {
		var row rankedRow
		if err := rows.Scan(&row.ref.URI, &row.ref.RootURI, &row.ref.CommunityDID,
			&row.key.CreatedAt, &row.key.Score, &row.key.Rank); err != nil {
			return nil, nil, fmt.Errorf("failed to scan comment search row: %w", err)
		}
		row.key.URI = row.ref.URI
		page = append(page, row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("error iterating comment search results: %w", err)
	}

	var cursor *string
	if len(page) > limit {
		page = page[:limit]
		cursorString := encodeCommentSearchCursor(r.cursorSecret, scope, page[len(page)-1].key)
		cursor = &cursorString
	}

	refs := make([]comments.CommentSearchRef, len(page))
	for i, row := range page {
		refs[i] = row.ref
	}
	return refs, cursor, nil
}

// candidateOrder qualifies a commentSearchOrders entry with the candidate
// subquery alias for the outer stage.
func candidateOrder(orderBy string) string {
	terms := strings.Split(orderBy, ", ")
	for i, term := range terms {
		terms[i] = "candidate." + term
	}
	return strings.Join(terms, ", ")
}

// commentSearchKeyset renders the condition selecting the rows after key in
// sort's order, binding the key's values with bind. The rank is compared as
// real, the type ts_rank_cd returns and the cursor carries, so a row's rank
// equals its own cursor rank exactly.
func commentSearchKeyset(sort string, key commentSearchCursorKey, rankExpression string, bind func(any) string) string {
	createdAt, uri := bind(key.CreatedAt), bind(key.URI)
	afterTime := fmt.Sprintf("(c.created_at < %[1]s OR (c.created_at = %[1]s AND c.uri < %[2]s))", createdAt, uri)
	switch sort {
	case "relevance":
		rank := bind(key.Rank) + "::real"
		return fmt.Sprintf("(%[1]s < %[2]s OR (%[1]s = %[2]s AND %[3]s))", rankExpression, rank, afterTime)
	case "top":
		score := bind(key.Score)
		return fmt.Sprintf("(c.score < %[1]s OR (c.score = %[1]s AND %[2]s))", score, afterTime)
	default:
		return afterTime
	}
}
