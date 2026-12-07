//go:build integration

package jetstream

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/comments"
	"Coves/internal/core/moderation"
	"Coves/internal/db/postgres"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A community marks a comment NSFW with the same contentLabel record it uses
// for posts. The comment's community is the one its parent chain reaches, not
// the one its own root_uri names, so a comment mark is held until the chain
// reaches a post indexed in the record's community, applied when it does,
// demoted by a system retract-label when the comment is re-created under
// another community's post, and re-applied by a system label when it comes
// back. A chain that does not resolve changes nothing.

const (
	cclCommentCollection = "social.coves.community.comment"

	// Real dag-cbor CIDv1 strings: the record parser checks subject.cid.
	cclCommentCID        = "bafyreihq2und4je6m7nwvetept5uyqkelcsp2agq3e2yiepag576i66qqi"
	cclReplyCID          = "bafyreibkt6iojlydiu3x2x3lwqz7dhmyqw52whm65depi56ktpu5ifydby"
	cclCommentUnderDCID  = "bafyreibjshrdb5z3dmbbpjpfyttqnj2d5l2mjk3vhphfghlxfs6znazyoe"
	cclCommentRelinkCID  = "bafyreibjxf3fdfehzuaf3pa3xhj25gvjsnmrjpk55kf7gzjyja7frj5t4y"
	cclCommentRootRkey   = "cclcroot"
	cclCommentOtherRkey  = "cclcotherroot"
	cclCommentRkey       = "cclccomment"
	cclReplyRkey         = "cclcreply"
	cclMissingParentRkey = "cclcmissingparent"
	cclUnindexedRootRkey = "cclcneverindexed"
)

// cclSubjectMovedLabelActions lists the label and retract-label actions on
// subjectURI whose reason is moderation.ReasonSubjectMoved, oldest first: the
// system actions a comment's move between communities writes.
func cclSubjectMovedLabelActions(t *testing.T, db *sql.DB, subjectURI string) []cclLabelAction {
	t.Helper()
	moved := []cclLabelAction{}
	rows, err := db.Query(`
		SELECT action, COALESCE(actor_did, ''), authority_did, scope_kind, COALESCE(scope_community_did, ''),
		       origin, COALESCE(label_value, '')
		FROM moderation_actions
		WHERE subject_uri = $1 AND action IN ('label', 'retract-label') AND reason = $2
		ORDER BY created_at, action, id`, subjectURI, moderation.ReasonSubjectMoved)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var a cclLabelAction
		require.NoError(t, rows.Scan(&a.Action, &a.Actor, &a.AuthorityDID, &a.ScopeKind, &a.ScopeCommunityDID,
			&a.Origin, &a.LabelValue))
		moved = append(moved, a)
	}
	require.NoError(t, rows.Err())
	return moved
}

// cclCommentServedLabels reads the comment's served content labels through the
// comment repository read getComments uses.
func cclCommentServedLabels(t *testing.T, db *sql.DB, commentURI string) []comments.ContentLabelView {
	t.Helper()
	labels, err := postgres.NewCommentRepository(db).ActiveLabelsByURIs(context.Background(), []string{commentURI})
	require.NoError(t, err)
	return labels[commentURI]
}

// cclCommunityNSFWCommentView is the served comment nsfw label carrying
// did:plc:acccommunity's community source.
var cclCommunityNSFWCommentView = []comments.ContentLabelView{{
	Value: "nsfw",
	Sources: []comments.ModerationSourceView{{
		AuthorityDID: "did:plc:acccommunity",
		Scope:        comments.ModerationScopeView{Kind: "community", CommunityDID: "did:plc:acccommunity"},
	}},
}}

// cclCommentMarkState is where a comment mark by did:plc:acccommunity ends.
type cclCommentMarkState int

