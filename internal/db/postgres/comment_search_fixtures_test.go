//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/comments"
	"Coves/internal/core/communities"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/tests/fixtures"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// Shared seeding for the comment search suites (social.coves.feed.searchComments).
//
// A comment search fixture is a community, a root post its community accepted,
// a root author and a commenter who are distinct accounts, and comments seeded
// with chosen content, created_at and score. Suites that need more rows (other
// commenters, other root posts, other communities, a parent chain) call
// seedCommentSearchRoot and seedCommentSearchComment directly with their own
// parameters.

// commentSearchWorld is the minimal world a comment search suite starts from.
type commentSearchWorld struct {
	CommunityDID  string
	RootAuthorDID string
	CommenterDID  string
	RootURI       string
}

// commentSearchBase is the reference time comment search fixtures offset from.
var commentSearchBase = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

// seedCommentSearchWorld creates a community, a root author, a commenter and an
// accepted root post. label keeps the DIDs and handles distinct between worlds
// seeded into one database.
func seedCommentSearchWorld(t *testing.T, db *sql.DB, label string) commentSearchWorld {
	t.Helper()

	community := visibilityCommunity(t, db, "cs"+label)
	rootAuthor := commentSearchUser(t, db, label+"root")
	commenter := commentSearchUser(t, db, label+"commenter")
	root := seedCommentSearchRoot(t, db, community, rootAuthor, "csroot"+label, commentSearchBase)
	return commentSearchWorld{
		CommunityDID:  community,
		RootAuthorDID: rootAuthor,
		CommenterDID:  commenter,
		RootURI:       root,
	}
}

// commentSearchUser creates a users row for did:plc:cs<label> and returns the DID.
func commentSearchUser(t *testing.T, db *sql.DB, label string) string {
	t.Helper()

	did := "did:plc:cs" + label
	createTestUser(t, db, "cs"+label+".test", did)
	return did
}

// seedCommentSearchRoot inserts a postv2 by authorDID in communityDID and the
// community's acceptance of it, returning the post URI.
func seedCommentSearchRoot(t *testing.T, db *sql.DB, communityDID, authorDID, rkey string, createdAt time.Time) string {
	t.Helper()

	uri := seedVisibilityPost(t, db, communityDID, authorDID, rkey, "root "+rkey, createdAt)
	seedVisibilityAdmission(t, db, communityDID, uri, posts.AdmissionStatusAccepted, "", "")
	return uri
}

// commentSearchComment describes one comment row. ParentURI defaults to RootURI.
type commentSearchComment struct {
	CommenterDID string
	RootURI      string
	ParentURI    string
	Rkey         string
	Content      string
	CreatedAt    time.Time
	Score        int
}

// seedCommentSearchComment inserts one comment and returns its URI. Its URI is
// at://<commenter>/social.coves.community.comment/<rkey>, so a suite controls
// uri ordering between one commenter's comments through the rkeys it picks.
func seedCommentSearchComment(t *testing.T, db *sql.DB, comment commentSearchComment) string {
	t.Helper()

	parent := comment.ParentURI
	if parent == "" {
		parent = comment.RootURI
	}
	uri := "at://" + comment.CommenterDID + "/social.coves.community.comment/" + comment.Rkey
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO comments (
			uri, cid, rkey, commenter_did,
			root_uri, root_cid, parent_uri, parent_cid,
			content, created_at, score
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`, uri, "bafycmt"+comment.Rkey, comment.Rkey, comment.CommenterDID,
		comment.RootURI, "bafyroot"+comment.Rkey, parent, "bafyparent"+comment.Rkey,
		comment.Content, comment.CreatedAt, comment.Score)
	require.NoErrorf(t, err, "seeding search comment %s", comment.Rkey)
	return uri
}

// addComment seeds a comment by the world's commenter under the world's root.
func (w commentSearchWorld) addComment(t *testing.T, db *sql.DB, rkey, content string, createdAt time.Time, score int) string {
	t.Helper()

	return seedCommentSearchComment(t, db, commentSearchComment{
		CommenterDID: w.CommenterDID,
		RootURI:      w.RootURI,
		Rkey:         rkey,
		Content:      content,
		CreatedAt:    createdAt,
		Score:        score,
	})
}

// commentSearchRequest builds a search request with no community and no viewer.
func commentSearchRequest(query, sort string, limit int, cursor *string) comments.SearchCommentsRequest {
	return comments.SearchCommentsRequest{Query: query, Sort: sort, Limit: limit, Cursor: cursor}
}

// commentSearchRefURIs lists the comment URIs of a ranked page in order.
func commentSearchRefURIs(refs []comments.CommentSearchRef) []string {
	uris := make([]string, 0, len(refs))
	for _, ref := range refs {
		uris = append(uris, ref.URI)
	}
	return uris
}

// seedCommentSearchCommunityBan indexes communityDID's ban of subjectDID, as
// the ban consumer would, and returns the unban that deletes it again.
func seedCommentSearchCommunityBan(t *testing.T, db *sql.DB, communityDID, subjectDID string) (unban func()) {
	t.Helper()

	_, err := db.ExecContext(context.Background(), `
		INSERT INTO community_bans (community_did, subject_did, record_key, record_cid, reason)
		VALUES ($1, $2, $3, 'bafycommentsearchban', 'spam')
	`, communityDID, subjectDID, communities.BanRecordKey(subjectDID))
	require.NoError(t, err, "indexing the community ban")
	return func() {
		t.Helper()
		_, err := db.ExecContext(context.Background(),
			`DELETE FROM community_bans WHERE community_did = $1 AND subject_did = $2`, communityDID, subjectDID)
		require.NoError(t, err, "lifting the community ban")
	}
}

// setCommentSearchHideReason records the comment as hidden at index time with
// reason, as the comment consumer does.
func setCommentSearchHideReason(t *testing.T, db *sql.DB, commentURI, reason string) {
	t.Helper()

	_, err := db.ExecContext(context.Background(), `UPDATE comments SET hide_reason = $2 WHERE uri = $1`, commentURI, reason)
	require.NoErrorf(t, err, "setting hide_reason %s", reason)
}

// markCommentSearchUserBridged records the user as a bridged account from a
// Lemmy instance, as the users consumer does for a bridged profile.
func markCommentSearchUserBridged(t *testing.T, db *sql.DB, did, username string) {
	t.Helper()

	_, err := db.ExecContext(context.Background(), `
		UPDATE users SET origin = 'lemmy.world', origin_username = $2,
			origin_url = 'https://lemmy.world/u/' || $2, origin_software = 'lemmy'
		WHERE did = $1
	`, did, username)
	require.NoError(t, err, "marking the user bridged")
}

// removeCommentSearchComment applies an active instance moderation removal to
// the comment.
func removeCommentSearchComment(t *testing.T, db *sql.DB, commentURI string) {
	t.Helper()

	seedInstanceRemovalDecision(t, db, fixtures.InstanceDID(), commentURI,
		sql.NullString{String: moderation.CommentCollection, Valid: true}, sql.NullString{}, "spam")
}

// commentSearchExec runs a fixture statement.
func commentSearchExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()

	_, err := db.ExecContext(context.Background(), query, args...)
	require.NoError(t, err)
}
