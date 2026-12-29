package postgres

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"Coves/internal/core/blobs"
	"Coves/internal/core/communities"
	"Coves/internal/core/embeds"
	"Coves/internal/core/posts"

	"github.com/lib/pq"
)

// legacyPostCollection is the DEPRECATED community-repo post record (§3.0). A
// post written since the author-owned flip is a posts.PostV2Collection record
// in the author's own repo; both are indexed into the same table, and the URI
// is what says which one a row came from.
const legacyPostCollection = posts.LegacyPostCollection

// PostRepository is the PostgreSQL posts read/write surface. It is EXPORTED
// because it carries more than posts.Repository does — see NewPostRepository.
type PostRepository struct {
	db *sql.DB
	accountRestriction
}

// postViewSelectColumns is the ordered SELECT list for hydrating a posts.PostView row.
// It MUST stay byte-aligned with the positional Scan in scanPostView. It is the single
// source of truth shared by GetViewsByURIs, GetByAuthor, and the shared feed
// PostHydrator (feedgen_hydrator.go), so the column order can only be defined
// in one place and the queries cannot drift apart and silently mis-scan.
//
// Displayed upvote/downvote counts fold in the bridge-asserted aggregates
// (upvote_count + bridged_upvote_count, etc.) so federated/bridged content shows the
// origin platform's votes. score is already stored inclusive of bridged aggregates, so
// it is selected as-is.
//
// author_handle is COALESCEd to the author DID because the users join is a LEFT
// join (a federated author with no users row must not vanish, docs/POSTS.md §5.3), so
// u.handle is NULL for an unindexed author; the comment read path does the same
// (comment_repo.go). a.status and a.acceptance_uri come from the admission LEFT
// join every display query splices in via visiblePostsJoin — they carry the
// per-community admission context an author's own view renders, and are NULL for
// legacy/bridged rows that hold no admission.
//
// The author origin columns are COALESCEd to an empty string so a NULL (native author)
// and a cleared column both scan to "", which omitempty drops.
var postViewSelectColumns = postViewColumns("a.status", "c.avatar_cid", "NULL::text", "NULL::text")

// authorPostViewSelectColumns is postViewSelectColumns for the queries that
// filter with authorVisiblePostsJoin: a post in a community under an active
// instance removal made by the authority authorityExpr names reads with
// status "removed", the only way its author can see it, and without the
// removed community's avatar, which the community's own view withholds too.
// A post the community itself removed carries that removal's code and reason
// (postView.communityRemoval); one shown as removed only because the community
// is instance-removed carries neither.
func authorPostViewSelectColumns(authorityExpr string) string {
	communityRemoved := communityRemovedSQL("p.community_did", authorityExpr)
	removedByCommunity := `CASE WHEN ` + communityRemoved + ` THEN NULL WHEN a.status = '` + string(posts.AdmissionStatusRemoved) + `' THEN `
	return postViewColumns(
		`CASE WHEN `+communityRemoved+` THEN '`+string(posts.AdmissionStatusRemoved)+`' ELSE a.status END`,
		`CASE WHEN `+communityRemoved+` THEN NULL ELSE c.avatar_cid END`,
		removedByCommunity+`a.decision_code END`,
		removedByCommunity+`a.removal_reason END`)
}

// postViewColumns is the postViewSelectColumns list with admissionStatusExpr
// as the admission_status column, communityAvatarExpr as the community_avatar
// column, and removalCodeExpr and removalReasonExpr as the community removal
// columns.
func postViewColumns(admissionStatusExpr, communityAvatarExpr, removalCodeExpr, removalReasonExpr string) string {
	return `
		p.uri, p.cid, p.rkey,
		p.author_did, COALESCE(u.handle, p.author_did) as author_handle, u.display_name as author_display_name, u.avatar_cid as author_avatar, u.pds_url as author_pds_url,
		COALESCE(u.origin, '') as author_origin, COALESCE(u.origin_username, '') as author_origin_username, COALESCE(u.origin_software, '') as author_origin_software,
		(COALESCE(u.origin_bot, false) OR EXISTS(SELECT 1 FROM aggregators ag WHERE ag.did = p.author_did)) as author_aggregator,
		p.community_did, c.handle as community_handle, c.name as community_name, ` + communityAvatarExpr + ` as community_avatar, c.pds_url as community_pds_url, c.origin as community_origin, COALESCE(c.origin_software, '') as community_origin_software, COALESCE(c.hosted_by_did, '') as community_hosted_by_did,
		p.title, p.content, p.content_facets, p.embed, p.content_labels,
		p.created_at, p.edited_at, p.indexed_at,
		p.upvote_count + p.bridged_upvote_count AS upvote_count, p.downvote_count + p.bridged_downvote_count AS downvote_count, p.score, p.comment_count,
		` + admissionStatusExpr + ` AS admission_status, a.acceptance_uri AS admission_acceptance_uri,
		` + removalCodeExpr + ` AS community_removal_code, ` + removalReasonExpr + ` AS community_removal_reason,
		(SELECT jsonb_agg(jsonb_build_object('value', labels.value, 'sources', labels.sources) ORDER BY labels.value)
		 FROM (
			SELECT d.value,
				jsonb_agg(jsonb_build_object(
					'authorityDid', d.authority_did,
					'scope', jsonb_build_object('kind', d.scope_kind) ||
						CASE WHEN d.scope_community_did IS NOT NULL
							THEN jsonb_build_object('communityDid', d.scope_community_did)
							ELSE '{}'::jsonb END
				) ORDER BY d.authority_did, d.scope_kind, d.scope_community_did) AS sources
			FROM moderation_decisions d
			WHERE d.subject_uri = p.uri AND d.kind = 'label' AND d.active
			GROUP BY d.value
		 ) labels) AS active_content_labels`
}