const (
	cclMarkHeld      cclCommentMarkState = iota // no decision, no action, no version
	cclMarkApplied                              // one active decision, one label action, version 1
	cclMarkDemoted                              // applied, then a system retract-label: inactive, version 2
	cclMarkReapplied                            // demoted, then a system label: active, version 3
)

// assertCCLCommentMark checks the decision, actions, version and served labels
// of the mark by did:plc:acccommunity on subjectURI, and that its records row
// is stored with cclRecordCID and cclCreatedAt.
func assertCCLCommentMark(t *testing.T, db *sql.DB, subjectURI string, state cclCommentMarkState) {
	t.Helper()
	const community = "did:plc:acccommunity"

	switch state {
	case cclMarkHeld:
		assert.Zero(t, cclDecisionCount(t, db, subjectURI), "a held mark makes no decision")
		assert.Empty(t, cclLabelActions(t, db, subjectURI), "a held mark logs no action")
		assert.Zero(t, cclSubjectVersion(t, db, community, subjectURI), "holding advances no version")
		assert.Empty(t, cclCommentServedLabels(t, db, subjectURI), "a held mark is not served")
	case cclMarkApplied:
		assert.Equal(t, []string{"nsfw"}, cclActiveLabelValues(t, db, subjectURI, "community", community, community),
			"one active community-scope nsfw decision by the community")
		assert.Equal(t, 1, cclDecisionCount(t, db, subjectURI), "exactly one decision on the comment")
		assert.Equal(t, []cclLabelAction{cclCommunityLabel}, cclLabelActions(t, db, subjectURI),
			"exactly one actorless inherited label action")
		assert.Empty(t, cclSubjectMovedLabelActions(t, db, subjectURI), "no system move action")
		assert.Equal(t, int64(1), cclSubjectVersion(t, db, community, subjectURI),
			"the application advances the comment's community version once")
		assert.Equal(t, cclCommunityNSFWCommentView, cclCommentServedLabels(t, db, subjectURI),
			"the comment is served with the community source")
	case cclMarkDemoted:
		assert.Empty(t, cclActiveLabelValues(t, db, subjectURI, "community", community, community),
			"the demoted decision is inactive")
		assert.Equal(t, 1, cclDecisionCount(t, db, subjectURI), "the ended decision remains")
		assert.Equal(t, []cclLabelAction{cclCommunityLabel, cclCommunityRetraction}, cclLabelActions(t, db, subjectURI),
			"one actorless retract-label follows the label")
		assert.Equal(t, []cclLabelAction{cclCommunityRetraction}, cclSubjectMovedLabelActions(t, db, subjectURI),
			"the retract-label is the system action for a moved subject")
		assert.Equal(t, int64(2), cclSubjectVersion(t, db, community, subjectURI),
			"the demotion advances the version once more")
		assert.Empty(t, cclCommentServedLabels(t, db, subjectURI), "the demoted mark is not served")
	case cclMarkReapplied:
		assert.Equal(t, []string{"nsfw"}, cclActiveLabelValues(t, db, subjectURI, "community", community, community),
			"the re-applied decision is active")
		assert.Equal(t, 1, cclDecisionCount(t, db, subjectURI), "the same decision is re-activated")
		assert.Equal(t, []cclLabelAction{cclCommunityLabel, cclCommunityRetraction, cclCommunityLabel}, cclLabelActions(t, db, subjectURI),
			"a system label follows the system retract-label")
		assert.Equal(t, []cclLabelAction{cclCommunityRetraction, cclCommunityLabel}, cclSubjectMovedLabelActions(t, db, subjectURI),
			"both the demotion and the re-application are system actions for a moved subject")
		assert.Equal(t, int64(3), cclSubjectVersion(t, db, community, subjectURI),
			"the re-application advances the version again")
		assert.Equal(t, cclCommunityNSFWCommentView, cclCommentServedLabels(t, db, subjectURI),
			"the re-applied mark is served")
	default:
		t.Fatalf("unknown comment mark state %d", state)
	}

	assertCCLRecordRow(t, db, community, cclRecordKey(subjectURI, "nsfw"), cclRecordRow{
		RecordCID: cclRecordCID, SubjectURI: subjectURI, SubjectCollection: cclCommentCollection,
		Value: "nsfw", RecordCreatedAt: cclCreatedAtTime,
	})
}

