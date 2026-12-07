//go:build integration

package jetstream

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"sort"
	"strings"
	"testing"
	"time"

	"Coves/internal/core/posts"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A community marks a post NSFW by writing a social.coves.community.contentLabel
// record into its own repo. The record arrives on the post consumer, keyed by
// the subject URI and value. A valid nsfw record from the community that hosts
// the post becomes one active community-scope label decision with an actorless
// inherited label action; a record from any other repo, or one whose post is
// not indexed yet, is held; a non-nsfw value is stored without a decision.
// Deletes run under the rev gate, so a stale or equal-rev replay changes nothing.

const (
	cclContentLabelCollection = "social.coves.community.contentLabel"

	// Real dag-cbor CIDv1 strings: the record parser checks subject.cid.
	cclPostCID        = "bafyreig5lpa3u32eicvnk5yueem2r4u6fwtg3fmdxnfcyrvisprktt3x6e"
	cclOtherPostCID   = "bafyreiaorkx3kqb5ejrfr7qu4up3rwwv3fg7vtua6kpkqj6jmqgnhws7im"
	cclRecordCID      = "bafyreihmifmlb5dqh76ngzm72fswsrc5ygjllv6jjafpnbla25jha5jxfm"
	cclRewrittenCID   = "bafyreifpsksls73zdn5fj3foj3r2zr7tyaz2tgp2pzco3qn2w2mmqifjqi"
	cclRejectedCID    = "bafyreigntjguwwaga6j4lm2c42uwi2emtguvz4fqraufmsoe7kbvkbaq2y"
	cclCreatedAt      = "2026-11-30T12:34:56.789Z"
	cclRewrittenAt    = "2026-12-01T08:00:00.000Z"
	cclPostCollection = "social.coves.community.postv2"
)

var (
	cclCreatedAtTime = time.Date(2026, 11, 30, 12, 34, 56, 789_000_000, time.UTC)
	cclRewrittenTime = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
)

// withCCRContentLabels wires one community content label store into both
// consumers, the way production passes the same store to each.
func withCCRContentLabels(t testing.TB) ccrOption {
	return func(db *sql.DB, o *ccrConsumerOptions) {
		store := postgres.NewCommunityContentLabelRepository(db, fixtures.ModerationOutcomeGates(t))
		o.posts = append(o.posts, WithPostCommunityContentLabels(store))
		o.comments = append(o.comments, WithCommentCommunityContentLabels(store))
	}
}

// cclRecordKey derives a contentLabel record key independently of the code
// under test: unpadded lowercase base32 of SHA-256 over "<subjectURI>#<value>".
func cclRecordKey(subjectURI, value string) string {
	sum := sha256.Sum256([]byte(subjectURI + "#" + value))
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))
}

// cclRecord builds a contentLabel record body.
func cclRecord(subjectURI, subjectCID, value, createdAt string) map[string]interface{} {
	return map[string]interface{}{
		"$type":     cclContentLabelCollection,
		"subject":   map[string]interface{}{"uri": subjectURI, "cid": subjectCID},
		"val":       value,
		"createdAt": createdAt,
	}
}

// cclEvent builds a contentLabel commit in repositoryDID's repo.
func cclEvent(repositoryDID, operation, rkey, rev, recordCID string, timeUS int64, record map[string]interface{}) *JetstreamEvent {
	return revCommitEvent(repositoryDID, cclContentLabelCollection, operation, rkey, rev, recordCID, timeUS, record)
}

// cclCreateEvent builds a contentLabel create at the derived record key, with
// cclRecordCID and cclCreatedAt.
func cclCreateEvent(repositoryDID, subjectURI, subjectCID, value, rev string, timeUS int64) *JetstreamEvent {
	return cclEvent(repositoryDID, "create", cclRecordKey(subjectURI, value), rev, cclRecordCID, timeUS,
		cclRecord(subjectURI, subjectCID, value, cclCreatedAt))
}