// NewPostRepository creates a new PostgreSQL post repository.
//
// It returns the CONCRETE type, not posts.Repository, and that is load-bearing
// rather than stylistic: VisibleHeaderView — the viewer-aware, admission-aware
// header lookup the comment thread endpoint must go through — is not on
// posts.Repository, so a constructor returning the interface would erase it and
// leave callers that need the gated read unable to reach it. Callers that only
// want the interface still get it by assignment; the ones that need the gate get
// a compile error instead of a silent downgrade.
//
// Its read paths hide the posts of accounts restricted by the
// WithAccountRestrictionAuthority option's instance from every viewer but
// their author.
func NewPostRepository(db *sql.DB, options ...AccountRestrictionOption) *PostRepository {
	return &PostRepository{db: db, accountRestriction: newAccountRestriction(options)}
}

// Compile-time proof that the concrete repository still satisfies the interface
// every consumer other than the comment header gate depends on.
var _ posts.Repository = (*PostRepository)(nil)

// Create inserts a new post into the posts table
// Called by Jetstream consumer after post is created on PDS
func (r *PostRepository) Create(ctx context.Context, post *posts.Post) error {
	// Serialize JSON fields for storage
	var facetsJSON, embedJSON sql.NullString

	if post.ContentFacets != nil {
		facetsJSON.String = *post.ContentFacets
		facetsJSON.Valid = true
	}

	if post.Embed != nil {
		embedJSON.String = *post.Embed
		embedJSON.Valid = true
	}

	// Store content labels as JSONB
	// post.ContentLabels contains com.atproto.label.defs#selfLabels JSON: {"values":[{"val":"nsfw","neg":false}]}
	// Store the full JSON blob to preserve the 'neg' field and future extensions
	var labelsJSON sql.NullString
	if post.ContentLabels != nil {
		labelsJSON.String = *post.ContentLabels
		labelsJSON.Valid = true
	}

	query := `
		INSERT INTO posts (
			uri, cid, rkey, author_did, community_did,
			title, content, content_facets, embed, content_labels,
			created_at, indexed_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, NOW()
		)
		RETURNING id, indexed_at
	`

	err := r.db.QueryRowContext(
		ctx, query,
		post.URI, post.CID, post.RKey, post.AuthorDID, post.CommunityDID,
		post.Title, post.Content, facetsJSON, embedJSON, labelsJSON,
		post.CreatedAt,
	).Scan(&post.ID, &post.IndexedAt)
	if err != nil {
		// Check for duplicate URI (post already indexed)
		if strings.Contains(err.Error(), "duplicate key") && strings.Contains(err.Error(), "posts_uri_key") {
			return fmt.Errorf("post already indexed: %s", post.URI)
		}

		// Check for a foreign key violation. fk_community is the only FK left
		// on posts: migration 034 dropped fk_author (author-owned posts — a
		// federated author may have no users row, and that must not block
		// indexing).
		if strings.Contains(err.Error(), "violates foreign key constraint") &&
			strings.Contains(err.Error(), "fk_community") {
			return fmt.Errorf("community DID not found: %s", post.CommunityDID)
		}

		return fmt.Errorf("failed to insert post: %w", err)
	}

	return nil
}

// rawIndexedRowColumns is the ordered SELECT list for an UNGATED raw post row,
// shared by GetRawIndexedRow and GetRawIndexedRowsByURIs so the two cannot drift
// apart. It must stay byte-aligned with scanRawIndexedRow's positional Scan.
const rawIndexedRowColumns = `
		p.id, p.uri, p.cid, p.rkey, p.author_did, p.community_did,
		p.title, p.content, p.content_facets, p.embed, p.content_labels,
		p.created_at, p.edited_at, p.indexed_at, p.deleted_at,
		p.upvote_count + p.bridged_upvote_count AS upvote_count, p.downvote_count + p.bridged_downvote_count AS downvote_count, p.score, p.comment_count`