// cclIndexComment delivers a comment create through the comment consumer.
func cclIndexComment(t *testing.T, f ccrFixture, rkey, cid, rootURI, rootCID, parentURI, parentCID, rev string, timeUS int64) error {
	t.Helper()
	return f.comments.HandleEvent(context.Background(), revCommitEvent(
		ccrCommenter, CommentCollection, "create", rkey, rev, cid, timeUS,
		revCommentRecord("a comment", rootURI, rootCID, parentURI, parentCID)))
}

// cclCommentStep names one event delivered through a real HandleEvent call,
// or a check of the state between events.
type cclCommentStep int

const (
	cclStepRoot                      cclCommentStep = iota // postv2 root in C (did:plc:acccommunity)
	cclStepOtherRoot                                       // postv2 root in D (ccrOtherCommunity)
	cclStepAcceptRoot                                      // C accepts the unindexed C root, which the direct fetch indexes
	cclStepComment                                         // the comment replying to the C root (also its re-creation back there)
	cclStepReply                                           // the reply whose parent is the comment
	cclStepMarkComment                                     // C's nsfw mark on the comment
	cclStepMarkReply                                       // C's nsfw mark on the reply
	cclStepForgedComment                                   // the comment shown under the C root (parent) naming the D root as its root
	cclStepMisrootedComment                                // the comment shown under the D root (parent) naming the C root as its root
	cclStepCommentDelete                                   // the commenter deletes the comment
	cclStepCommentUnderOtherRoot                           // the comment (re-)created at the same URI replying to the D root
	cclStepCommentUnderMissingParent                       // the comment (re-)created under a comment that is never indexed
	cclStepCommentUnderUnindexedRoot                       // the comment (re-)created replying to a post that is never indexed
	cclStepCommentUnderReply                               // the comment (re-)created replying to its own reply: a loop
	cclStepCheckHeld                                       // check: the subject's mark is held at this point
)