// cclDeleteEvent builds a contentLabel delete.
func cclDeleteEvent(repositoryDID, rkey, rev string, timeUS int64) *JetstreamEvent {
	return cclEvent(repositoryDID, "delete", rkey, rev, "", timeUS, nil)
}

// cclRecordRow is a community_content_label_records row.
type cclRecordRow struct {
	RecordCID         string
	SubjectURI        string
	SubjectCollection string
	Value             string
	RecordCreatedAt   time.Time
}

// readCCLRecordRow reads the records row stored for (repositoryDID, rkey). It
// reports a query error without stopping the test, so assertions that do not
// need the table still run.
func readCCLRecordRow(t *testing.T, db *sql.DB, repositoryDID, rkey string) (cclRecordRow, bool) {
	t.Helper()
	var row cclRecordRow
	err := db.QueryRow(`
		SELECT record_cid, subject_uri, subject_collection, value, record_created_at
		FROM community_content_label_records
		WHERE repository_did = $1 AND record_key = $2`, repositoryDID, rkey).
		Scan(&row.RecordCID, &row.SubjectURI, &row.SubjectCollection, &row.Value, &row.RecordCreatedAt)
	if err == sql.ErrNoRows {
		return cclRecordRow{}, false
	}
	if !assert.NoError(t, err, "reading the content label record row") {
		return cclRecordRow{}, false
	}
	row.RecordCreatedAt = row.RecordCreatedAt.UTC()
	return row, true
}

// assertCCLRecordRow checks the stored row for (repositoryDID, rkey).
func assertCCLRecordRow(t *testing.T, db *sql.DB, repositoryDID, rkey string, want cclRecordRow) {
	t.Helper()
	got, found := readCCLRecordRow(t, db, repositoryDID, rkey)
	if assert.True(t, found, "a records row must exist for %s %s", repositoryDID, rkey) {
		assert.Equal(t, want, got)
	}
}