// ════════════════════════════════════════════════════════════════════════════
// DANGER — GetRawIndexedRow IS NOT A DISPLAY READ.
//
// It is the ONLY post read in this file that applies NEITHER the admission
// visibility predicate NOR `deleted_at IS NULL`. It returns the full title and
// content of a post that is pending, rejected, moderator-removed, or
// soft-deleted by its own author.
//
// Misuse is SILENT. Unlike every gated query here it selects bare columns with
// no `a.` reference and no join, so a caller that reaches for it by mistake gets
// no compile error and no runtime error — just a hidden post's content on the
// wire. That is why it is named for the row it returns rather than for the
// lookup a reader would naturally ask for.
//
// If a reader will SEE the result, call one of these instead:
//   - GetViewsByURIs(ctx, uris, viewerDID)   — batch, hydrated, gated
//   - VisibleHeaderView(ctx, uri, viewerDID) — single post, hydrated, gated
//
// Legitimate callers are the ones that must see the row regardless of who may
// look at it: the admission decider (it DECIDES visibility, so it cannot depend
// on it), the ingestion/consumer paths, and post.get's removal-tombstone path,
// which re-checks deleted_at itself before emitting anything.
// ════════════════════════════════════════════════════════════════════════════
func (r *PostRepository) GetRawIndexedRow(ctx context.Context, uri string) (*posts.Post, error) {
	query := `SELECT` + rawIndexedRowColumns + `
		FROM posts p
		WHERE p.uri = $1`

	post, err := scanRawIndexedRow(r.db.QueryRowContext(ctx, query, uri), false)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, posts.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get post by URI: %w", err)
	}
	return post, nil
}

// AdmittedURIsForViewer returns the subset of uris whose post passes the
// viewer-bound admission half of the read-path visibility predicate
// (admittedPostsPredicate), ignoring active moderation removals. viewerDID is ""
// for an anonymous read. Soft-deleted rows are not filtered here; the caller
// already holds that state from the raw row.
func (r *PostRepository) AdmittedURIsForViewer(ctx context.Context, uris []string, viewerDID string) (map[string]bool, error) {
	admitted := make(map[string]bool)
	if len(uris) == 0 {
		return admitted, nil
	}
	joinSQL, whereSQL := admittedPostsPredicate("$2")
	rows, err := r.db.QueryContext(ctx, `SELECT p.uri FROM posts p`+joinSQL+`
		WHERE p.uri = ANY($1) AND `+whereSQL, pq.Array(uris), viewerDID)
	if err != nil {
		return nil, fmt.Errorf("fetch admitted post URIs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			return nil, fmt.Errorf("scan admitted post URI: %w", err)
		}
		admitted[uri] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate admitted post URIs: %w", err)
	}
	return admitted, nil
}