// B10, B11, B12, B13, B14, B15
func TestCommunityContentLabel_CommentMarkLifecycle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		steps        []cclCommentStep
		subjectReply bool // the marked subject is the reply, not the comment
		want         cclCommentMarkState
	}{
		// B10, and B11's comment and post indexed before the record.
		{name: "B10 root, comment, then the mark applies on consumption", steps: []cclCommentStep{cclStepRoot, cclStepComment, cclStepMarkComment}, want: cclMarkApplied},
		{name: "B10 nested reply marked", steps: []cclCommentStep{cclStepRoot, cclStepComment, cclStepReply, cclStepMarkReply}, subjectReply: true, want: cclMarkApplied},
		// B11
		{name: "B11 mark held until the comment is indexed", steps: []cclCommentStep{cclStepRoot, cclStepMarkComment, cclStepCheckHeld, cclStepComment}, want: cclMarkApplied},
		{name: "B11 mark held until the root post is indexed", steps: []cclCommentStep{cclStepComment, cclStepMarkComment, cclStepCheckHeld, cclStepRoot}, want: cclMarkApplied},
		{name: "B11 mark held until the root post is indexed by acceptance direct fetch", steps: []cclCommentStep{cclStepComment, cclStepMarkComment, cclStepCheckHeld, cclStepAcceptRoot}, want: cclMarkApplied},
		{name: "B11 marked reply held until its parent completes the chain", steps: []cclCommentStep{cclStepRoot, cclStepReply, cclStepMarkReply, cclStepCheckHeld, cclStepComment}, subjectReply: true, want: cclMarkApplied},
		{name: "B11 forged root names D, chain reaches C: applies when C's post is indexed", steps: []cclCommentStep{cclStepOtherRoot, cclStepForgedComment, cclStepMarkComment, cclStepCheckHeld, cclStepRoot}, want: cclMarkApplied},
		{name: "B11 mark before both the comment and its root", steps: []cclCommentStep{cclStepMarkComment, cclStepComment, cclStepCheckHeld, cclStepRoot}, want: cclMarkApplied},
		// B12
		{name: "B12 root names C, chain reaches D: the C mark is held", steps: []cclCommentStep{cclStepRoot, cclStepOtherRoot, cclStepMisrootedComment, cclStepMarkComment}, want: cclMarkHeld},
		// B13
		{name: "B13 marked comment re-created under D's post is demoted", steps: []cclCommentStep{cclStepRoot, cclStepOtherRoot, cclStepComment, cclStepMarkComment, cclStepCommentDelete, cclStepCommentUnderOtherRoot}, want: cclMarkDemoted},
		{name: "B13 marked comment re-created under D's post, then back under C's post, is re-applied", steps: []cclCommentStep{cclStepRoot, cclStepOtherRoot, cclStepComment, cclStepMarkComment, cclStepCommentDelete, cclStepCommentUnderOtherRoot, cclStepCommentDelete, cclStepComment}, want: cclMarkReapplied},
		// B14
		{name: "B14 marked reply's parent re-created under D's post is demoted", steps: []cclCommentStep{cclStepRoot, cclStepOtherRoot, cclStepComment, cclStepReply, cclStepMarkReply, cclStepCommentDelete, cclStepCommentUnderOtherRoot}, subjectReply: true, want: cclMarkDemoted},
		// B15: an unresolved parent chain changes nothing.
		{name: "B15 held mark stays held: missing parent", steps: []cclCommentStep{cclStepReply, cclStepMarkReply, cclStepRoot}, subjectReply: true, want: cclMarkHeld},
		{name: "B15 held mark stays held: missing post", steps: []cclCommentStep{cclStepMarkComment, cclStepComment}, want: cclMarkHeld},
		{name: "B15 held mark stays held: loop", steps: []cclCommentStep{cclStepRoot, cclStepReply, cclStepMarkComment, cclStepCommentUnderReply}, want: cclMarkHeld},
		{name: "B15 applied mark stays applied: missing parent", steps: []cclCommentStep{cclStepRoot, cclStepComment, cclStepMarkComment, cclStepCommentDelete, cclStepCommentUnderMissingParent}, want: cclMarkApplied},
		{name: "B15 applied mark stays applied: missing post", steps: []cclCommentStep{cclStepRoot, cclStepComment, cclStepMarkComment, cclStepCommentDelete, cclStepCommentUnderUnindexedRoot}, want: cclMarkApplied},
		{name: "B15 applied mark stays applied: loop", steps: []cclCommentStep{cclStepRoot, cclStepComment, cclStepReply, cclStepMarkComment, cclStepCommentDelete, cclStepCommentUnderReply}, want: cclMarkApplied},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCCRFixture(t, withCCRContentLabels(t))
			ctx := context.Background()
			base := time.Now().UnixMicro()
			revs := increasingTIDs(t, len(tt.steps))

			rootURI := accPostURI(cclCommentRootRkey)
			otherRootURI := accPostURI(cclCommentOtherRkey)
			commentURI := ccrCommentURI(cclCommentRkey)
			replyURI := ccrCommentURI(cclReplyRkey)
			subjectURI := commentURI
			if tt.subjectReply {
				subjectURI = replyURI
			}

			for i, step := range tt.steps {
				rev := revs[i]
				timeUS := base + int64(i+1)*1_000_000
				switch step {
				case cclStepRoot:
					require.NoError(t, f.posts.consumer.HandleEvent(ctx, pv2Event(
						accAuthor, "create", cclCommentRootRkey, rev, cclPostCID, timeUS,
						pv2Record(accCommunity, "thread root", "root body"))), "C root post")
				case cclStepOtherRoot:
					require.NoError(t, f.posts.consumer.HandleEvent(ctx, pv2Event(
						accAuthor, "create", cclCommentOtherRkey, rev, cclOtherPostCID, timeUS,
						pv2Record(ccrOtherCommunity, "other root", "other body"))), "D root post")
				case cclStepAcceptRoot:
					f.rootFetcher.served = &FetchedPost{
						URI: rootURI, CID: cclPostCID,
						Record: pv2Record(accCommunity, "thread root", "root body"),
					}
					require.NoError(t, f.posts.consumer.HandleEvent(ctx, acceptanceEvent(
						accCommunity, rootURI, cclPostCID, rev, timeUS)), "acceptance of the unindexed C root")
				case cclStepComment:
					require.NoError(t, cclIndexComment(t, f, cclCommentRkey, cclCommentCID,
						rootURI, cclPostCID, rootURI, cclPostCID, rev, timeUS), "comment under the C root")
				case cclStepReply:
					require.NoError(t, cclIndexComment(t, f, cclReplyRkey, cclReplyCID,
						rootURI, cclPostCID, commentURI, cclCommentCID, rev, timeUS), "reply to the comment")
				case cclStepMarkComment:
					require.NoError(t, f.posts.consumer.HandleEvent(ctx, cclCreateEvent(
						accCommunity, commentURI, cclCommentCID, "nsfw", rev, timeUS)), "C's mark on the comment")
				case cclStepMarkReply:
					require.NoError(t, f.posts.consumer.HandleEvent(ctx, cclCreateEvent(
						accCommunity, replyURI, cclReplyCID, "nsfw", rev, timeUS)), "C's mark on the reply")
				case cclStepForgedComment:
					require.NoError(t, cclIndexComment(t, f, cclCommentRkey, cclCommentCID,
						otherRootURI, cclOtherPostCID, rootURI, cclPostCID, rev, timeUS), "forged comment")
				case cclStepMisrootedComment:
					require.NoError(t, cclIndexComment(t, f, cclCommentRkey, cclCommentCID,
						rootURI, cclPostCID, otherRootURI, cclOtherPostCID, rev, timeUS), "misrooted comment")
				case cclStepCommentDelete:
					require.NoError(t, f.comments.HandleEvent(ctx, revCommitEvent(
						ccrCommenter, CommentCollection, "delete", cclCommentRkey, rev, "", timeUS, nil)), "comment delete")
				case cclStepCommentUnderOtherRoot:
					require.NoError(t, cclIndexComment(t, f, cclCommentRkey, cclCommentUnderDCID,
						otherRootURI, cclOtherPostCID, otherRootURI, cclOtherPostCID, rev, timeUS), "comment under the D root")
				case cclStepCommentUnderMissingParent:
					require.NoError(t, cclIndexComment(t, f, cclCommentRkey, cclCommentRelinkCID,
						rootURI, cclPostCID, ccrCommentURI(cclMissingParentRkey), cclRewrittenCID, rev, timeUS),
						"comment under a never-indexed parent comment")
				case cclStepCommentUnderUnindexedRoot:
					unindexedURI := accPostURI(cclUnindexedRootRkey)
					err := cclIndexComment(t, f, cclCommentRkey, cclCommentRelinkCID,
						unindexedURI, cclRejectedCID, unindexedURI, cclRejectedCID, rev, timeUS)
					if err != nil {
						require.ErrorIs(t, err, ErrUnresolvedReference, "comment under a never-indexed post")
					}
				case cclStepCommentUnderReply:
					require.NoError(t, cclIndexComment(t, f, cclCommentRkey, cclCommentRelinkCID,
						rootURI, cclPostCID, replyURI, cclReplyCID, rev, timeUS), "comment replying to its own reply")
				case cclStepCheckHeld:
					assert.Zero(t, cclDecisionCount(t, f.db, subjectURI), "step %d: the mark is still held", i)
					assert.Zero(t, cclSubjectVersion(t, f.db, accCommunity, subjectURI), "step %d: holding advances no version", i)
				default:
					t.Fatalf("unknown step %d", step)
				}
			}

			assertCCLCommentMark(t, f.db, subjectURI, tt.want)
			if tt.subjectReply {
				assert.Zero(t, cclDecisionCount(t, f.db, commentURI), "the reply's mark leaves its parent comment alone")
			}
		})
	}
}