// assertNoCCLRecordRow checks that no row is stored for (repositoryDID, rkey).
func assertNoCCLRecordRow(t *testing.T, db *sql.DB, repositoryDID, rkey string) {
	t.Helper()
	var count int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM community_content_label_records
		WHERE repository_did = $1 AND record_key = $2`, repositoryDID, rkey).Scan(&count)
	if assert.NoError(t, err, "counting content label record rows") {
		assert.Zero(t, count, "no records row may exist for %s %s", repositoryDID, rkey)
	}
}

// cclActiveLabelValues returns the sorted values of the active label decisions
// on subjectURI with the given scope and authority. scopeCommunityDID is ""
// for instance scope.
func cclActiveLabelValues(t *testing.T, db *sql.DB, subjectURI, scopeKind, scopeCommunityDID, authorityDID string) []string {
	t.Helper()
	rows, err := db.Query(`
		SELECT value FROM moderation_decisions
		WHERE subject_uri = $1 AND kind = 'label' AND active
		  AND scope_kind = $2 AND scope_community_did IS NOT DISTINCT FROM NULLIF($3, '')
		  AND authority_did = $4`, subjectURI, scopeKind, scopeCommunityDID, authorityDID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	values := []string{}
	for rows.Next() {
		var value string
		require.NoError(t, rows.Scan(&value))
		values = append(values, value)
	}
	require.NoError(t, rows.Err())
	sort.Strings(values)
	return values
}

// cclDecisionCount counts every moderation decision on subjectURI, active or not.
func cclDecisionCount(t *testing.T, db *sql.DB, subjectURI string) int {
	t.Helper()
	return countRows(t, db, `SELECT COUNT(*) FROM moderation_decisions WHERE subject_uri = $1`, subjectURI)
}

// cclLabelAction is one label or retract-label action on a subject.
type cclLabelAction struct {
	Action            string
	Actor             string
	AuthorityDID      string
	ScopeKind         string
	ScopeCommunityDID string
	Origin            string
	LabelValue        string
}

// cclLabelActions lists the label and retract-label actions on subjectURI,
// oldest first.
func cclLabelActions(t *testing.T, db *sql.DB, subjectURI string) []cclLabelAction {
	t.Helper()
	rows, err := db.Query(`
		SELECT action, COALESCE(actor_did, ''), authority_did, scope_kind, COALESCE(scope_community_did, ''),
		       origin, COALESCE(label_value, '')
		FROM moderation_actions
		WHERE subject_uri = $1 AND action IN ('label', 'retract-label')
		ORDER BY created_at, action, id`, subjectURI)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	actions := []cclLabelAction{}
	for rows.Next() {
		var a cclLabelAction
		require.NoError(t, rows.Scan(&a.Action, &a.Actor, &a.AuthorityDID, &a.ScopeKind, &a.ScopeCommunityDID,
			&a.Origin, &a.LabelValue))
		actions = append(actions, a)
	}
	require.NoError(t, rows.Err())
	return actions
}

// cclCommunityLabel and cclCommunityRetraction are the actorless inherited
// actions the firehose writes for did:plc:acccommunity's nsfw mark.
var (
	cclCommunityLabel = cclLabelAction{
		Action: "label", Actor: "", AuthorityDID: "did:plc:acccommunity", ScopeKind: "community",
		ScopeCommunityDID: "did:plc:acccommunity", Origin: "inherited", LabelValue: "nsfw",
	}
	cclCommunityRetraction = cclLabelAction{
		Action: "retract-label", Actor: "", AuthorityDID: "did:plc:acccommunity", ScopeKind: "community",
		ScopeCommunityDID: "did:plc:acccommunity", Origin: "inherited", LabelValue: "nsfw",
	}
)

// cclSubjectVersion reads the community version of subject; 0 when absent.
func cclSubjectVersion(t *testing.T, db *sql.DB, communityDID, subject string) int64 {
	t.Helper()
	var version int64
	err := db.QueryRow(`
		SELECT version FROM community_subject_versions WHERE community_did = $1 AND subject = $2`,
		communityDID, subject).Scan(&version)
	if err == sql.ErrNoRows {
		return 0
	}
	require.NoError(t, err)
	return version
}

// cclPostViewContentLabels reads the post's served content labels through the
// post view read, as its author sees it (a pending post is visible to them).
func cclPostViewContentLabels(t *testing.T, db *sql.DB, postURI string) []posts.ContentLabelView {
	t.Helper()
	views, err := postgres.NewPostRepository(db).GetViewsByURIs(context.Background(), []string{postURI}, accAuthor)
	require.NoError(t, err)
	view := views[postURI]
	require.NotNil(t, view, "the post view of %s must be served to its author", postURI)
	if view.Moderation == nil {
		return nil
	}
	return view.Moderation.ContentLabels
}

// cclCommunityNSFWView is the served nsfw label carrying did:plc:acccommunity's
// community source.
var cclCommunityNSFWView = []posts.ContentLabelView{{
	Value: "nsfw",
	Sources: []posts.ModerationSourceView{{
		AuthorityDID: "did:plc:acccommunity",
		Scope:        posts.ModerationScopeView{Kind: "community", CommunityDID: "did:plc:acccommunity"},
	}},
}}

// B4
func TestCommunityContentLabel_PostMarkFromItsCommunityApplies(t *testing.T) {
	t.Parallel()
	f := newCCRFixture(t, withCCRContentLabels(t))
	ctx := context.Background()
	base := time.Now().UnixMicro()

	postURI := f.posts.indexPV2(t, "cclapplied", cclPostCID, base)
	require.Zero(t, cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI), "fixture: the post starts with no community version")

	require.NoError(t, f.posts.consumer.HandleEvent(ctx,
		cclCreateEvent("did:plc:acccommunity", postURI, cclPostCID, "nsfw", testkit.TID(), base+1_000_000)))

	assert.Equal(t, []string{"nsfw"},
		cclActiveLabelValues(t, f.db, postURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"),
		"one active community-scope nsfw decision by the community")
	assert.Equal(t, 1, cclDecisionCount(t, f.db, postURI), "exactly one decision on the post")
	assert.Equal(t, []cclLabelAction{cclCommunityLabel}, cclLabelActions(t, f.db, postURI),
		"exactly one actorless inherited label action")
	assert.Equal(t, int64(1), cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI),
		"the application advances the post's community version once")
	assert.Equal(t, cclCommunityNSFWView, cclPostViewContentLabels(t, f.db, postURI),
		"the post view serves the community source")
	assertCCLRecordRow(t, f.db, "did:plc:acccommunity", cclRecordKey(postURI, "nsfw"), cclRecordRow{
		RecordCID: cclRecordCID, SubjectURI: postURI, SubjectCollection: cclPostCollection,
		Value: "nsfw", RecordCreatedAt: cclCreatedAtTime,
	})
}

// B5
func TestCommunityContentLabel_PostMarkHeldUntilThePostIsIndexed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// indexPost indexes the post in did:plc:acccommunity at rev.
		indexPost func(t *testing.T, f ccrFixture, postURI, rkey, rev string, timeUS int64)
		// wantVersion is the post's community version after indexing: one
		// for the mark, plus one when an acceptance indexed the post.
		wantVersion int64
	}{
		{
			name: "post create event",
			indexPost: func(t *testing.T, f ccrFixture, _, rkey, _ string, timeUS int64) {
				f.posts.indexPV2(t, rkey, cclPostCID, timeUS)
			},
			wantVersion: 1,
		},
		{
			name: "acceptance direct fetch",
			indexPost: func(t *testing.T, f ccrFixture, postURI, _, rev string, timeUS int64) {
				f.rootFetcher.served = &FetchedPost{
					URI: postURI, CID: cclPostCID,
					Record: pv2Record("did:plc:acccommunity", "a post fetched on acceptance", "body"),
				}
				require.NoError(t, f.posts.consumer.HandleEvent(context.Background(),
					acceptanceEvent("did:plc:acccommunity", postURI, cclPostCID, rev, timeUS)), "acceptance of the unindexed post")
				_, communityDID, storedCID, _, _ := readPV2Post(t, f.db, postURI)
				require.Equal(t, "did:plc:acccommunity", communityDID, "fixture: the fetch indexes the post in its community")
				require.Equal(t, cclPostCID, storedCID)
			},
			wantVersion: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCCRFixture(t, withCCRContentLabels(t))
			ctx := context.Background()
			base := time.Now().UnixMicro()
			revs := increasingTIDs(t, 2)
			const rkey = "cclheld"
			postURI := accPostURI(rkey)
			labelKey := cclRecordKey(postURI, "nsfw")

			require.NoError(t, f.posts.consumer.HandleEvent(ctx,
				cclCreateEvent("did:plc:acccommunity", postURI, cclPostCID, "nsfw", revs[0], base+1_000_000)))

			assert.Zero(t, cclDecisionCount(t, f.db, postURI), "a mark on an unindexed post is held")
			assert.Zero(t, cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI), "holding advances no version")
			heldRow := cclRecordRow{
				RecordCID: cclRecordCID, SubjectURI: postURI, SubjectCollection: cclPostCollection,
				Value: "nsfw", RecordCreatedAt: cclCreatedAtTime,
			}
			assertCCLRecordRow(t, f.db, "did:plc:acccommunity", labelKey, heldRow)

			tt.indexPost(t, f, postURI, rkey, revs[1], base+2_000_000)

			assert.Equal(t, []string{"nsfw"},
				cclActiveLabelValues(t, f.db, postURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"),
				"indexing the post in the record's community applies the held mark")
			assert.Equal(t, []cclLabelAction{cclCommunityLabel}, cclLabelActions(t, f.db, postURI),
				"the held mark applies exactly once")
			assert.Equal(t, tt.wantVersion, cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI))
			assertCCLRecordRow(t, f.db, "did:plc:acccommunity", labelKey, heldRow)
		})
	}
}

// B6
func TestCommunityContentLabel_PostMarkFromAnotherCommunityIsHeld(t *testing.T) {
	t.Parallel()
	f := newCCRFixture(t, withCCRContentLabels(t))
	ctx := context.Background()
	base := time.Now().UnixMicro()

	postURI := f.posts.indexPV2(t, "cclothercommunity", cclPostCID, base)

	require.NoError(t, f.posts.consumer.HandleEvent(ctx,
		cclCreateEvent("did:plc:ccrothercommunity", postURI, cclPostCID, "nsfw", testkit.TID(), base+1_000_000)))

	assert.Zero(t, cclDecisionCount(t, f.db, postURI), "a mark from a community that does not host the post is held")
	assert.Empty(t, cclLabelActions(t, f.db, postURI))
	assert.Zero(t, cclSubjectVersion(t, f.db, "did:plc:ccrothercommunity", postURI))
	assert.Zero(t, cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI))
	assertCCLRecordRow(t, f.db, "did:plc:ccrothercommunity", cclRecordKey(postURI, "nsfw"), cclRecordRow{
		RecordCID: cclRecordCID, SubjectURI: postURI, SubjectCollection: cclPostCollection,
		Value: "nsfw", RecordCreatedAt: cclCreatedAtTime,
	})
}

// B7: records the boundary or the key check refuses.
func TestCommunityContentLabel_RefusedCreatesWriteNothing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		rkey   func(postURI string) string
		record func(postURI string) map[string]interface{}
	}{
		{
			name: "record without createdAt",
			rkey: func(postURI string) string { return cclRecordKey(postURI, "nsfw") },
			record: func(postURI string) map[string]interface{} {
				record := cclRecord(postURI, cclPostCID, "nsfw", cclCreatedAt)
				delete(record, "createdAt")
				return record
			},
		},
		{
			name: "record key derived for another value",
			rkey: func(postURI string) string { return cclRecordKey(postURI, "spoiler") },
			record: func(postURI string) map[string]interface{} {
				return cclRecord(postURI, cclPostCID, "nsfw", cclCreatedAt)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCCRFixture(t, withCCRContentLabels(t))
			base := time.Now().UnixMicro()
			postURI := f.posts.indexPV2(t, "cclrefused", cclPostCID, base)
			rkey := tt.rkey(postURI)

			err := f.posts.consumer.HandleEvent(context.Background(), cclEvent("did:plc:acccommunity", "create",
				rkey, testkit.TID(), cclRecordCID, base+1_000_000, tt.record(postURI)))

			assert.ErrorIs(t, err, ErrPermanentEvent, "the consumer refuses the record permanently")
			assert.Zero(t, cclDecisionCount(t, f.db, postURI))
			assert.Zero(t, cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI))
			assertNoCCLRecordRow(t, f.db, "did:plc:acccommunity", rkey)
		})
	}
}

// A contentLabel record from a repo that is not an indexed community is
// refused for redrive and stores nothing.
func TestCommunityContentLabel_RecordFromARepoThatIsNotACommunityIsRefused(t *testing.T) {
	t.Parallel()
	f := newCCRFixture(t, withCCRContentLabels(t))
	base := time.Now().UnixMicro()
	postURI := f.posts.indexPV2(t, "cclnotacommunity", cclPostCID, base)

	err := f.posts.consumer.HandleEvent(context.Background(),
		cclCreateEvent("did:plc:notacommunity", postURI, cclPostCID, "nsfw", testkit.TID(), base+1_000_000))

	assert.ErrorIs(t, err, ErrUnresolvedReference, "a repo that is not an indexed community is left to the redrive budget")
	assert.Zero(t, cclDecisionCount(t, f.db, postURI))
	assertNoCCLRecordRow(t, f.db, "did:plc:notacommunity", cclRecordKey(postURI, "nsfw"))
}

// A contentLabel record delivered after its subject's author was erased
// stores nothing: it must not recreate the row the erasure deleted.
func TestCommunityContentLabel_RecordOnAnErasedAuthorsPostStoresNothing(t *testing.T) {
	t.Parallel()
	f := newCCRFixture(t, withCCRContentLabels(t))
	ctx := context.Background()
	base := time.Now().UnixMicro()
	postURI := f.posts.indexPV2(t, "cclerasedauthor", cclPostCID, base)
	require.NoError(t, postgres.NewUserRepository(f.db).Delete(ctx, accAuthor), "fixture: erasing the post's author")

	require.NoError(t, f.posts.consumer.HandleEvent(ctx,
		cclCreateEvent("did:plc:acccommunity", postURI, cclPostCID, "nsfw", testkit.TID(), base+1_000_000)))

	assert.Zero(t, cclDecisionCount(t, f.db, postURI))
	assertNoCCLRecordRow(t, f.db, "did:plc:acccommunity", cclRecordKey(postURI, "nsfw"))
}

// B7: an update under an applied record's key that changes what the key names.
func TestCommunityContentLabel_UpdateChangingTheKeyedFieldsIsRejected(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		record func(postURI, otherPostURI string) map[string]interface{}
	}{
		{
			name: "val changed",
			record: func(postURI, _ string) map[string]interface{} {
				return cclRecord(postURI, cclPostCID, "spoiler", cclRewrittenAt)
			},
		},
		{
			name: "subject changed",
			record: func(_, otherPostURI string) map[string]interface{} {
				return cclRecord(otherPostURI, cclOtherPostCID, "nsfw", cclRewrittenAt)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCCRFixture(t, withCCRContentLabels(t))
			ctx := context.Background()
			base := time.Now().UnixMicro()
			revs := increasingTIDs(t, 2)
			postURI := f.posts.indexPV2(t, "cclkeyed", cclPostCID, base)
			otherPostURI := f.posts.indexPV2(t, "cclkeyedother", cclOtherPostCID, base+1)
			labelKey := cclRecordKey(postURI, "nsfw")

			require.NoError(t, f.posts.consumer.HandleEvent(ctx,
				cclCreateEvent("did:plc:acccommunity", postURI, cclPostCID, "nsfw", revs[0], base+1_000_000)))
			require.Equal(t, []string{"nsfw"},
				cclActiveLabelValues(t, f.db, postURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"),
				"fixture: the original record applies")

			err := f.posts.consumer.HandleEvent(ctx, cclEvent("did:plc:acccommunity", "update", labelKey,
				revs[1], cclRejectedCID, base+2_000_000, tt.record(postURI, otherPostURI)))

			assert.ErrorIs(t, err, ErrPermanentEvent, "the update is rejected")
			assert.Equal(t, []string{"nsfw"},
				cclActiveLabelValues(t, f.db, postURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"),
				"the decision is unchanged")
			assert.Equal(t, []cclLabelAction{cclCommunityLabel}, cclLabelActions(t, f.db, postURI))
			assert.Equal(t, int64(1), cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI))
			assert.Zero(t, cclDecisionCount(t, f.db, otherPostURI), "the other post gains no decision")
			assertCCLRecordRow(t, f.db, "did:plc:acccommunity", labelKey, cclRecordRow{
				RecordCID: cclRecordCID, SubjectURI: postURI, SubjectCollection: cclPostCollection,
				Value: "nsfw", RecordCreatedAt: cclCreatedAtTime,
			})
		})
	}
}

// B7: a rewrite that changes only the record's CID and createdAt.
func TestCommunityContentLabel_MetadataRewriteUpdatesOnlyTheStoredRecord(t *testing.T) {
	t.Parallel()
	f := newCCRFixture(t, withCCRContentLabels(t))
	ctx := context.Background()
	base := time.Now().UnixMicro()
	revs := increasingTIDs(t, 2)
	postURI := f.posts.indexPV2(t, "cclrewrite", cclPostCID, base)
	labelKey := cclRecordKey(postURI, "nsfw")

	require.NoError(t, f.posts.consumer.HandleEvent(ctx,
		cclCreateEvent("did:plc:acccommunity", postURI, cclPostCID, "nsfw", revs[0], base+1_000_000)))
	require.Equal(t, []string{"nsfw"},
		cclActiveLabelValues(t, f.db, postURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"),
		"fixture: the original record applies")

	require.NoError(t, f.posts.consumer.HandleEvent(ctx, cclEvent("did:plc:acccommunity", "update", labelKey,
		revs[1], cclRewrittenCID, base+2_000_000, cclRecord(postURI, cclPostCID, "nsfw", cclRewrittenAt))))

	assert.Equal(t, []string{"nsfw"},
		cclActiveLabelValues(t, f.db, postURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"))
	assert.Equal(t, []cclLabelAction{cclCommunityLabel}, cclLabelActions(t, f.db, postURI),
		"a metadata rewrite logs no action")
	assert.Equal(t, int64(1), cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI),
		"a metadata rewrite advances no version")
	assertCCLRecordRow(t, f.db, "did:plc:acccommunity", labelKey, cclRecordRow{
		RecordCID: cclRewrittenCID, SubjectURI: postURI, SubjectCollection: cclPostCollection,
		Value: "nsfw", RecordCreatedAt: cclRewrittenTime,
	})
}

// B8
func TestCommunityContentLabel_NonNSFWValueIsStoredWithoutADecision(t *testing.T) {
	t.Parallel()
	f := newCCRFixture(t, withCCRContentLabels(t))
	base := time.Now().UnixMicro()
	postURI := f.posts.indexPV2(t, "cclspoiler", cclPostCID, base)

	require.NoError(t, f.posts.consumer.HandleEvent(context.Background(),
		cclCreateEvent("did:plc:acccommunity", postURI, cclPostCID, "spoiler", testkit.TID(), base+1_000_000)))

	assert.Zero(t, cclDecisionCount(t, f.db, postURI), "a non-nsfw value makes no decision")
	assert.Empty(t, cclLabelActions(t, f.db, postURI))
	assert.Zero(t, cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI))
	assert.Empty(t, cclPostViewContentLabels(t, f.db, postURI), "the post view serves no spoiler label")
	assertCCLRecordRow(t, f.db, "did:plc:acccommunity", cclRecordKey(postURI, "spoiler"), cclRecordRow{
		RecordCID: cclRecordCID, SubjectURI: postURI, SubjectCollection: cclPostCollection,
		Value: "spoiler", RecordCreatedAt: cclCreatedAtTime,
	})
}

// B9: deleting an applied record, then replaying its create and its delete.
func TestCommunityContentLabel_DeleteRetractsAndReplaysWriteNothing(t *testing.T) {
	t.Parallel()
	f := newCCRFixture(t, withCCRContentLabels(t))
	ctx := context.Background()
	base := time.Now().UnixMicro()
	revs := increasingTIDs(t, 2)
	postURI := f.posts.indexPV2(t, "ccldelete", cclPostCID, base)
	labelKey := cclRecordKey(postURI, "nsfw")

	require.NoError(t, f.posts.consumer.HandleEvent(ctx,
		cclCreateEvent("did:plc:acccommunity", postURI, cclPostCID, "nsfw", revs[0], base+1_000_000)))
	require.Equal(t, []string{"nsfw"},
		cclActiveLabelValues(t, f.db, postURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"),
		"fixture: the record applies")

	require.NoError(t, f.posts.consumer.HandleEvent(ctx,
		cclDeleteEvent("did:plc:acccommunity", labelKey, revs[1], base+2_000_000)))

	assertRetracted := func(when string) {
		t.Helper()
		assert.Empty(t,
			cclActiveLabelValues(t, f.db, postURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"),
			"%s: the community decision is inactive", when)
		assert.Equal(t, 1, cclDecisionCount(t, f.db, postURI), "%s: the ended decision remains", when)
		assert.Equal(t, []cclLabelAction{cclCommunityLabel, cclCommunityRetraction}, cclLabelActions(t, f.db, postURI),
			"%s: one actorless retract-label follows the label", when)
		assert.Equal(t, int64(2), cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI),
			"%s: the retraction advances the version once", when)
		assert.Empty(t, cclPostViewContentLabels(t, f.db, postURI), "%s: the view drops the community source", when)
	}
	assertRetracted("after the delete")

	require.NoError(t, f.posts.consumer.HandleEvent(ctx,
		cclCreateEvent("did:plc:acccommunity", postURI, cclPostCID, "nsfw", revs[0], base+3_000_000)),
		"stale replay of the create at its original rev")
	require.NoError(t, f.posts.consumer.HandleEvent(ctx,
		cclDeleteEvent("did:plc:acccommunity", labelKey, revs[1], base+4_000_000)),
		"equal-rev replay of the delete")

	assertRetracted("after the replays")
	assertNoCCLRecordRow(t, f.db, "did:plc:acccommunity", labelKey)
}

// B9: deletes that reach a record never applied.
func TestCommunityContentLabel_DeleteOfAnUnappliedRecordLeavesNothing(t *testing.T) {
	t.Parallel()

	t.Run("delete before its older create", func(t *testing.T) {
		t.Parallel()
		f := newCCRFixture(t, withCCRContentLabels(t))
		ctx := context.Background()
		base := time.Now().UnixMicro()
		revs := increasingTIDs(t, 2)
		postURI := f.posts.indexPV2(t, "ccllatecreate", cclPostCID, base)
		labelKey := cclRecordKey(postURI, "nsfw")

		require.NoError(t, f.posts.consumer.HandleEvent(ctx,
			cclDeleteEvent("did:plc:acccommunity", labelKey, revs[1], base+1_000_000)))
		require.NoError(t, f.posts.consumer.HandleEvent(ctx,
			cclCreateEvent("did:plc:acccommunity", postURI, cclPostCID, "nsfw", revs[0], base+2_000_000)),
			"the create, older than the delete already seen")

		assert.Zero(t, cclDecisionCount(t, f.db, postURI))
		assert.Empty(t, cclLabelActions(t, f.db, postURI))
		assert.Zero(t, cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI))
		assertNoCCLRecordRow(t, f.db, "did:plc:acccommunity", labelKey)
	})

	t.Run("delete of a held record, then its post indexed", func(t *testing.T) {
		t.Parallel()
		f := newCCRFixture(t, withCCRContentLabels(t))
		ctx := context.Background()
		base := time.Now().UnixMicro()
		revs := increasingTIDs(t, 2)
		const rkey = "ccldeleteheld"
		postURI := accPostURI(rkey)
		labelKey := cclRecordKey(postURI, "nsfw")

		require.NoError(t, f.posts.consumer.HandleEvent(ctx,
			cclCreateEvent("did:plc:acccommunity", postURI, cclPostCID, "nsfw", revs[0], base+1_000_000)))
		assertCCLRecordRow(t, f.db, "did:plc:acccommunity", labelKey, cclRecordRow{
			RecordCID: cclRecordCID, SubjectURI: postURI, SubjectCollection: cclPostCollection,
			Value: "nsfw", RecordCreatedAt: cclCreatedAtTime,
		})

		require.NoError(t, f.posts.consumer.HandleEvent(ctx,
			cclDeleteEvent("did:plc:acccommunity", labelKey, revs[1], base+2_000_000)))
		assertNoCCLRecordRow(t, f.db, "did:plc:acccommunity", labelKey)

		f.posts.indexPV2(t, rkey, cclPostCID, base+3_000_000)

		assert.Zero(t, cclDecisionCount(t, f.db, postURI), "a deleted held record never applies")
		assert.Empty(t, cclLabelActions(t, f.db, postURI))
		assert.Zero(t, cclSubjectVersion(t, f.db, "did:plc:acccommunity", postURI))
	})
}
