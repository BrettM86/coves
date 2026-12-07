//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/moderation"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cclRaceActiveLabelDecisions counts active community-scope label decisions
// of communityDID on the comment.
func cclRaceActiveLabelDecisions(t *testing.T, db *sql.DB, communityDID string) int {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRow(`
		SELECT COUNT(*) FROM moderation_decisions
		WHERE subject_uri = $1 AND authority_did = $2 AND scope_kind = 'community'
		  AND scope_community_did = $2 AND kind = 'label' AND active`,
		ccrRepoSubjectURI, communityDID).Scan(&count))
	return count
}

// cclRaceRecordState reads the stored record's state.
func cclRaceRecordState(t *testing.T, db *sql.DB, communityDID, recordKey string) string {
	t.Helper()
	var state string
	require.NoError(t, db.QueryRow(`
		SELECT state FROM community_content_label_records WHERE repository_did = $1 AND record_key = $2`,
		communityDID, recordKey).Scan(&state))
	return state
}

// B16: an application of C's nsfw mark that resolved the thread to C and is
// still writing the decision when the commenter re-creates the comment under
// D's post must not leave C's mark active. The ApplyHeldForComment run for the
// re-created comment waits for the in-flight application, and the mark ends
// demoted: a label followed by a system retract-label.
//
// The gate transaction holds moderation_decisions in SHARE mode, so
// RecordContentLabel's application blocks at its decision write after it has
// taken the subject lock and resolved the thread to C.
func TestCommunityContentLabelRepository_ApplicationRacingAMoveIsDemoted(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := testkit.DB(t)
	repo := NewCommunityContentLabelRepository(db, fixtures.ModerationOutcomeGates(t))
	thread := seedCCRRepoThread(t, db)
	recordKey := moderation.CommunityContentLabelRecordKey(ccrRepoSubjectURI, "nsfw")

	gate, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	require.NoError(t, err)
	t.Cleanup(func() { _ = gate.Rollback() })
	var gatePID int
	require.NoError(t, gate.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&gatePID))
	_, err = gate.ExecContext(ctx, `LOCK TABLE moderation_decisions IN SHARE MODE`)
	require.NoError(t, err)

	type result struct {
		outcome moderation.CommunityContentLabelOutcome
		err     error
	}
	recorded := make(chan result, 1)
	go func() {
		outcome, err := repo.RecordContentLabel(ctx, moderation.CommunityContentLabel{
			RepositoryDID: thread.communityDID, RecordKey: recordKey,
			RecordCID: "bafyreicclracerecord", Rev: testkit.TID(),
			SubjectURI: ccrRepoSubjectURI, SubjectCID: "bafyreiccrreposubject", Value: "nsfw",
			RecordCreatedAt: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC),
		})
		recorded <- result{outcome, err}
	}()

	var recordPID int
	testkit.WaitFor(t, 10*time.Second, func() (bool, error) {
		if len(recorded) > 0 {
			r := <-recorded
			t.Fatalf("RecordContentLabel finished while moderation_decisions was locked: outcome %q, err %v", r.outcome, r.err)
		}
		pid, err := ccrRepoBlockedBy(ctx, gate, gatePID)
		recordPID = pid
		return pid != 0, err
	}, testkit.WithDescription("RecordContentLabel's application waiting behind the gate"))

	// The commenter re-creates the comment under D's post while the
	// application, which resolved the thread to C, is still writing.
	ccrRepoReparentComment(t, db, thread.otherRootURI, "bafyreicclracemoved")
	reconciled := make(chan error, 1)
	go func() { reconciled <- repo.ApplyHeldForComment(ctx, ccrRepoSubjectURI) }()

	testkit.WaitFor(t, 10*time.Second, func() (bool, error) {
		if len(reconciled) > 0 {
			t.Fatalf("ApplyHeldForComment finished while the application was in flight: err %v", <-reconciled)
		}
		pid, err := ccrRepoBlockedBy(ctx, gate, recordPID)
		return pid != 0, err
	}, testkit.WithDescription("ApplyHeldForComment waiting behind RecordContentLabel's application"))

	require.NoError(t, gate.Rollback())

	select {
	case r := <-recorded:
		require.NoError(t, r.err, "RecordContentLabel")
	case <-ctx.Done():
		t.Fatal("RecordContentLabel did not finish after the gate was released")
	}
	select {
	case err := <-reconciled:
		require.NoError(t, err, "ApplyHeldForComment")
	case <-ctx.Done():
		t.Fatal("ApplyHeldForComment did not finish after the gate was released")
	}

	assert.Equal(t, 0, cclRaceActiveLabelDecisions(t, db, "did:plc:community-ccrrepoc"),
		"C's mark must not stay active on a comment now shown under D's post")
	assert.Equal(t, "held", cclRaceRecordState(t, db, "did:plc:community-ccrrepoc", recordKey),
		"the mark must return to held, so it re-applies if the comment comes back")

	actions := ccrRepoActions(t, db)
	require.Len(t, actions, 2, "the label and its demotion")
	assert.Equal(t, ccrRepoActionRow{
		id: actions[0].id, actor: "", action: "label", origin: "inherited",
	}, actions[0], "the application is an actorless label")
	assert.Equal(t, ccrRepoActionRow{
		id: actions[1].id, actor: "", action: "retract-label", origin: "inherited",
		reason: "social.coves.moderation.defs#reasonSubjectMoved", reverses: actions[0].id,
	}, actions[1], "the demotion is a system retract-label reversing the label")
	assert.Equal(t, int64(2), ccrRepoSubjectVersion(t, db, "did:plc:community-ccrrepoc"),
		"the application and the demotion each advance C's version of the comment")
}