// B15b: a metadata-only rewrite of an applied comment mark, then its delete.
func TestCommunityContentLabel_CommentMarkRewriteThenDelete(t *testing.T) {
	t.Parallel()
	f := newCCRFixture(t, withCCRContentLabels(t))
	ctx := context.Background()
	base := time.Now().UnixMicro()
	revs := increasingTIDs(t, 4)
	rootURI := f.posts.indexPV2(t, cclCommentRootRkey, cclPostCID, base)
	commentURI := ccrCommentURI(cclCommentRkey)
	labelKey := cclRecordKey(commentURI, "nsfw")

	require.NoError(t, cclIndexComment(t, f, cclCommentRkey, cclCommentCID,
		rootURI, cclPostCID, rootURI, cclPostCID, revs[0], base+1_000_000), "comment under the C root")
	require.NoError(t, f.posts.consumer.HandleEvent(ctx,
		cclCreateEvent(accCommunity, commentURI, cclCommentCID, "nsfw", revs[1], base+2_000_000)))
	require.Equal(t, []string{"nsfw"},
		cclActiveLabelValues(t, f.db, commentURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"),
		"fixture: the comment mark applies")

	require.NoError(t, f.posts.consumer.HandleEvent(ctx, cclEvent(accCommunity, "update", labelKey,
		revs[2], cclRewrittenCID, base+3_000_000, cclRecord(commentURI, cclCommentCID, "nsfw", cclRewrittenAt))))

	assert.Equal(t, []string{"nsfw"},
		cclActiveLabelValues(t, f.db, commentURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"),
		"a metadata rewrite leaves the decision active")
	assert.Equal(t, 1, cclDecisionCount(t, f.db, commentURI))
	assert.Equal(t, []cclLabelAction{cclCommunityLabel}, cclLabelActions(t, f.db, commentURI),
		"a metadata rewrite logs no action")
	assert.Equal(t, int64(1), cclSubjectVersion(t, f.db, "did:plc:acccommunity", commentURI),
		"a metadata rewrite advances no version")
	assertCCLRecordRow(t, f.db, "did:plc:acccommunity", labelKey, cclRecordRow{
		RecordCID: cclRewrittenCID, SubjectURI: commentURI, SubjectCollection: cclCommentCollection,
		Value: "nsfw", RecordCreatedAt: cclRewrittenTime,
	})

	require.NoError(t, f.posts.consumer.HandleEvent(ctx,
		cclDeleteEvent(accCommunity, labelKey, revs[3], base+4_000_000)))

	assert.Empty(t,
		cclActiveLabelValues(t, f.db, commentURI, "community", "did:plc:acccommunity", "did:plc:acccommunity"),
		"the delete ends the decision")
	assert.Equal(t, 1, cclDecisionCount(t, f.db, commentURI), "the ended decision remains")
	assert.Equal(t, []cclLabelAction{cclCommunityLabel, cclCommunityRetraction}, cclLabelActions(t, f.db, commentURI),
		"one actorless retract-label follows the label")
	assert.Empty(t, cclSubjectMovedLabelActions(t, f.db, commentURI), "a delete is not a move")
	assert.Equal(t, int64(2), cclSubjectVersion(t, f.db, "did:plc:acccommunity", commentURI),
		"the retraction advances the version once")
	assert.Empty(t, cclCommentServedLabels(t, f.db, commentURI), "the comment is no longer served with the community source")
}
