//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/adminreports"
	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ordinary reports filed through the instance labeler against real SQL: which
// subjects may be reported (ReportableSubject), and what filing one through
// the real service stores.

// ordinaryReportInstanceDID is the instance authority the repository is built
// with; only its community removals take a community's content out of reach.
const ordinaryReportInstanceDID = "did:web:ordinary.instance.test"

var ordinaryReportCreated = time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)

// ordinaryReportFixture is the admin report repository built with
// ordinaryReportInstanceDID, the reader it is, and the service filing through
// both.
type ordinaryReportFixture struct {
	db      *sql.DB
	repo    adminreports.Repository
	reader  adminreports.ReportableSubjectReader
	service adminreports.Service
}

func newOrdinaryReportFixture(t *testing.T) ordinaryReportFixture {
	t.Helper()
	db := testkit.DB(t)
	gates, err := notifications.NewModerationOutcomeGates(ordinaryReportInstanceDID, notifications.TrustNoBridgeHosts{})
	require.NoError(t, err)
	repo := NewAdminReportRepository(db, gates)
	reader, ok := repo.(adminreports.ReportableSubjectReader)
	require.True(t, ok, "the admin report repository is the reportable subject reader")
	return ordinaryReportFixture{
		db: db, repo: repo, reader: reader,
		service: adminreports.NewService(repo, adminreports.WithReportableSubjectReader(reader)),
	}
}

// acceptedPost seeds a postv2 by authorDID in communityDID with an acceptance
// pinning its content.
func (f ordinaryReportFixture) acceptedPost(t *testing.T, communityDID, authorDID, rkey string) string {
	t.Helper()
	uri := seedVisibilityPost(t, f.db, communityDID, authorDID, rkey, "post "+rkey, ordinaryReportCreated)
	seedVisibilityAdmission(t, f.db, communityDID, uri, posts.AdmissionStatusAccepted, "", "")
	return uri
}

// reply seeds a comment whose root_uri is rootURI and whose parent is parentURI.
func (f ordinaryReportFixture) reply(t *testing.T, rootURI, parentURI, rkey string) string {
	t.Helper()
	uri := seedActorComment(t, f.db, "did:plc:orcommenter", rootURI, rkey, ordinaryReportCreated)
	_, err := f.db.ExecContext(context.Background(),
		`UPDATE comments SET parent_uri = $2, parent_cid = 'bafycmtparent' WHERE uri = $1`, uri, parentURI)
	require.NoError(t, err)
	return uri
}

func (f ordinaryReportFixture) markDeleted(t *testing.T, table, uri string) {
	t.Helper()
	_, err := f.db.ExecContext(context.Background(), `UPDATE `+table+` SET deleted_at = NOW() WHERE uri = $1`, uri)
	require.NoError(t, err)
}