// ActiveRemovalsByURIs returns active removal sources keyed by subject URI.
func (r *PostRepository) ActiveRemovalsByURIs(ctx context.Context, uris []string) (map[string][]posts.RemovalSource, error) {
	removals := make(map[string][]posts.RemovalSource)
	if len(uris) == 0 {
		return removals, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT subject_uri, authority_did, scope_kind
		FROM moderation_decisions
		WHERE subject_uri = ANY($1) AND kind = 'removal' AND active
		ORDER BY subject_uri, authority_did, scope_kind, scope_community_did
	`, pq.Array(uris))
	if err != nil {
		return nil, fmt.Errorf("fetch active post removals: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var uri string
		var source posts.RemovalSource
		if err := rows.Scan(&uri, &source.AuthorityDID, &source.ScopeKind); err != nil {
			return nil, fmt.Errorf("scan active post removal: %w", err)
		}
		removals[uri] = append(removals[uri], source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active post removals: %w", err)
	}
	return removals, nil
}

// GetRawIndexedRowsByURIs is the batched GetRawIndexedRow. THE SAME DANGER
// APPLIES — read the banner above before calling it.
//
// URIs with no indexed row are absent from the returned map; that is not an
// error, it is the answer ("this URI is not indexed here"), and it is what lets
// the caller tell a genuine lookup FAILURE (a returned error) apart from a URI
// the AppView has never seen. Rows also carry community handle/name when the
// community exists; a missing community must not hide an indexed post. Rows
// carry the community's instance removal and the author's account restriction
// (accountRestrictedSQL), both under the repository's authority, and the
// post's admission status in its own community ("" with no admission row).
func (r *PostRepository) GetRawIndexedRowsByURIs(ctx context.Context, uris []string) (map[string]*posts.Post, error) {
	result := make(map[string]*posts.Post, len(uris))
	if len(uris) == 0 {
		return result, nil
	}

	// Bound through a single array parameter (= ANY($1)) rather than an
	// interpolated IN list, so the SQL stays fully parameterized and the plan is
	// cached regardless of batch size.
	query := `SELECT` + rawIndexedRowColumns + `, c.handle, c.name,
			` + communityRemovedSQL("p.community_did", "$2") + `,
			` + accountRestrictedSQL("p.author_did", "$2") + `,
			COALESCE(a.status, '')
		FROM posts p
		LEFT JOIN communities c ON c.did = p.community_did
		LEFT JOIN community_post_admissions a ON a.community_did = p.community_did AND a.post_uri = p.uri
		WHERE p.uri = ANY($1)`

	rows, err := r.db.QueryContext(ctx, query, pq.Array(uris), r.authorityDID)
	if err != nil {
		return nil, fmt.Errorf("failed to query raw post rows by URIs: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Warn("failed to close rows", "error", err)
		}
	}()

	for rows.Next() {
		post, err := scanRawIndexedRow(rows, true)
		if err != nil {
			return nil, fmt.Errorf("failed to scan raw post row: %w", err)
		}
		result[post.URI] = post
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating raw post rows: %w", err)
	}

	return result, nil
}

// rowScanner is the Scan surface shared by *sql.Row and *sql.Rows, so one scan
// body serves both the single-row and batched raw reads.
type rowScanner interface {
	Scan(dest ...interface{}) error
}

// scanRawIndexedRow scans one rawIndexedRowColumns row into a posts.Post. The
// Scan order below MUST stay byte-aligned with that column list.
func scanRawIndexedRow(row rowScanner, withCommunity bool) (*posts.Post, error) {
	var post posts.Post
	var facetsJSON, embedJSON, labelsJSON sql.NullString
	var communityHandle, communityName sql.NullString

	columns := []interface{}{
		&post.ID, &post.URI, &post.CID, &post.RKey,
		&post.AuthorDID, &post.CommunityDID,
		&post.Title, &post.Content, &facetsJSON, &embedJSON, &labelsJSON,
		&post.CreatedAt, &post.EditedAt, &post.IndexedAt, &post.DeletedAt,
		&post.UpvoteCount, &post.DownvoteCount, &post.Score, &post.CommentCount,
	}
	if withCommunity {
		columns = append(columns, &communityHandle, &communityName, &post.CommunityRemoved, &post.AuthorRestricted, &post.CommunityStatus)
	}
	err := row.Scan(columns...)
	if err != nil {
		return nil, err
	}

	// Convert SQL types back to Go types
	if facetsJSON.Valid {
		post.ContentFacets = &facetsJSON.String
	}
	if embedJSON.Valid {
		post.Embed = &embedJSON.String
	}
	if labelsJSON.Valid {
		// Labels are stored as JSONB containing full com.atproto.label.defs#selfLabels structure
		post.ContentLabels = &labelsJSON.String
	}
	if communityHandle.Valid {
		post.CommunityHandle = communityHandle.String
	}
	if communityName.Valid {
		post.CommunityName = communityName.String
	}

	return &post, nil
}

// GetViewsByURIs retrieves full post views for a set of canonical (DID-based) AT-URIs
// VISIBLE to viewerDID.
// Returns a map keyed by URI; URIs that are missing, soft-deleted or hidden from this
// viewer are simply absent from the map (the caller emits notFoundPost markers for
// those, or upgrades a standing removal to a #removedPost tombstone).
// Row scanning goes through the shared scanPostView, whose Scan order is kept aligned
// with the single source of truth for the SELECT list, postViewSelectColumns.
// Backs the social.coves.community.post.get endpoint (feed hydration + permalinks).
func (r *PostRepository) GetViewsByURIs(ctx context.Context, uris []string, viewerDID string) (map[string]*posts.PostView, error) {
	result := make(map[string]*posts.PostView, len(uris))
	if len(uris) == 0 {
		return result, nil
	}

	// The URI set is bound through a single array parameter (= ANY($1)) rather
	// than an interpolated IN list, so the SQL stays fully parameterized and the
	// plan is cached regardless of batch size.
	//
	// The visibility gate runs with the CALLER's viewer bound to $2. An anonymous
	// permalink read passes "" and sees accepted posts (plus legacy/bridged rows)
	// only; a pending/rejected/removed post is absent from the result, which the
	// service renders as notFoundPost — or, for a removal, upgrades to a
	// #removedPost tombstone from the admission row. An AUTHOR passing their own
	// DID additionally reaches their own non-accepted posts, which is what keeps
	// post.get agreeing with actor.getPosts, the feeds and the getComments thread
	// header about a post the author can see (docs/POSTS.md §6.2). "" is fail-closed, so a
	// caller that has no viewer to offer degrades to the public answer rather
	// than to an ungated one.
	visJoin, visWhere := authorVisiblePostsJoin(2, 3)
	query := `
		SELECT` + authorPostViewSelectColumns("$3") + `
		FROM posts p
		LEFT JOIN users u ON p.author_did = u.did
		INNER JOIN communities c ON p.community_did = c.did` + visJoin + `
		WHERE p.uri = ANY($1) AND p.deleted_at IS NULL AND ` + visWhere

	rows, err := r.db.QueryContext(ctx, query, pq.Array(uris), viewerDID, r.authorityDID)
	if err != nil {
		return nil, fmt.Errorf("failed to query posts by URIs: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Warn("failed to close rows", "error", err)
		}
	}()

	for rows.Next() {
		postView, err := scanPostView(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan post: %w", err)
		}
		result[postView.URI] = postView
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating posts results: %w", err)
	}

	return result, nil
}

// VisibleHeaderView returns the hydrated view of a single post IFF it is visible
// to viewerDID under the read-path predicate, and nil when it is hidden (or does
// not exist).
//
// It is the SINGLE-post companion to GetViewsByURIs — same predicate, same
// viewer threading, one URI and one row instead of a batch and a map. getComments
// needs both halves it gives — a VIEWER (so an author reaches their own pending
// post's thread header) and the HYDRATED view (so the served header carries
// status/acceptanceUri, docs/POSTS.md §6.2). It is not on posts.Repository; the comment
// service names it in comments.PostReader instead, so a repository that lacks it
// fails to compile at the wiring site. That is deliberate: the earlier optional
// type assertion here failed OPEN, and any future decorator satisfying only
// posts.Repository would have silently disabled the gate.
//
// It runs the SAME predicate as every other display query — visiblePostsJoin,
// admission status + pinned-CID + collection fail-closed + author self-view — and
// the same deleted_at filter and scanPostView hydration, so the thread header can
// never diverge from post.get or the feeds on what is visible.
func (r *PostRepository) VisibleHeaderView(ctx context.Context, uri, viewerDID string) (*posts.PostView, error) {
	visJoin, visWhere := authorVisiblePostsJoin(2, 3)
	query := `
		SELECT` + authorPostViewSelectColumns("$3") + `
		FROM posts p
		LEFT JOIN users u ON p.author_did = u.did
		INNER JOIN communities c ON p.community_did = c.did` + visJoin + `
		WHERE p.uri = $1 AND p.deleted_at IS NULL AND ` + visWhere

	rows, err := r.db.QueryContext(ctx, query, uri, viewerDID, r.authorityDID)
	if err != nil {
		return nil, fmt.Errorf("failed to query visible post header: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Warn("failed to close rows", "error", err)
		}
	}()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("error iterating visible post header: %w", err)
		}
		return nil, nil
	}

	postView, err := scanPostView(rows)
	if err != nil {
		return nil, fmt.Errorf("failed to scan visible post header: %w", err)
	}
	return postView, nil
}

// GetByAuthor retrieves posts by author with filtering and pagination
// Supports filter options: posts_with_replies (default), posts_no_replies, posts_with_media
// Uses cursor-based pagination with created_at + uri for stable ordering
// Returns []*PostView, next cursor, and error
func (r *PostRepository) GetByAuthor(ctx context.Context, req posts.GetAuthorPostsRequest) ([]*posts.PostView, *string, error) {
	// Build WHERE clauses based on filters
	whereConditions := []string{
		"p.author_did = $1",
		"p.deleted_at IS NULL",
	}
	args := []interface{}{req.ActorDID}
	paramIndex := 2

	// Optional community filter
	if req.Community != "" {
		whereConditions = append(whereConditions, fmt.Sprintf("p.community_did = $%d", paramIndex))
		args = append(args, req.Community)
		paramIndex++
	}

	// Filter by post type
	// Design note: Coves architecture separates posts from comments (unlike Bluesky where
	// posts can be replies to other posts). The posts_no_replies filter exists for API
	// compatibility with Bluesky's getAuthorFeed, but is intentionally a no-op in Coves
	// since all Coves posts are top-level (comments are stored in a separate table).
	switch req.Filter {
	case posts.FilterPostsWithMedia:
		whereConditions = append(whereConditions, "p.embed IS NOT NULL")
	case posts.FilterPostsNoReplies:
		// No-op: All Coves posts are top-level; comments are in the comments table.
		// This filter exists for Bluesky API compatibility.
	case posts.FilterPostsWithReplies, "":
		// Default: return all posts (no additional filter needed)
	}

	// Build cursor filter for pagination
	cursorFilter, cursorArgs, cursorErr := r.parseAuthorPostsCursor(req.Cursor, paramIndex)
	if cursorErr != nil {
		return nil, nil, cursorErr
	}
	if cursorFilter != "" {
		whereConditions = append(whereConditions, cursorFilter)
		args = append(args, cursorArgs...)
		paramIndex += len(cursorArgs)
	}

	// The admission visibility gate, threading the viewer DID. A stranger (or the
	// anonymous public) sees the author's accepted posts only; the author
	// themselves ($viewer = ActorDID) additionally sees their own pending /
	// rejected / removed posts, which is how a profile renders per-community
	// status (docs/POSTS.md §6.2). This is the alternate-endpoint the feed gate is
	// worthless without: an author feed showing ungated content leaks exactly
	// what the community feed hides.
	visibilityParam := paramIndex
	visJoin, visWhere := authorVisiblePostsJoin(visibilityParam, visibilityParam+1)
	whereConditions = append(whereConditions, visWhere)
	args = append(args, req.ViewerDID, r.authorityDID)
	paramIndex += 2

	// Add limit to args
	limit := req.Limit
	if limit <= 0 {
		limit = 50 // default
	}
	if limit > 100 {
		limit = 100 // max
	}
	args = append(args, limit+1) // +1 to check for next page

	whereClause := strings.Join(whereConditions, " AND ")

	query := fmt.Sprintf(`
		SELECT %s
		FROM posts p
		LEFT JOIN users u ON p.author_did = u.did
		INNER JOIN communities c ON p.community_did = c.did%s
		WHERE %s
		ORDER BY p.created_at DESC, p.uri DESC
		LIMIT $%d
	`, authorPostViewSelectColumns(fmt.Sprintf("$%d", visibilityParam+1)), visJoin, whereClause, paramIndex)

	// Execute query
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to query author posts: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Warn("failed to close rows", "error", err)
		}
	}()

	// Scan results
	var postViews []*posts.PostView
	for rows.Next() {
		postView, err := scanPostView(rows)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to scan author post: %w", err)
		}
		postViews = append(postViews, postView)
	}

	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("error iterating author posts results: %w", err)
	}

	// Handle pagination cursor
	var cursor *string
	if len(postViews) > limit && limit > 0 {
		postViews = postViews[:limit]
		lastPost := postViews[len(postViews)-1]
		cursorStr := r.buildAuthorPostsCursor(lastPost)
		cursor = &cursorStr
	}

	return postViews, cursor, nil
}

// parseAuthorPostsCursor decodes pagination cursor for author posts
// Cursor format: base64(created_at|uri)
// Uses simple | delimiter since this is an internal cursor (not signed like feed cursors)
// Returns filter clause, arguments, and error. Error is returned for malformed cursors
// to provide clear feedback rather than silently returning the first page.
func (r *PostRepository) parseAuthorPostsCursor(cursor *string, paramOffset int) (string, []interface{}, error) {
	if cursor == nil || *cursor == "" {
		return "", nil, nil
	}
	createdAt, uri, err := decodeTimeURICursor(*cursor)
	if err != nil {
		return "", nil, err
	}

	// Use composite key comparison for stable cursor pagination
	// (created_at, uri) < (cursor_created_at, cursor_uri)
	filter := fmt.Sprintf("(p.created_at < $%d OR (p.created_at = $%d AND p.uri < $%d))",
		paramOffset, paramOffset, paramOffset+1)
	return filter, []interface{}{createdAt, uri}, nil
}

// decodeTimeURICursor decodes a base64url(created_at|uri) pagination cursor,
// returning posts.ErrInvalidCursor for a cursor that is not well formed.
func decodeTimeURICursor(cursor string) (createdAt, uri string, err error) {
	// Validate cursor size to prevent DoS via massive base64 strings
	const maxCursorSize = 512
	if len(cursor) > maxCursorSize {
		return "", "", fmt.Errorf("%w: cursor exceeds maximum length", posts.ErrInvalidCursor)
	}

	// Decode base64 cursor
	decoded, err := base64.URLEncoding.DecodeString(cursor)
	if err != nil {
		return "", "", fmt.Errorf("%w: invalid base64 encoding", posts.ErrInvalidCursor)
	}

	// Parse cursor: created_at|uri
	parts := strings.Split(string(decoded), "|")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("%w: malformed cursor format", posts.ErrInvalidCursor)
	}
	createdAt, uri = parts[0], parts[1]

	// Validate timestamp format
	if _, err := time.Parse(time.RFC3339Nano, createdAt); err != nil {
		return "", "", fmt.Errorf("%w: invalid timestamp in cursor", posts.ErrInvalidCursor)
	}

	// Validate URI format (must be AT-URI)
	if !strings.HasPrefix(uri, "at://") {
		return "", "", fmt.Errorf("%w: invalid URI format in cursor", posts.ErrInvalidCursor)
	}
	return createdAt, uri, nil
}

// buildAuthorPostsCursor creates pagination cursor from last post
// Cursor format: base64(created_at|uri)
func (r *PostRepository) buildAuthorPostsCursor(post *posts.PostView) string {
	cursorStr := fmt.Sprintf("%s|%s", post.CreatedAt.Format(time.RFC3339Nano), post.URI)
	return base64.URLEncoding.EncodeToString([]byte(cursorStr))
}

// SoftDelete marks a post as deleted by setting deleted_at and deactivates the
// post's blob references in the same transaction (posts row first, then
// blob_references, the consumer's lock order).
// Idempotent: Returns success if post already deleted or doesn't exist
func (r *PostRepository) SoftDelete(ctx context.Context, uri string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin soft delete transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		UPDATE posts
		SET deleted_at = NOW()
		WHERE uri = $1 AND deleted_at IS NULL
	`, uri); err != nil {
		return fmt.Errorf("failed to soft delete post: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE blob_references
		SET active = false, updated_at = NOW()
		WHERE subject_uri = $1 AND active
	`, uri); err != nil {
		return fmt.Errorf("failed to deactivate blob references of soft-deleted post: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit soft delete: %w", err)
	}
	return nil
}

// scanPostView scans a database row into a PostView. Shared by GetByAuthor,
// GetViewsByURIs, and the shared feed PostHydrator, which all SELECT
// postViewSelectColumns; the Scan order below MUST stay byte-aligned with that column
// list. extraDest receives any columns a caller appends after postViewSelectColumns
// (the feed queries append hot_rank).
func scanPostView(rows *sql.Rows, extraDest ...interface{}) (*posts.PostView, error) {
	var (
		postView          posts.PostView
		authorView        posts.AuthorView
		communityRef      posts.CommunityRef
		title, content    sql.NullString
		facets, embed     sql.NullString
		labelsJSON        sql.NullString
		editedAt          sql.NullTime
		authorDisplayName sql.NullString
		authorAvatar      sql.NullString
		authorPDSURL      sql.NullString
		communityHandle   sql.NullString
		communityAvatar   sql.NullString
		communityPDSURL   sql.NullString
		communityOrigin   sql.NullString
		communityHostedBy string
		admissionStatus   sql.NullString
		acceptanceURI     sql.NullString
		removalCode       sql.NullString
		removalReason     sql.NullString
		activeLabelsJSON  sql.NullString
	)

	dest := []interface{}{
		&postView.URI, &postView.CID, &postView.RKey,
		&authorView.DID, &authorView.Handle, &authorDisplayName, &authorAvatar, &authorPDSURL,
		&authorView.Origin, &authorView.OriginUsername, &authorView.OriginSoftware,
		&authorView.Aggregator,
		&communityRef.DID, &communityHandle, &communityRef.Name, &communityAvatar, &communityPDSURL, &communityOrigin, &communityRef.OriginSoftware, &communityHostedBy,
		&title, &content, &facets, &embed, &labelsJSON,
		&postView.CreatedAt, &editedAt, &postView.IndexedAt,
		&postView.UpvoteCount, &postView.DownvoteCount, &postView.Score, &postView.CommentCount,
		&admissionStatus, &acceptanceURI, &removalCode, &removalReason, &activeLabelsJSON,
	}
	dest = append(dest, extraDest...)

	if err := rows.Scan(dest...); err != nil {
		return nil, err
	}

	// Build author view with profile hydration (avatar_small preset, same as community avatars)
	if authorDisplayName.Valid && authorDisplayName.String != "" {
		authorView.DisplayName = &authorDisplayName.String
	}
	if avatarURL := blobs.HydrateImageURL(blobs.GetImageURLConfig(), authorPDSURL.String, authorView.DID, authorAvatar.String, "avatar_small"); avatarURL != "" {
		authorView.Avatar = &avatarURL
	}
	// CARRIED, not just used for the avatar above. A postv2 post's media lives
	// in the AUTHOR's repository, so the blob transform needs to know which
	// server holds it; this column has always been selected and always dropped
	// here, which would leave every author-owned post's images addressed to an
	// empty host.
	authorView.PDSURL = authorPDSURL.String
	postView.Author = &authorView

	// Build community ref
	if communityHandle.Valid {
		communityRef.Handle = communityHandle.String
	}
	// Hydrate avatar CID to URL using image proxy config (avatar_small preset for post views)
	if avatarURL := blobs.HydrateImageURL(blobs.GetImageURLConfig(), communityPDSURL.String, communityRef.DID, communityAvatar.String, "avatar_small"); avatarURL != "" {
		communityRef.Avatar = &avatarURL
	}
	if communityPDSURL.Valid {
		communityRef.PDSURL = communityPDSURL.String
	}
	// Same fallback the community views apply (Community.EffectiveOrigin):
	// native rows indexed before the origin column existed carry NULL, and
	// clients build /c/{name}@{origin} links from this ref.
	if origin := communityOrigin.String; origin != "" {
		communityRef.Origin = &origin
	} else if derived := communities.DeriveOrigin(communityRef.Handle, communityRef.Name, communityHostedBy); derived != "" {
		communityRef.Origin = &derived
	}
	postView.Community = &communityRef

	// Set optional fields
	if editedAt.Valid {
		postView.EditedAt = &editedAt.Time
	}

	// Per-community admission context (docs/POSTS.md §6.2). Present on any row the
	// visibility predicate returned that carries an admission decision — every
	// accepted post, and an author's own non-accepted posts on their profile.
	// Absent (NULL) for legacy/bridged rows, which omit it on the wire.
	if admissionStatus.Valid {
		postView.Status = admissionStatus.String
	}
	if acceptanceURI.Valid {
		postView.AcceptanceURI = acceptanceURI.String
	}
	// Selected only on the author's own view of a post its community removed.
	if removalCode.Valid {
		postView.CommunityRemoval = &posts.CommunityRemoval{Code: removalCode.String, Reason: removalReason.String}
	}
	if activeLabelsJSON.Valid {
		var labels []posts.ContentLabelView
		if err := json.Unmarshal([]byte(activeLabelsJSON.String), &labels); err != nil {
			return nil, fmt.Errorf("decode active post labels for %s: %w", postView.URI, err)
		}
		// Clear holds only because every caller filters with visiblePostsPredicate.
		postView.Moderation = &posts.ModerationView{State: posts.ModerationViewStateClear, ContentLabels: labels}
	}

	// Parse facets JSON into local variable (will be added to record below)
	// Log errors but continue - malformed optional fields shouldn't break the response
	var facetArray []interface{}
	if facets.Valid {
		if err := json.Unmarshal([]byte(facets.String), &facetArray); err != nil {
			slog.Warn("failed to parse facets JSON",
				"post_uri", postView.URI,
				"error", err,
			)
		}
	}

	// Parse embed JSON
	// Log errors but continue - malformed optional fields shouldn't break the response
	if embed.Valid {
		var embedData interface{}
		if err := json.Unmarshal([]byte(embed.String), &embedData); err != nil {
			slog.Warn("failed to parse embed JSON",
				"post_uri", postView.URI,
				"error", err,
			)
		} else {
			postView.Embed = embeds.ServableEmbed(embedData)
		}
	}

	// Build stats
	postView.Stats = &posts.PostStats{
		Upvotes:      postView.UpvoteCount,
		Downvotes:    postView.DownvoteCount,
		Score:        postView.Score,
		CommentCount: postView.CommentCount,
	}

	// Build the record (required by lexicon).
	//
	// THE SHAPE FOLLOWS THE URI, because the two post collections are different
	// records rather than two spellings of one. A postv2 record lives in the
	// AUTHOR's repo and has NO author field — its removal is what makes
	// authorship unforgeable (§3.1) — so synthesising one here would hand every
	// reader back exactly the field the flip deleted, and a client that trusted
	// it would be trusting a value this AppView made up.
	collection := posts.CollectionOfPostURI(postView.URI)
	if collection == "" {
		collection = legacyPostCollection
	}
	record := map[string]interface{}{
		"$type":     collection,
		"community": communityRef.DID,
		"createdAt": postView.CreatedAt.Format(time.RFC3339),
	}
	if collection == legacyPostCollection {
		// The deprecated community-repo record DOES carry an author field, and
		// it is part of the record a client may verify against the repo.
		record["author"] = authorView.DID
	}

	// Add optional fields to record if present
	if title.Valid {
		record["title"] = title.String
	}
	if content.Valid {
		record["content"] = content.String
	}
	// Add facets to record if present
	if facetArray != nil {
		record["facets"] = facetArray
	}
	// Decode the stored embed a second time rather than aliasing postView.Embed.
	// The lexicon calls `record` the post record verbatim, and the handlers
	// hydrate postView.Embed in place into its #view shape (blob refs become
	// image-proxy URLs) — sharing one map would silently rewrite the record too,
	// leaving it claiming a record $type while carrying view-shaped fields.
	if embed.Valid {
		var recordEmbed interface{}
		if err := json.Unmarshal([]byte(embed.String), &recordEmbed); err != nil {
			// The same bytes decoded successfully a few lines above, so reaching
			// here means something stranger than malformed input. Logged rather
			// than dropped silently: the alternative is a post whose record is
			// missing its embed with nothing anywhere recording why.
			slog.Warn("failed to parse embed JSON for record",
				"post_uri", postView.URI,
				"error", err,
			)
		} else {
			record["embed"] = recordEmbed
		}
	}
	if labelsJSON.Valid {
		// Labels are stored as JSONB containing full com.atproto.label.defs#selfLabels structure
		var selfLabels posts.SelfLabels
		if err := json.Unmarshal([]byte(labelsJSON.String), &selfLabels); err != nil {
			slog.Warn("failed to parse labels JSON",
				"post_uri", postView.URI,
				"error", err,
			)
		} else {
			record["labels"] = selfLabels
		}
	}

	postView.Record = record

	return &postView, nil
}