// Two reconciles of one held mark that hold no subject advisory lock (the
// per-key loop of ApplyHeldForComment and of ApplyHeldForPost runs after
// their advisory-lock transactions commit) must apply it once. The record row
// lock serializes them: the second waits for the first's application and then
// finds the mark applied.
//
// The gate transaction holds moderation_decisions in SHARE mode, so the first
// reconcile blocks at its decision write after it has read the held row.
func TestCommunityContentLabelRepository_ConcurrentReconcilesApplyOnce(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := testkit.DB(t)
	repo := NewCommunityContentLabelRepository(db, fixtures.ModerationOutcomeGates(t))
	thread := seedCCRRepoThread(t, db)
	recordKey := moderation.CommunityContentLabelRecordKey(ccrRepoSubjectURI, "nsfw")
	_, err := db.ExecContext(ctx, `
		INSERT INTO community_content_label_records
		    (repository_did, record_key, record_cid, subject_uri, subject_cid, subject_collection,
		     value, record_created_at, state)
		VALUES ($1, $2, 'bafyreicclracerecord', $3, 'bafyreiccrreposubject', $4, 'nsfw', NOW(), 'held')`,
		thread.communityDID, recordKey, ccrRepoSubjectURI, moderation.CommentCollection)
	require.NoError(t, err)

	gate, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	require.NoError(t, err)
	t.Cleanup(func() { _ = gate.Rollback() })
	var gatePID int
	require.NoError(t, gate.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&gatePID))
	_, err = gate.ExecContext(ctx, `LOCK TABLE moderation_decisions IN SHARE MODE`)
	require.NoError(t, err)

	first := make(chan error, 1)
	go func() { first <- repo.ApplyHeldForComment(ctx, ccrRepoSubjectURI) }()
	var firstPID int
	testkit.WaitFor(t, 10*time.Second, func() (bool, error) {
		if len(first) > 0 {
			t.Fatalf("ApplyHeldForComment finished while moderation_decisions was locked: err %v", <-first)
		}
		pid, err := ccrRepoBlockedBy(ctx, gate, gatePID)
		firstPID = pid
		return pid != 0, err
	}, testkit.WithDescription("the first reconcile waiting behind the gate"))

	second := make(chan error, 1)
	go func() { second <- repo.ApplyHeldForPost(ctx, thread.rootURI) }()
	testkit.WaitFor(t, 10*time.Second, func() (bool, error) {
		if len(second) > 0 {
			t.Fatalf("ApplyHeldForPost finished while the first reconcile was in flight: err %v", <-second)
		}
		var waiting bool
		err := gate.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM pg_locks
			               WHERE NOT granted AND pid <> $2
			                 AND ($1 = ANY (pg_blocking_pids(pid)) OR $2 = ANY (pg_blocking_pids(pid))))`,
			gatePID, firstPID).Scan(&waiting)
		return waiting, err
	}, testkit.WithDescription("the second reconcile waiting behind the first or the gate"))

	require.NoError(t, gate.Rollback())

	for name, done := range map[string]chan error{"ApplyHeldForComment": first, "ApplyHeldForPost": second} {
		select {
		case err := <-done:
			require.NoError(t, err, name)
		case <-ctx.Done():
			t.Fatalf("%s did not finish after the gate was released", name)
		}
	}

	assert.Equal(t, 1, cclRaceActiveLabelDecisions(t, db, thread.communityDID), "the mark is active once")
	assert.Equal(t, "applied", cclRaceRecordState(t, db, thread.communityDID, recordKey))
	actions := ccrRepoActions(t, db)
	require.Len(t, actions, 1, "one reconcile applies the mark; the other finds it applied")
	assert.Equal(t, "label", actions[0].action)
	assert.Equal(t, int64(1), ccrRepoSubjectVersion(t, db, thread.communityDID),
		"the single application advances the subject's version once")
}