func (f ordinaryReportFixture) reportRows(t *testing.T, column, value string) int {
	t.Helper()
	var count int
	require.NoError(t, f.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM admin_reports WHERE `+column+` = $1`, value).Scan(&count))
	return count
}

// B6: a subject is reportable when it is indexed, not deleted by its author,
// not removed by its community, and lives in a community this instance hosts
// and has not removed. A comment's community is the one its parent chain
// reaches, never the one its root_uri names.
func TestAdminReportRepo_ReportableSubject(t *testing.T) {
	t.Parallel()
	f := newOrdinaryReportFixture(t)
	const author = "did:plc:orauthor"
	hosted := hostedCommunity(t, f.db, "orhosted")
	bridged := uncredentialedCommunity(t, f.db, "orbridged")
	removedCommunity := hostedCommunity(t, f.db, "orremoved")
	seedCommunityRemoval(t, f.db, ordinaryReportInstanceDID, removedCommunity)

	acceptedPost := f.acceptedPost(t, hosted, author, "oraccepted")
	legacyPost := seedLegacyPost(t, f.db, hosted, author, "orlegacy", "legacy", ordinaryReportCreated)
	pendingPost := seedVisibilityPost(t, f.db, hosted, author, "orpending", "pending", ordinaryReportCreated)
	seedAdmission(t, f.db, hosted, pendingPost, "pending", time.Hour)
	hostedComment := f.reply(t, acceptedPost, acceptedPost, "orcomment")
	bridgedPost := f.acceptedPost(t, bridged, author, "orbridgedpost")
	replyUnderHostedRootedBridged := f.reply(t, bridgedPost, hostedComment, "orreplyhosted")
	bridgedComment := f.reply(t, bridgedPost, bridgedPost, "orbridgedcmt")
	replyUnderBridgedRootedHosted := f.reply(t, acceptedPost, bridgedComment, "orreplybridged")

	deletedPost := f.acceptedPost(t, hosted, author, "ordelpost")
	f.markDeleted(t, "posts", deletedPost)
	deletedComment := f.reply(t, acceptedPost, acceptedPost, "ordeletedcmt")
	f.markDeleted(t, "comments", deletedComment)
	removedAdmissionPost := seedVisibilityPost(t, f.db, hosted, author, "orremovedadm", "removed", ordinaryReportCreated)
	seedAdmission(t, f.db, hosted, removedAdmissionPost, "removed", time.Hour)
	communityRemovedComment := f.reply(t, acceptedPost, acceptedPost, "orremovedcmt")
	seedCommunityCommentRemoval(t, f.db, hosted, communityRemovedComment)
	postInRemovedCommunity := f.acceptedPost(t, removedCommunity, author, "orinremoved")

	for _, row := range []struct {
		name string
		uri  string
		want bool
	}{
		{name: "accepted postv2 in a hosted community", uri: acceptedPost, want: true},
		{name: "legacy post in a hosted community", uri: legacyPost, want: true},
		{name: "pending postv2 in a hosted community", uri: pendingPost, want: true},
		{name: "comment on a hosted post", uri: hostedComment, want: true},
		{name: "reply whose chain reaches a hosted post while root_uri names a bridged post", uri: replyUnderHostedRootedBridged, want: true},
		{name: "unindexed URI", uri: "at://" + author + "/social.coves.community.postv2/ornotindexed", want: false},
		{name: "author-deleted post", uri: deletedPost, want: false},
		{name: "author-deleted comment", uri: deletedComment, want: false},
		{name: "post whose admission is removed", uri: removedAdmissionPost, want: false},
		{name: "comment with an active community removal", uri: communityRemovedComment, want: false},
		{name: "post in a community the instance removed", uri: postInRemovedCommunity, want: false},
		{name: "post in a bridged community", uri: bridgedPost, want: false},
		{name: "reply whose root_uri names a hosted post but whose chain reaches a bridged post", uri: replyUnderBridgedRootedHosted, want: false},
	} {
		t.Run(row.name, func(t *testing.T) {
			got, err := f.reader.ReportableSubject(t.Context(), row.uri)
			require.NoError(t, err)
			assert.Equal(t, row.want, got, "ReportableSubject(%s)", row.uri)
		})
	}
}

// B7: an erased account's ordinary report is refused and nothing is stored.
func TestAdminReportOrdinary_ErasedReporterIsRefused(t *testing.T) {
	t.Parallel()
	f := newOrdinaryReportFixture(t)
	const erased = "did:plc:orerasedreporter"
	postURI := f.acceptedPost(t, hostedCommunity(t, f.db, "orerased"), "did:plc:orauthor", "orerasedpost")
	createTestUser(t, f.db, "orerased"+testkit.UniqueID(t)+".test", erased)
	require.NoError(t, NewUserRepository(f.db).Delete(t.Context(), erased))

	_, err := f.service.SubmitOrdinaryReport(t.Context(), adminreports.OrdinaryReportRequest{
		ReporterDID: erased, SubjectURI: postURI, Reason: "spam",
	})

	assert.ErrorIs(t, err, adminreports.ErrReporterErased, "a report by an erased account is refused")
	assert.Equal(t, 0, f.reportRows(t, "reporter_did", erased), "nothing is stored for the erased account")
}

// B7: ordinary reports are not deduplicated; the same report twice is two rows.
func TestAdminReportOrdinary_IdenticalReportsAreBothStored(t *testing.T) {
	t.Parallel()
	f := newOrdinaryReportFixture(t)
	postURI := f.acceptedPost(t, hostedCommunity(t, f.db, "ortwice"), "did:plc:orauthor", "ortwicepost")
	request := adminreports.OrdinaryReportRequest{
		ReporterDID: "did:plc:ortwicereporter", SubjectURI: postURI, Reason: "spam", Explanation: "repeated link",
	}

	_, err := f.service.SubmitOrdinaryReport(t.Context(), request)
	require.NoError(t, err)
	_, err = f.service.SubmitOrdinaryReport(t.Context(), request)
	require.NoError(t, err)

	assert.Equal(t, 2, f.reportRows(t, "target_uri", postURI), "two identical reports are two rows")
}

// B7: a postv2 by a did:web author, reported through the labeler, reaches the
// hosted community's report queue with reason spam.
func TestAdminReportOrdinary_ReportReachesTheCommunityQueue(t *testing.T) {
	t.Parallel()
	f := newOrdinaryReportFixture(t)
	communityDID := hostedCommunity(t, f.db, "orqueue")
	postURI := f.acceptedPost(t, communityDID, "did:web:comments.example", "3mabcdef2345a")
	require.Equal(t, "at://did:web:comments.example/social.coves.community.postv2/3mabcdef2345a", postURI)

	report, err := f.service.SubmitOrdinaryReport(t.Context(), adminreports.OrdinaryReportRequest{
		ReporterDID: "did:plc:orqueuereporter", SubjectURI: postURI, Reason: "spam",
	})
	require.NoError(t, err)
	assert.Contains(t, adminreports.FormatReportAlert(report, "https://coves.social"),
		"Open:    https://coves.social/c/"+communityDID+"/post/did:web:comments.example/3mabcdef2345a\n",
		"the operator alert links to the reported post in its indexed community")

	page, err := NewCommunityReportQueueRepository(f.db).ListCommunityQueue(t.Context(), communityDID, 50, "")
	require.NoError(t, err)
	listed := map[string][]adminreports.Reason{}
	for _, entry := range page.Entries {
		listed[entry.SubjectURI] = entry.Reasons
	}
	assert.Equal(t, map[string][]adminreports.Reason{postURI: {adminreports.ReasonSpam}}, listed,
		"the community's queue lists the reported post with reason spam")
}
