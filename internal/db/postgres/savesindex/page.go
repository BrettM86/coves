package savesindex

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"Coves/internal/core/saves"
)

// Resolve the compact anchor and fetch complete groups in one snapshot. An
// absent anchor produces no rows; a valid but exhausted page has one NULL row.
const groupedPage = `WITH records AS (
 SELECT subject_uri, saved_at, rkey, cid FROM saves_records
 WHERE owner_did=$1 AND origin=$2 AND incarnation=$3 AND generation=$4
 AND space_uri=$5 AND writer_did=$1 AND collection='social.coves.feed.bookmark'
 AND ($6='all' OR ($6='comments' AND split_part(subject_uri,'/',4)='social.coves.community.comment')
 OR ($6='posts' AND split_part(subject_uri,'/',4) IN ('social.coves.community.post','social.coves.community.postv2')))
), subjects AS (
 SELECT subject_uri, min(saved_at) AS saved_at FROM records GROUP BY subject_uri
), anchor AS (
 SELECT '' AS subject_uri WHERE $7=''
 UNION ALL SELECT s.subject_uri FROM subjects s JOIN records r USING(subject_uri)
 WHERE r.rkey=$7 AND s.saved_at=$8
), page AS (
 SELECT s.* FROM subjects s CROSS JOIN anchor a
 WHERE $7='' OR (s.saved_at,s.subject_uri)<($8,a.subject_uri)
 ORDER BY saved_at DESC,subject_uri DESC LIMIT $9
)
SELECT p.subject_uri, p.saved_at, r.rkey, r.cid FROM anchor a
LEFT JOIN page p ON true LEFT JOIN records r ON r.subject_uri=p.subject_uri
ORDER BY p.saved_at DESC,p.subject_uri DESC`

func Groups(ctx context.Context, db *sql.DB, w saves.GrantWork, filter string, limit int, pos saves.Position) ([]saves.Group, saves.Position, error) {
	rows, err := db.QueryContext(ctx, groupedPage, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation,
		saves.SpaceURI(w.OwnerDID), filter, pos.Key, pos.SavedAt, limit+1)
	if err != nil {
		return nil, saves.Position{}, fmt.Errorf("query saved groups: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var groups []saves.Group
	var valid bool
	for rows.Next() {
		valid = true
		var subject, key, cid *string
		var date *time.Time
		if err := rows.Scan(&subject, &date, &key, &cid); err != nil {
			return nil, saves.Position{}, fmt.Errorf("scan saved group: %w", err)
		}
		if subject == nil {
			continue
		}
		if len(groups) == 0 || groups[len(groups)-1].Subject != *subject {
			if len(groups) == limit {
				last := groups[len(groups)-1]
				return groups, saves.Position{SavedAt: last.SavedAt, Key: last.Identities[0].Key}, nil
			}
			groups = append(groups, saves.Group{Subject: *subject, SavedAt: date.UTC()})
		}
		g := &groups[len(groups)-1]
		g.Identities = append(g.Identities, saves.Identity{Key: *key, CID: *cid})
	}
	if err := rows.Err(); err != nil {
		return nil, saves.Position{}, fmt.Errorf("read saved groups: %w", err)
	}
	if !valid {
		return nil, saves.Position{}, saves.ErrInvalidCursor
	}
	return groups, saves.Position{}, nil
}
