package postgres

import (
	"context"
	"fmt"

	"github.com/lib/pq"

	"Coves/internal/core/comments"
	"Coves/internal/core/saves"
)

// SavedTargets requires a public post even for its author. Resolve exact URIs
// only. A comment's parent chain must reach that same post through visible
// comments; a missing link, cycle or conflicting root cannot establish this.
func (r *PostRepository) SavedTargets(ctx context.Context, uris []string, viewer string) (map[string]comments.SavedSubjectRef, error) {
	join, visible := visiblePostsPredicate(anonymousViewerSQL, "$3")
	query := `WITH targets AS (
		SELECT uri, cid, uri AS post_uri, 'post' AS kind FROM posts WHERE uri = ANY($1)
		UNION ALL
		SELECT c.uri, c.cid, c.root_uri, 'comment' FROM comments c
		WHERE c.uri = ANY($1) AND (` + commentChainSQL("c") + `
			SELECT bool_or(chain.parent_uri = c.root_uri) AND bool_and(
				link.root_uri = c.root_uri AND link.deleted_at IS NULL AND link.hide_reason IS NULL
				AND NOT ` + accountRestrictedSQL("link.commenter_did", "$3") + `
				AND NOT EXISTS (SELECT 1 FROM moderation_decisions d
					WHERE d.subject_uri = link.uri AND d.kind = 'removal' AND d.active)
				AND NOT EXISTS (SELECT 1 FROM user_blocks
					WHERE blocker_did = $2 AND blocked_did = link.commenter_did))
			FROM chain JOIN comments link ON link.uri = chain.uri)
	)
	SELECT t.uri, t.cid, t.kind, p.uri, p.cid, p.community_did FROM targets t
	JOIN posts p ON p.uri = t.post_uri
	JOIN communities place ON place.did = p.community_did ` + join + `
	WHERE place.visibility = 'public' AND p.deleted_at IS NULL AND ` + visible + `
	AND NOT EXISTS (SELECT 1 FROM user_blocks WHERE blocker_did = $2 AND blocked_did = p.author_did)`
	rows, err := r.db.QueryContext(ctx, query, pq.Array(uris), viewer, r.authorityDID)
	if err != nil {
		return nil, fmt.Errorf("query saved targets: %w", err)
	}
	defer func() { _ = rows.Close() }()
	refs := make(map[string]comments.SavedSubjectRef)
	for rows.Next() {
		var ref comments.SavedSubjectRef
		if err := rows.Scan(&ref.URI, &ref.CID, &ref.Kind, &ref.RootURI, &ref.RootCID, &ref.CommunityDID); err != nil {
			return nil, fmt.Errorf("scan saved target: %w", err)
		}
		refs[ref.URI] = ref
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read saved targets: %w", err)
	}
	return refs, nil
}

// SavedIdentities reads the same enrollment and record namespace as the
// grouped page, independently of the page filter and cursor.
func (r *PostRepository) SavedIdentities(ctx context.Context, w saves.GrantWork, uris []string) (map[string][]saves.Identity, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT subject_uri, rkey, cid FROM saves_records
		WHERE owner_did=$1 AND origin=$2 AND incarnation=$3 AND generation=$4
		AND space_uri=$5 AND writer_did=$1 AND collection='social.coves.feed.bookmark'
		AND subject_uri=ANY($6)`, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation,
		saves.SpaceURI(w.OwnerDID), pq.Array(uris))
	if err != nil {
		return nil, fmt.Errorf("query saved identities: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make(map[string][]saves.Identity)
	for rows.Next() {
		var uri string
		var id saves.Identity
		if err := rows.Scan(&uri, &id.Key, &id.CID); err != nil {
			return nil, fmt.Errorf("scan saved identity: %w", err)
		}
		result[uri] = append(result[uri], id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read saved identities: %w", err)
	}
	return result, nil
}
