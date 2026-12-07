//go:build integration

package postgres

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"strings"
	"testing"
	"time"

	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B21: erasing an author deletes the community content label records on
// their posts and comments and keeps the moderation history; deleting a
// community deletes the records in its repo.

// cclErasureRecordKey derives a contentLabel record key independently of the
// code under test: unpadded lowercase base32 of SHA-256 over "<subjectURI>#<value>".
func cclErasureRecordKey(subjectURI, value string) string {
	sum := sha256.Sum256([]byte(subjectURI + "#" + value))
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))
}

// cclErasureMark indexes communityDID's nsfw record on the subject and
// requires that it applied.
func cclErasureMark(t *testing.T, db *sql.DB, communityDID, subjectURI, subjectCID string) {
	t.Helper()
	outcome, err := NewCommunityContentLabelRepository(db, fixtures.ModerationOutcomeGates(t)).RecordContentLabel(t.Context(), moderation.CommunityContentLabel{
		RepositoryDID: communityDID, RecordKey: cclErasureRecordKey(subjectURI, "nsfw"),
		RecordCID: "bafyreihmifmlb5dqh76ngzm72fswsrc5ygjllv6jjafpnbla25jha5jxfm", Rev: "3mcclerasure2",
		SubjectURI: subjectURI, SubjectCID: subjectCID, Value: "nsfw",
		RecordCreatedAt: time.Date(2026, 11, 30, 12, 34, 56, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Equalf(t, moderation.CommunityContentLabelApplied, outcome, "precondition: the community mark on %s is active", subjectURI)
}

// cclErasureRecordSubjects lists the subjects of the records stored from
// repositoryDID's repo.
func cclErasureRecordSubjects(t *testing.T, db *sql.DB, repositoryDID string) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `
		SELECT subject_uri FROM community_content_label_records WHERE repository_did = $1 ORDER BY subject_uri`, repositoryDID)
	require.NoError(t, err)
	defer rows.Close()
	subjects := []string{}
	for rows.Next() {
		var subject string
		require.NoError(t, rows.Scan(&subject))
		subjects = append(subjects, subject)
	}
	require.NoError(t, rows.Err())
	return subjects
}

// cclErasurePost seeds an accepted postv2 by authorDID in communityDID and
// returns its URI and CID.
func cclErasurePost(t *testing.T, db *sql.DB, communityDID, authorDID string) (string, string) {
	t.Helper()
	rkey := testkit.TID()
	uri := seedVisibilityPost(t, db, communityDID, authorDID, rkey, "post "+rkey, time.Now())
	seedVisibilityAdmission(t, db, communityDID, uri, posts.AdmissionStatusAccepted, "", "")
	return uri, "bafypostv2" + rkey
}

func TestUserRepo_Delete_RemovesCommunityContentLabelRecordsOnTheAuthorsSubjects(t *testing.T) {
	db := testkit.DB(t)
	id := testkit.UniqueID(t)
	community := visibilityCommunity(t, db, "ccle"+id)
	erasedAuthor := "did:plc:cclerased" + id
	otherAuthor := "did:plc:cclother" + id
	createTestUser(t, db, "cclerased"+id+".test", erasedAuthor)
	createTestUser(t, db, "cclother"+id+".test", otherAuthor)
	erasedPost, erasedPostCID := cclErasurePost(t, db, community, erasedAuthor)
	otherPost, otherPostCID := cclErasurePost(t, db, community, otherAuthor)
	commentRkey := testkit.TID()
	erasedComment := seedActorComment(t, db, erasedAuthor, otherPost, commentRkey, time.Now())
	cclErasureMark(t, db, community, erasedPost, erasedPostCID)
	cclErasureMark(t, db, community, erasedComment, "bafycmt"+commentRkey)
	cclErasureMark(t, db, community, otherPost, otherPostCID)
	history := func() map[string]string {
		return map[string]string{
			"moderation_actions": erasureRoleRows(t, db, "moderation_actions",
				"subject_uri = ANY(ARRAY[$1, $2])", erasedPost, erasedComment),
			"moderation_decisions": erasureRoleRows(t, db, "moderation_decisions",
				"subject_uri = ANY(ARRAY[$1, $2])", erasedPost, erasedComment),
		}
	}
	before := history()
	require.NotEqual(t, "[]", before["moderation_decisions"], "precondition: the marks hold decisions")

	require.NoError(t, NewUserRepository(db).Delete(t.Context(), erasedAuthor))

	assert.Equal(t, []string{otherPost}, cclErasureRecordSubjects(t, db, community),
		"the erased author's post and comment lose their records; another author's post keeps its record")
	assert.Equal(t, before, history(), "the moderation actions and decisions on the erased subjects are kept")
}

func TestCommunityRepo_Delete_RemovesItsCommunityContentLabelRecords(t *testing.T) {
	db := testkit.DB(t)
	id := testkit.UniqueID(t)
	deletedCommunity := visibilityCommunity(t, db, "cclgone"+id)
	keptCommunity := visibilityCommunity(t, db, "cclkept"+id)
	author := "did:plc:cclauthor" + id
	createTestUser(t, db, "cclauthor"+id+".test", author)
	deletedPost, deletedPostCID := cclErasurePost(t, db, deletedCommunity, author)
	keptPost, keptPostCID := cclErasurePost(t, db, keptCommunity, author)
	cclErasureMark(t, db, deletedCommunity, deletedPost, deletedPostCID)
	cclErasureMark(t, db, keptCommunity, keptPost, keptPostCID)

	require.NoError(t, NewCommunityRepository(db, credentialciphertest.Fixed()).Delete(t.Context(), deletedCommunity))

	assert.Equal(t, []string{}, cclErasureRecordSubjects(t, db, deletedCommunity), "the deleted community's records are gone")
	assert.Equal(t, []string{keptPost}, cclErasureRecordSubjects(t, db, keptCommunity), "another community's record is kept")
}

// cclErasureLegacyPost seeds a legacy community-repo post by authorDID in
// communityDID: its URI authority is the community, not the author. It
// returns the post's URI and CID.
func cclErasureLegacyPost(t *testing.T, db *sql.DB, communityDID, authorDID string) (string, string) {
	t.Helper()
	rkey := testkit.TID()
	uri := "at://" + communityDID + "/" + moderation.LegacyPostCollection + "/" + rkey
	cid := "bafylegacy" + rkey
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO posts (uri, cid, rkey, author_did, community_did, title, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, NOW())
	`, uri, cid, rkey, authorDID, communityDID, "legacy post "+rkey)
	require.NoError(t, err)
	return uri, cid
}

func TestUserRepo_Delete_RemovesCommunityContentLabelRecordsOnTheAuthorsLegacyPosts(t *testing.T) {
	db := testkit.DB(t)
	id := testkit.UniqueID(t)
	community := visibilityCommunity(t, db, "ccll"+id)
	erasedAuthor := "did:plc:ccllerased" + id
	otherAuthor := "did:plc:ccllother" + id
	createTestUser(t, db, "ccllerased"+id+".test", erasedAuthor)
	createTestUser(t, db, "ccllother"+id+".test", otherAuthor)
	erasedPost, erasedPostCID := cclErasureLegacyPost(t, db, community, erasedAuthor)
	otherPost, otherPostCID := cclErasureLegacyPost(t, db, community, otherAuthor)
	cclErasureMark(t, db, community, erasedPost, erasedPostCID)
	cclErasureMark(t, db, community, otherPost, otherPostCID)
	history := func() map[string]string {
		return map[string]string{
			"moderation_actions":   erasureRoleRows(t, db, "moderation_actions", "subject_uri = $1", erasedPost),
			"moderation_decisions": erasureRoleRows(t, db, "moderation_decisions", "subject_uri = $1", erasedPost),
		}
	}
	before := history()
	require.NotEqual(t, "[]", before["moderation_decisions"], "precondition: the mark holds a decision")

	require.NoError(t, NewUserRepository(db).Delete(t.Context(), erasedAuthor))

	assert.Equal(t, []string{otherPost}, cclErasureRecordSubjects(t, db, community),
		"the erased author's legacy post loses its record; another author's legacy post keeps its record")
	assert.Equal(t, before, history(), "the moderation actions and decisions on the erased legacy post are kept")
}

func TestCommunityContentLabelRepository_RecordContentLabel_DiscardsLegacyPostLabelsWithoutAnIndexedAuthor(t *testing.T) {
	db := testkit.DB(t)
	id := testkit.UniqueID(t)
	community := visibilityCommunity(t, db, "cclla"+id)
	erasedAuthor := "did:plc:cclla" + id
	createTestUser(t, db, "cclla"+id+".test", erasedAuthor)
	erasedPost, erasedPostCID := cclErasureLegacyPost(t, db, community, erasedAuthor)
	require.NoError(t, NewUserRepository(db).Delete(t.Context(), erasedAuthor))
	neverIndexedPost := "at://" + community + "/" + moderation.LegacyPostCollection + "/" + testkit.TID()

	for name, subject := range map[string]struct{ uri, cid string }{
		"the erased author's legacy post": {erasedPost, erasedPostCID},
		"a never-indexed legacy post":     {neverIndexedPost, "bafyneverindexed"},
	} {
		outcome, err := NewCommunityContentLabelRepository(db, fixtures.ModerationOutcomeGates(t)).RecordContentLabel(t.Context(), moderation.CommunityContentLabel{
			RepositoryDID: community, RecordKey: cclErasureRecordKey(subject.uri, "nsfw"),
			RecordCID: "bafyreihmifmlb5dqh76ngzm72fswsrc5ygjllv6jjafpnbla25jha5jxfm", Rev: "3mcclerasure3",
			SubjectURI: subject.uri, SubjectCID: subject.cid, Value: "nsfw",
			RecordCreatedAt: time.Date(2026, 11, 30, 12, 34, 56, 0, time.UTC),
		})
		require.NoErrorf(t, err, "label on %s", name)
		assert.Equalf(t, moderation.CommunityContentLabelDiscarded, outcome, "a label on %s is discarded", name)
	}
	assert.Equal(t, []string{}, cclErasureRecordSubjects(t, db, community), "no record is stored")
}
