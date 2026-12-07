package postgres

import (
	"context"
	"database/sql"
	"fmt"

	"Coves/internal/core/moderation"

	"github.com/lib/pq"
)

// NewActiveCommunityMarkReader returns the Postgres
// moderation.ActiveCommunityMarkReader over moderation_decisions.
func NewActiveCommunityMarkReader(db *sql.DB) moderation.ActiveCommunityMarkReader {
	return activeCommunityMarkReader{db: db}
}

type activeCommunityMarkReader struct{ db *sql.DB }

// ActiveCommunityMarks returns the active community-scope nsfw label decisions
// on subjectURIs, one entry per (subject, community), in one query. No subject
// makes no query.
func (r activeCommunityMarkReader) ActiveCommunityMarks(ctx context.Context, subjectURIs []string) ([]moderation.CommunityMark, error) {
	if len(subjectURIs) == 0 {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT DISTINCT subject_uri, scope_community_did
		FROM moderation_decisions
		WHERE subject_uri = ANY($1::text[]) AND scope_kind = 'community' AND kind = 'label' AND value = $2 AND active
	`, pq.Array(subjectURIs), moderation.LabelNSFW)
	if err != nil {
		return nil, fmt.Errorf("reading active community marks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var marks []moderation.CommunityMark
	for rows.Next() {
		var mark moderation.CommunityMark
		if err := rows.Scan(&mark.SubjectURI, &mark.CommunityDID); err != nil {
			return nil, fmt.Errorf("scanning an active community mark: %w", err)
		}
		marks = append(marks, mark)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading active community marks: %w", err)
	}
	return marks, nil
}
