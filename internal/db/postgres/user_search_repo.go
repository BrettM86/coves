package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"Coves/internal/core/users"
)

// actorSearchSubstringMinimumRunes is the shortest query that matches inside
// a field; shorter queries match only at the start of one.
const actorSearchSubstringMinimumRunes = 3

// userSearchRepository finds accounts for social.coves.actor.searchActors and
// searchActorsTypeahead.
type userSearchRepository struct {
	db                 *sql.DB
	cursorSecret       string
	accountRestriction accountRestriction
}

// NewUserSearchRepository creates the people-search repository. The cursor
// secret signs the page cursors it mints.
func NewUserSearchRepository(db *sql.DB, cursorSecret string, options ...AccountRestrictionOption) users.ActorSearchRepository {
	return &userSearchRepository{db: db, cursorSecret: cursorSecret, accountRestriction: newAccountRestriction(options)}
}

// SearchActors returns one page of accounts matching query.Query, which the
// service has already normalized (trimmed, bidi controls removed, one leading
// @ dropped, lower-cased); it is matched as given.
//
// An account matches when its handle, display name or origin username starts
// with the query, or, for a query of 3 or more runes, when the handle's first
// label (the part before the first dot), the display name or the origin
// username contains it, so a fragment of a bridge host's domain does not match
// every bridged handle; a query of
// the form name@host also matches a bridged account whose origin username is
// name and whose origin starts with host. LIKE metacharacters in the query are
// literal. Rows rank by tier (1 exact: the full handle, the handle's first
// label, the origin username or name@host; 2 prefix; 3 substring), then native
// accounts (no origin: NULL or empty) first, then the highest trigram
// similarity of the three fields, then handle and DID in byte order.
//
// Restricted accounts (except to themselves), erased accounts and DIDs that
// have a communities row are excluded before ranking and LIMIT. Blocks do not
// hide anyone. A cursor that fails to decode for this query wraps
// users.ErrInvalidCursor. query.Limit is used as given (the handler bounds it).
func (r *userSearchRepository) SearchActors(ctx context.Context, query users.ActorSearchQuery) ([]*users.User, *string, error) {
	scope := actorSearchScope{Query: query.Query}

	args := make([]any, 0, 16)
	bind := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}

	escaped := escapeLikePattern(query.Query)
	queryParam := bind(query.Query)
	prefixParam := bind(escaped + "%")
	viewerExpr := bind(query.ViewerDID)
	authorityExpr := bind(r.accountRestriction.authorityDID)

	exact := []string{
		"lower(u.handle) = " + queryParam,
		"lower(u.origin_username) = " + queryParam,
	}
	// A handle's first label never contains a dot, so a dotted query can only
	// be an exact full handle.
	if !strings.Contains(query.Query, ".") {
		exact = append(exact, "lower(u.handle) LIKE "+bind(escaped+".%"))
	}
	prefix := fmt.Sprintf("(lower(u.handle) LIKE %[1]s OR lower(u.display_name) LIKE %[1]s OR lower(u.origin_username) LIKE %[1]s)", prefixParam)
	matches := []string{prefix}

	if name, host, ok := splitActorSearchNameAtHost(query.Query); ok {
		nameAtHost := fmt.Sprintf("(lower(u.origin_username) = %s AND lower(u.origin) LIKE %s)",
			bind(name), bind(escapeLikePattern(host)+"%"))
		exact = append(exact, nameAtHost)
		matches = append(matches, nameAtHost)
	}
	if utf8.RuneCountInString(query.Query) >= actorSearchSubstringMinimumRunes {
		// ILIKE so the trigram GIN indexes serve it (the handle's index is on
		// this same split_part expression); the query is already lower-case.
		matches = append(matches, fmt.Sprintf("(split_part(u.handle, '.', 1) ILIKE %[1]s OR u.display_name ILIKE %[1]s OR u.origin_username ILIKE %[1]s)",
			bind("%"+escaped+"%")))
	}

	keyset := "TRUE"
	if query.Cursor != nil && *query.Cursor != "" {
		key, err := decodeActorSearchCursor(r.cursorSecret, scope, *query.Cursor)
		if err != nil {
			return nil, nil, err
		}
		nativeRank := 1
		if key.Native {
			nativeRank = 0
		}
		// Similarity sorts descending, so it is compared negated; it is
		// compared as real, the type the cursor carries, so a row equals its
		// own cursor key exactly.
		keyset = fmt.Sprintf(`(ranked.tier, ranked.native_rank, -ranked.similarity, ranked.handle COLLATE "C", ranked.did COLLATE "C")
			> (%s::int, %s::int, -(%s::real), %s COLLATE "C", %s COLLATE "C")`,
			bind(key.Tier), bind(nativeRank), bind(key.Similarity), bind(key.Handle), bind(key.DID))
	}

	limit := query.Limit
	limitParam := bind(limit + 1) // +1 to check for a next page

	statement := fmt.Sprintf(`
		SELECT ranked.did, ranked.handle, ranked.pds_url,
			COALESCE(ranked.display_name, ''), COALESCE(ranked.avatar_cid, ''),
			COALESCE(ranked.origin, ''), COALESCE(ranked.origin_username, ''),
			COALESCE(ranked.origin_url, ''), COALESCE(ranked.origin_software, ''),
			ranked.origin_bot OR EXISTS (SELECT 1 FROM aggregators a WHERE a.did = ranked.did),
			ranked.tier, ranked.native_rank, ranked.similarity
		FROM (
			SELECT u.did, u.handle, u.pds_url, u.display_name, u.avatar_cid,
				u.origin, u.origin_username, u.origin_url, u.origin_software, u.origin_bot,
				CASE
					WHEN %s THEN 1
					WHEN %s THEN 2
					ELSE 3
				END AS tier,
				CASE WHEN NULLIF(u.origin, '') IS NULL THEN 0 ELSE 1 END AS native_rank,
				GREATEST(
					similarity(lower(u.handle), %[3]s),
					similarity(lower(u.display_name), %[3]s),
					similarity(lower(u.origin_username), %[3]s)
				)::real AS similarity
			FROM users u
			WHERE (%s)
				AND %s
				AND NOT EXISTS (SELECT 1 FROM deleted_accounts d WHERE d.did = u.did)
				AND NOT EXISTS (SELECT 1 FROM communities c WHERE c.did = u.did)
		) ranked
		WHERE %s
		ORDER BY ranked.tier, ranked.native_rank, ranked.similarity DESC,
			ranked.handle COLLATE "C", ranked.did COLLATE "C"
		LIMIT %s
	`, strings.Join(exact, " OR "), prefix, queryParam,
		strings.Join(matches, "\n\t\t\t\tOR "),
		visibleToViewerUnlessRestrictedSQL("u.did", viewerExpr, authorityExpr),
		keyset, limitParam)

	rows, err := r.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to query people search: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Warn("failed to close people search rows", "error", err)
		}
	}()

	type rankedRow struct {
		user *users.User
		key  actorSearchCursorKey
	}
	var page []rankedRow
	for rows.Next() {
		user := &users.User{}
		var key actorSearchCursorKey
		var nativeRank int
		if err := rows.Scan(&user.DID, &user.Handle, &user.PDSURL, &user.DisplayName, &user.AvatarCID,
			&user.Origin, &user.OriginUsername, &user.OriginURL, &user.OriginSoftware, &user.Aggregator,
			&key.Tier, &nativeRank, &key.Similarity); err != nil {
			return nil, nil, fmt.Errorf("failed to scan people search row: %w", err)
		}
		key.Native = nativeRank == 0
		key.Handle = user.Handle
		key.DID = user.DID
		page = append(page, rankedRow{user: user, key: key})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("error iterating people search results: %w", err)
	}

	var cursor *string
	if len(page) > limit {
		page = page[:limit]
		cursorString := encodeActorSearchCursor(r.cursorSecret, scope, page[len(page)-1].key)
		cursor = &cursorString
	}

	result := make([]*users.User, len(page))
	for i, row := range page {
		result[i] = row.user
	}
	return result, cursor, nil
}

// splitActorSearchNameAtHost splits a name@host query on its last @; ok is
// false unless both parts are non-empty.
func splitActorSearchNameAtHost(query string) (name, host string, ok bool) {
	at := strings.LastIndex(query, "@")
	if at <= 0 || at == len(query)-1 {
		return "", "", false
	}
	return query[:at], query[at+1:], true
}
