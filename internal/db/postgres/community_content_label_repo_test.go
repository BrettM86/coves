//go:build integration

package postgres

import (
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/moderation"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cclRepoRecordCount counts the records stored from repositoryDID's repo.
func cclRepoRecordCount(t *testing.T, db *sql.DB, repositoryDID string) int {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM community_content_label_records WHERE repository_did = $1`, repositoryDID).Scan(&count))
	return count
}

// cclRepoLabel builds an nsfw contentLabel on subjectURI from communityDID's
// repo under recordKey.
func cclRepoLabel(communityDID, recordKey, subjectURI string) moderation.CommunityContentLabel {
	return moderation.CommunityContentLabel{
		RepositoryDID: communityDID, RecordKey: recordKey,
		RecordCID: "bafyreihmifmlb5dqh76ngzm72fswsrc5ygjllv6jjafpnbla25jha5jxfm", Rev: testkit.TID(),
		SubjectURI: subjectURI, SubjectCID: "bafyreig5lpa3u32eicvnk5yueem2r4u6fwtg3fmdxnfcyrvisprktt3x6e",
		Value: "nsfw", RecordCreatedAt: time.Date(2026, 11, 30, 12, 34, 56, 0, time.UTC),
	}
}

// RecordContentLabel enforces the record key and the subject collection
// itself, not only through the Jetstream consumer.
func TestCommunityContentLabelRepository_RecordContentLabel_RejectsRecordsOutsideTheKeyAndCollectionRules(t *testing.T) {
	db := testkit.DB(t)
	id := testkit.UniqueID(t)
	community := visibilityCommunity(t, db, "cclrepo"+id)
	author := "did:plc:cclrepoauthor" + id
	createTestUser(t, db, "cclrepoauthor"+id+".test", author)
	postURI, _ := cclErasurePost(t, db, community, author)
	foreignURI := "at://" + author + "/app.bsky.feed.post/" + testkit.TID()

	tests := []struct {
		name  string
		label moderation.CommunityContentLabel
	}{
		{
			name:  "first record under a key derived for another value",
			label: cclRepoLabel(community, cclErasureRecordKey(postURI, "spoiler"), postURI),
		},
		{
			name:  "subject outside the post and comment collections",
			label: cclRepoLabel(community, cclErasureRecordKey(foreignURI, "nsfw"), foreignURI),
		},
	}
	repository := NewCommunityContentLabelRepository(db, fixtures.ModerationOutcomeGates(t))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outcome, err := repository.RecordContentLabel(t.Context(), tt.label)
			require.NoError(t, err)
			assert.Equal(t, moderation.CommunityContentLabelRejected, outcome)
			assert.Zero(t, cclRepoRecordCount(t, db, community), "a refused record stores nothing")
		})
	}
}

// A record replayed after its subject's author was erased stores nothing: the
// erasure gate runs inside the record's transaction.
func TestCommunityContentLabelRepository_RecordContentLabel_DiscardsARecordOnAnErasedAuthorsSubject(t *testing.T) {
	db := testkit.DB(t)
	id := testkit.UniqueID(t)
	community := visibilityCommunity(t, db, "cclrepoerased"+id)
	author := "did:plc:cclrepoerased" + id
	createTestUser(t, db, "cclrepoerased"+id+".test", author)
	postURI, _ := cclErasurePost(t, db, community, author)
	require.NoError(t, NewUserRepository(db).Delete(t.Context(), author))

	outcome, err := NewCommunityContentLabelRepository(db, fixtures.ModerationOutcomeGates(t)).RecordContentLabel(t.Context(),
		cclRepoLabel(community, cclErasureRecordKey(postURI, "nsfw"), postURI))

	require.NoError(t, err)
	assert.Equal(t, moderation.CommunityContentLabelDiscarded, outcome)
	assert.Zero(t, cclRepoRecordCount(t, db, community), "no record is stored on the erased author's post")
}
