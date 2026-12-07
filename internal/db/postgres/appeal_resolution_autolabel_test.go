//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"Coves/internal/classifier/cloudflare/cloudflaretest"
	"Coves/internal/core/adminreports"
	"Coves/internal/core/classification"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Granting an appeal of an automatic nsfw label, and the classifier's
// suppression of a label an instance admin retracted at the scored CID, over
// the classification worker, the real moderation service (with the
// suppression pre-check registered) and the real admin report repository.

const appealResolutionAdmin = "did:plc:appealresolutionadmin"

// appealResolutionHarness is one gallery post, did:plc:<label>/3l<label> at
// CID bafypostv23l<label>, labelled through a moderation service that has
// the retracted-label suppression registered.
type appealResolutionHarness struct {
	f       *classificationFixture
	pds     *classificationImagePDS
	service moderation.Service
	option  classification.WorkerOption
	appeals adminreports.Service
	postURI string
	cidA    string
	// runs counts classification runs; each run is under a new evaluation
	// (policy version v<runs>) and due a minute after the last.
	runs int
}

func newAppealResolutionHarness(t *testing.T, label string) *appealResolutionHarness {
	t.Helper()
	f := newClassificationFixture(t, cloudflaretest.Canned(autoLabelAnswer(0.7, 0.02), 101))
	pds := &classificationImagePDS{}
	postURI := f.seedGalleryPost(t, pds, label, 1, 561)
	service := f.autoLabelModerationServiceWith(t, moderation.RetractedLabelSuppression(classificationInstanceDID))
	option, _ := f.autoLabelOptionOn(f.repo, service)
	gates, err := notifications.NewModerationOutcomeGates(classificationInstanceDID, notifications.TrustNoBridgeHosts{})
	require.NoError(t, err)
	repo := NewAdminReportRepository(f.db, gates)
	reader, ok := repo.(adminreports.AppealSubjectReader)
	require.True(t, ok, "the admin report repository is the appeal subject reader")
	return &appealResolutionHarness{
		f: f, pds: pds, service: service, option: option,
		appeals: adminreports.NewService(repo, adminreports.WithAppealSubjectReader(reader)),
		postURI: postURI, cidA: "bafypostv23l" + label,
	}
}

// classify scores subjectURI at its indexed CID above the threshold under a
// new evaluation, storing a new classification result.
func (h *appealResolutionHarness) classify(t *testing.T, subjectURI string) {
	t.Helper()
	run := h.startClassify(t, subjectURI)
	require.NoError(t, <-run.done)
	h.requireClassified(t, run)
}

// classifyRun is a re-score running on its own goroutine; done yields the
// worker run's error.
type classifyRun struct {
	subjectURI, cid, policyVersion string
	done                           <-chan error
}

// startClassify enqueues the re-score classify makes and runs the worker on
// its own goroutine, bounded by a timeout.
func (h *appealResolutionHarness) startClassify(t *testing.T, subjectURI string) classifyRun {
	t.Helper()
	h.runs++
	evaluation := classification.Evaluation{
		PolicyVersion: fmt.Sprintf("v%d", h.runs), TextModelID: "@cf/cloudflare/clef-flash", ImageModelID: "@cf/cloudflare/clef",
	}
	var cid, authorDID, communityDID string
	require.NoError(t, h.f.db.QueryRowContext(t.Context(),
		`SELECT cid, author_did, community_did FROM posts WHERE uri = $1`, subjectURI).Scan(&cid, &authorDID, &communityDID))
	due := classificationT0.Add(time.Duration(h.runs) * time.Minute)
	h.f.enqueueJobUnder(t, evaluation, classification.SubjectKindPost, subjectURI, cid, authorDID, communityDID, due)
	worker := h.f.imageWorker(t, h.pds, func(cfg *classification.WorkerConfig) {
		cfg.AutoLabelEnabled = true
		cfg.Evaluation = evaluation
	}, h.option)
	h.f.clock.Set(due)
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		done <- worker.RunOnce(ctx)
	}()
	return classifyRun{subjectURI: subjectURI, cid: cid, policyVersion: evaluation.PolicyVersion, done: done}
}

// requireClassified checks the run stored its result and its automatic
// label, if any, did not fail.
func (h *appealResolutionHarness) requireClassified(t *testing.T, run classifyRun) {
	t.Helper()
	require.Equal(t, 1, h.f.count(t, `
		SELECT count(*) FROM classification_results WHERE subject_uri = $1 AND subject_cid = $2 AND policy_version = $3
	`, run.subjectURI, run.cid, run.policyVersion), "fixture: the re-score at %s is stored", run.cid)
	assert.Zero(t, h.f.logs.countCode("auto_label_failed"))
}

// labelAutomatically scores the post at CID A and returns its automatic
// label action.
func (h *appealResolutionHarness) labelAutomatically(t *testing.T) string {
	t.Helper()
	h.classify(t, h.postURI)
	h.f.requireAutoLabelled(t, h.postURI, h.cidA)
	return h.f.autoLabelActions(t, h.postURI)[0].ID
}

// edit stores an edit of subjectURI to cid, acceptance pinned to it.
func (h *appealResolutionHarness) edit(t *testing.T, subjectURI, cid string) {
	t.Helper()
	editIndexedPost(t, h.f.db, subjectURI, cid)
}

// editIndexedPost stores an edit of the post subjectURI to cid, acceptance
// pinned to it.
func editIndexedPost(t *testing.T, db *sql.DB, subjectURI, cid string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE posts SET cid = $2 WHERE uri = $1`, subjectURI, cid)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`UPDATE community_post_admissions SET accepted_cid = $2, evaluated_cid = $2 WHERE post_uri = $1`, subjectURI, cid)
	require.NoError(t, err)
}

// version is the subject's moderation version token.
func (h *appealResolutionHarness) version(t *testing.T, subjectURI string) string {
	t.Helper()
	return moderationSubjectVersion(t, h.f.db, subjectURI)
}

// moderationSubjectVersion is subjectURI's moderation version token.
func moderationSubjectVersion(t *testing.T, db *sql.DB, subjectURI string) string {
	t.Helper()
	var version int64
	err := db.QueryRowContext(t.Context(), `SELECT version FROM moderation_subjects WHERE subject_uri = $1`, subjectURI).Scan(&version)
	if err == sql.ErrNoRows {
		return "v0"
	}
	require.NoError(t, err)
	return fmt.Sprintf("v%d", version)
}

// appeal is the post author's appeal of the active label at cid.
func (h *appealResolutionHarness) appeal(t *testing.T, cid string) *adminreports.Report {
	t.Helper()
	return h.appealOf(t, h.postURI, cid)
}

// appealOf is the author of subjectURI's appeal of its active label at cid.
func (h *appealResolutionHarness) appealOf(t *testing.T, subjectURI, cid string) *adminreports.Report {
	t.Helper()
	var authorDID string
	require.NoError(t, h.f.db.QueryRowContext(t.Context(), `SELECT author_did FROM posts WHERE uri = $1`, subjectURI).Scan(&authorDID))
	report, err := h.appeals.SubmitAppeal(t.Context(), adminreports.AppealRequest{
		ReporterDID: authorDID, SubjectURI: subjectURI, SubjectCID: cid, Reason: "the image is a painting",
	})
	require.NoError(t, err)
	require.NotNil(t, report)
	return report
}

// retractRequest is the admin's retraction of labelActionID reviewed at cid.
func (h *appealResolutionHarness) retractRequest(t *testing.T, subjectURI, cid, labelActionID string) moderation.RetractContentLabelRequest {
	t.Helper()
	subject := moderation.StrongRef{URI: subjectURI, CID: cid}
	return moderation.RetractContentLabelRequest{
		ActionID: labelActionID, ReviewedSubject: &subject, ExpectedVersion: h.version(t, subjectURI),
		IdempotencyKey: "retract-" + cid + "-" + h.version(t, subjectURI),
	}
}

// retract is the admin's retraction of labelActionID at cid; it returns the
// retract action.
func (h *appealResolutionHarness) retract(t *testing.T, subjectURI, cid, labelActionID string) string {
	t.Helper()
	result, err := h.service.RetractContentLabel(t.Context(), appealResolutionAdmin, h.retractRequest(t, subjectURI, cid, labelActionID))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, moderation.OutcomeApplied, result.Outcome, "fixture: the admin retracts the label")
	return result.Action.ID
}

func (h *appealResolutionHarness) activeNSFWDecisions(t *testing.T, subjectURI string) int {
	t.Helper()
	return h.f.count(t, `
		SELECT count(*) FROM moderation_decisions
		WHERE subject_uri = $1 AND authority_did = $2 AND kind = 'label' AND value = 'nsfw' AND active
	`, subjectURI, classificationInstanceDID)
}

// requireLabelledAt checks the subject's newest label action is an automatic
// one at cid from its result at cid, active, with labelActionsBefore actions
// before it.
func (h *appealResolutionHarness) requireLabelledAt(t *testing.T, subjectURI, cid string, labelActionsBefore int) {
	t.Helper()
	actions := h.f.autoLabelActions(t, subjectURI)
	require.Len(t, actions, labelActionsBefore+1, "one new automatic label action")
	newest := actions[len(actions)-1]
	assert.Equal(t, cid, newest.ObservedCID)
	assert.Equal(t, classificationInstanceDID, newest.ActorDID)
	assert.True(t, newest.ResultID.Valid, "the new label is automatic")
	assert.Equal(t, 1, h.f.count(t, `
		SELECT count(*) FROM moderation_decisions
		WHERE subject_uri = $1 AND kind = 'label' AND value = 'nsfw' AND active AND active_action_id = $2
	`, subjectURI, newest.ID), "the new label is active")
}

// appealRow is an appeal's resolution columns.
type appealRow struct {
	Status            string
	Outcome           sql.NullString
	ResolvedBy        sql.NullString
	ResolvedAt        sql.NullTime
	GrantedByActionID sql.NullString
}

func (h *appealResolutionHarness) appealRow(t *testing.T, id int64) appealRow {
	t.Helper()
	var row appealRow
	require.NoError(t, h.f.db.QueryRowContext(t.Context(), `
		SELECT status, appeal_outcome, resolved_by, resolved_at, granted_by_action_id FROM admin_reports WHERE id = $1
	`, id).Scan(&row.Status, &row.Outcome, &row.ResolvedBy, &row.ResolvedAt, &row.GrantedByActionID))
	return row
}

// failOn installs a trigger raising on table rows matching when, dropped
// when the test ends.
func (h *appealResolutionHarness) failOn(t *testing.T, timing, table, when string) {
	t.Helper()
	forceFailureOn(t, h.f.db, timing, table, when)
}

// forceFailureOn installs a trigger raising on table rows matching when,
// dropped when the test ends.
func forceFailureOn(t *testing.T, db *sql.DB, timing, table, when string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
		CREATE FUNCTION appeal_resolution_forced_failure() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'appeal resolution forced failure'; END $$`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), fmt.Sprintf(`
		CREATE TRIGGER appeal_resolution_forced_failure %s ON %s FOR EACH ROW WHEN (%s)
		EXECUTE FUNCTION appeal_resolution_forced_failure()`, timing, table, when))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := db.Exec(fmt.Sprintf(`DROP TRIGGER IF EXISTS appeal_resolution_forced_failure ON %s`, table))
		assert.NoError(t, err)
		_, err = db.Exec(`DROP FUNCTION IF EXISTS appeal_resolution_forced_failure()`)
		assert.NoError(t, err)
	})
}

// TestAppealGrantedByRetractingTheAutomaticLabel: an admin's retraction of
// an appealed automatic label publishes the negation and resolves the appeal
// granted by that admin, naming the retraction that granted it (I2).
func TestAppealGrantedByRetractingTheAutomaticLabel(t *testing.T) {
	h := newAppealResolutionHarness(t, "apgrant")
	labelActionID := h.labelAutomatically(t)
	appeal := h.appeal(t, h.cidA)

	retractActionID := h.retract(t, h.postURI, h.cidA, labelActionID)

	assert.Zero(t, h.activeNSFWDecisions(t, h.postURI), "the nsfw label is no longer active")
	assert.Equal(t, 1, h.f.count(t, `SELECT count(*) FROM labels WHERE uri = $1 AND val = 'nsfw' AND neg AND action_id = $2`,
		h.postURI, retractActionID), "the negation is published")
	row := h.appealRow(t, appeal.ID)
	assert.True(t, row.ResolvedAt.Valid, "the appeal has a resolution time")
	row.ResolvedAt = sql.NullTime{}
	assert.Equal(t, appealRow{
		Status:            "resolved",
		Outcome:           sql.NullString{String: "granted", Valid: true},
		ResolvedBy:        sql.NullString{String: appealResolutionAdmin, Valid: true},
		GrantedByActionID: sql.NullString{String: retractActionID, Valid: true},
	}, row)
}

// TestAppealGrantLeavesOtherLabelsAppealsOpen: retracting one automatic
// label resolves only that label's appeals; an open appeal of another post's
// automatic label stays open, with no outcome and no granting action.
func TestAppealGrantLeavesOtherLabelsAppealsOpen(t *testing.T) {
	h := newAppealResolutionHarness(t, "apgrantone")
	labelActionID := h.labelAutomatically(t)
	appeal := h.appeal(t, h.cidA)
	otherURI := h.f.seedGalleryPost(t, h.pds, "apgrantother", 1, 581)
	otherCID := "bafypostv23lapgrantother"
	h.classify(t, otherURI)
	h.f.requireAutoLabelled(t, otherURI, otherCID)
	otherAppeal := h.appealOf(t, otherURI, otherCID)

	retractActionID := h.retract(t, h.postURI, h.cidA, labelActionID)

	row := h.appealRow(t, appeal.ID)
	assert.Equal(t, "resolved", row.Status, "the retracted label's appeal is resolved")
	assert.Equal(t, sql.NullString{String: retractActionID, Valid: true}, row.GrantedByActionID)
	assert.Equal(t, appealRow{Status: "open"}, h.appealRow(t, otherAppeal.ID),
		"the other label's appeal stays open, with no outcome and no granting action")
	assert.Equal(t, 1, h.activeNSFWDecisions(t, otherURI), "the other label stays active")
}

// TestAppealRetractionAfterDenialKeepsTheDenial: an admin denies an appeal,
// then an admin retracts the same label. The retraction does not rewrite the
// denied appeal as granted: it keeps its denial, the denying admin and no
// granting action.
func TestAppealRetractionAfterDenialKeepsTheDenial(t *testing.T) {
	const denyingAdmin = "did:plc:appealdenyingadmin"
	h := newAppealResolutionHarness(t, "apdenythenretract")
	labelActionID := h.labelAutomatically(t)
	appeal := h.appeal(t, h.cidA)
	gates, err := notifications.NewModerationOutcomeGates(classificationInstanceDID, notifications.TrustNoBridgeHosts{})
	require.NoError(t, err)
	queueRepo, ok := NewAdminReportRepository(h.f.db, gates).(adminreports.AppealQueueRepository)
	require.True(t, ok, "the admin report repository is the appeal queue repository")
	_, err = adminreports.NewAppealQueueService(queueRepo).DenyAppeal(t.Context(), adminreports.DenyAppealRequest{
		AppealID: appeal.ID, AdminDID: denyingAdmin, IdempotencyKey: "deny-then-retract",
	})
	require.NoError(t, err, "fixture: the admin denies the appeal")

	h.retract(t, h.postURI, h.cidA, labelActionID)

	assert.Zero(t, h.activeNSFWDecisions(t, h.postURI), "the retraction applies")
	row := h.appealRow(t, appeal.ID)
	assert.True(t, row.ResolvedAt.Valid, "the appeal keeps its resolution time")
	row.ResolvedAt = sql.NullTime{}
	assert.Equal(t, appealRow{
		Status:     "resolved",
		Outcome:    sql.NullString{String: "denied", Valid: true},
		ResolvedBy: sql.NullString{String: denyingAdmin, Valid: true},
	}, row, "the denial stands: denied, by the denying admin, no granting action")
}

// TestAppealGrantRollsBackWithTheRetraction: the retraction and the appeal's
// grant commit together. A failure publishing the negation, or resolving the
// appeal, fails the call and leaves the label active, the appeal open and no
// retraction or negation (I2). The negation row bites a grant committed
// outside the retraction's transaction; the appeal row bites a retraction
// that does not resolve the appeal in its transaction.
func TestAppealGrantRollsBackWithTheRetraction(t *testing.T) {
	for _, row := range []struct {
		name, timing, table, when string
	}{
		{name: "negation insert fails", timing: "BEFORE INSERT", table: "labels", when: "NEW.neg"},
		{name: "appeal update fails", timing: "BEFORE UPDATE", table: "admin_reports", when: "NEW.reason = 'appeal'"},
	} {
		t.Run(row.name, func(t *testing.T) {
			h := newAppealResolutionHarness(t, "aprollback")
			labelActionID := h.labelAutomatically(t)
			appeal := h.appeal(t, h.cidA)
			h.failOn(t, row.timing, row.table, row.when)

			_, err := h.service.RetractContentLabel(t.Context(), appealResolutionAdmin, h.retractRequest(t, h.postURI, h.cidA, labelActionID))

			require.Error(t, err, "the forced failure fails the retraction")
			assert.Equal(t, appealRow{Status: "open"}, h.appealRow(t, appeal.ID), "the appeal stays open")
			assert.Equal(t, 1, h.activeNSFWDecisions(t, h.postURI), "the label stays active")
			assert.Zero(t, h.f.count(t, `SELECT count(*) FROM moderation_actions WHERE subject_uri = $1 AND action = 'retract-label'`,
				h.postURI), "no retract action")
			assert.Zero(t, h.f.count(t, `SELECT count(*) FROM labels WHERE uri = $1 AND neg`, h.postURI), "no negation")
		})
	}
}

// insertCommunityRetraction writes a community-scope nsfw label of the post
// and its retraction at cid, both on the instance's own authority DID, so
// they differ from an instance retraction only in scope.
func (h *appealResolutionHarness) insertCommunityRetraction(t *testing.T, cid string) {
	t.Helper()
	labelID, retractID := "3lapcommunitylabel", "3lapcommunityretract"
	for _, action := range []struct{ id, kind, reverses string }{
		{id: labelID, kind: "label"},
		{id: retractID, kind: "retract-label", reverses: labelID},
	} {
		_, err := h.f.db.ExecContext(t.Context(), `
			INSERT INTO moderation_actions
				(id, actor_did, authority_did, scope_kind, scope_community_did, subject_uri, subject_collection,
				 subject_community_did, observed_cid, action, label_value, reverses_action_id, origin, created_at)
			VALUES ($1, 'did:plc:apcommunitymoderator', $2, 'community', $3, $4, $5, $3, $6, $7, 'nsfw', NULLIF($8, ''), 'local', NOW())
		`, action.id, classificationInstanceDID, h.f.community, h.postURI, moderation.PostV2Collection, cid, action.kind, action.reverses)
		require.NoError(t, err)
	}
}

// TestAutoLabelSuppressedAtACIDAnInstanceAdminRetracted: the classifier does
// not re-label a post at a CID where an instance admin retracted its nsfw
// label, whether granting an appeal or not, and labels it again once an edit
// is scored; a community-scope retraction, or a retraction of another post
// at the same CID, suppresses nothing (I3, SP2). The community-scope and
// other-post rows pass on the base: they bite an over-broad suppression.
func TestAutoLabelSuppressedAtACIDAnInstanceAdminRetracted(t *testing.T) {
	const editedCID = "bafyapsuppressedit"
	for _, row := range []struct {
		name string
		// arrange brings the harness to the re-score and returns the post it
		// re-scores at its indexed CID.
		arrange      func(t *testing.T, h *appealResolutionHarness) string
		wantLabelled bool
		// thenEditLabels: an edit to editedCID scored above the threshold
		// labels the post again.
		thenEditLabels bool
	}{
		{
			name: "granted appeal at CID A",
			arrange: func(t *testing.T, h *appealResolutionHarness) string {
				labelActionID := h.labelAutomatically(t)
				h.appeal(t, h.cidA)
				h.retract(t, h.postURI, h.cidA, labelActionID)
				return h.postURI
			},
			thenEditLabels: true,
		},
		{
			name: "manual retraction at CID A, no appeal",
			arrange: func(t *testing.T, h *appealResolutionHarness) string {
				h.retract(t, h.postURI, h.cidA, h.labelAutomatically(t))
				return h.postURI
			},
			thenEditLabels: true,
		},
		{
			name: "community-scope retraction at CID A",
			arrange: func(t *testing.T, h *appealResolutionHarness) string {
				h.insertCommunityRetraction(t, h.cidA)
				return h.postURI
			},
			wantLabelled: true,
		},
		{
			name: "labelled at A, edited to B, retracted at B",
			arrange: func(t *testing.T, h *appealResolutionHarness) string {
				labelActionID := h.labelAutomatically(t)
				h.edit(t, h.postURI, editedCID)
				h.retract(t, h.postURI, editedCID, labelActionID)
				return h.postURI
			},
		},
		{
			name: "another post at the retracted CID",
			arrange: func(t *testing.T, h *appealResolutionHarness) string {
				h.retract(t, h.postURI, h.cidA, h.labelAutomatically(t))
				other := h.f.seedGalleryPost(t, h.pds, "apsuppressother", 1, 571)
				h.edit(t, other, h.cidA)
				return other
			},
			wantLabelled: true,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			h := newAppealResolutionHarness(t, "apsuppress")
			subjectURI := row.arrange(t, h)
			var scoredCID string
			require.NoError(t, h.f.db.QueryRowContext(t.Context(), `SELECT cid FROM posts WHERE uri = $1`, subjectURI).Scan(&scoredCID))
			before := len(h.f.autoLabelActions(t, subjectURI))

			h.classify(t, subjectURI)

			if row.wantLabelled {
				h.requireLabelledAt(t, subjectURI, scoredCID, before)
			} else {
				assert.Len(t, h.f.autoLabelActions(t, subjectURI), before, "no new label action at the retracted CID")
				assert.Zero(t, h.activeNSFWDecisions(t, subjectURI), "the retraction stands")
			}
			if !row.thenEditLabels {
				return
			}
			before = len(h.f.autoLabelActions(t, subjectURI))
			h.edit(t, subjectURI, editedCID)
			h.classify(t, subjectURI)
			h.requireLabelledAt(t, subjectURI, editedCID, before)
		})
	}

	// GUARD (passes on the base): suppression never applies to an admin's
	// own label; after a manual retraction at CID A an admin can label CID A
	// by hand.
	t.Run("admin labelContent at a retracted CID", func(t *testing.T) {
		h := newAppealResolutionHarness(t, "apsuppressmanual")
		h.retract(t, h.postURI, h.cidA, h.labelAutomatically(t))

		result, err := h.service.LabelContent(t.Context(), appealResolutionAdmin, moderation.LabelContentRequest{
			Subject: moderation.StrongRef{URI: h.postURI, CID: h.cidA}, LabelValue: moderation.LabelNSFW,
			ExpectedVersion: h.version(t, h.postURI), IdempotencyKey: "relabel-by-hand",
		})

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, moderation.OutcomeApplied, result.Outcome)
		assert.Equal(t, 1, h.activeNSFWDecisions(t, h.postURI), "the admin's label is active")
	})
}

// holdIdempotencySave parks actorDID's next moderation transaction at its
// idempotency-record insert, the last statement before commit: the subject
// row lock is held and every other write (the retract action, the label
// decision, the negation, or the unchanged result) is made but uncommitted.
// A test-installed trigger blocks that insert on an advisory lock the
// returned connection holds; release unlocks it. The connection stays usable
// for observation while the parked transactions hold the rest of the pool.
func (h *appealResolutionHarness) holdIdempotencySave(t *testing.T, actorDID string) (*sql.Conn, func()) {
	t.Helper()
	_, err := h.f.db.ExecContext(t.Context(), `
		CREATE FUNCTION appeal_race_hold_idempotency_save() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(hashtextextended('appeal-race-hold', 0));
			RETURN NEW;
		END $$`)
	require.NoError(t, err)
	_, err = h.f.db.ExecContext(t.Context(), fmt.Sprintf(`
		CREATE TRIGGER appeal_race_hold_idempotency_save BEFORE INSERT ON moderation_idempotency_keys
		FOR EACH ROW WHEN (NEW.actor_did = '%s') EXECUTE FUNCTION appeal_race_hold_idempotency_save()`, actorDID))
	require.NoError(t, err)
	connection, err := h.f.db.Conn(t.Context())
	require.NoError(t, err)
	_, err = connection.ExecContext(t.Context(), `SELECT pg_advisory_lock(hashtextextended('appeal-race-hold', 0))`)
	require.NoError(t, err)
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		var unlocked bool
		assert.NoError(t, connection.QueryRowContext(context.Background(),
			`SELECT pg_advisory_unlock(hashtextextended('appeal-race-hold', 0))`).Scan(&unlocked))
		assert.True(t, unlocked)
		assert.NoError(t, connection.Close())
	}
	t.Cleanup(release)
	return connection, release
}

// waitForParkedAndWaiting waits until one transaction is parked at the
// held idempotency insert and subjectWaiters others wait in LockSubject on
// the subject row the parked one holds: at its INSERT ... ON CONFLICT DO
// NOTHING when the parked transaction updated the row's version, otherwise
// at its SELECT ... FOR UPDATE.
func waitForParkedAndWaiting(t *testing.T, observer *sql.Conn, subjectWaiters int) {
	t.Helper()
	testkit.WaitFor(t, 10*time.Second, func() (bool, error) {
		var parked, waiting int
		err := observer.QueryRowContext(t.Context(), `
			SELECT count(*) FILTER (WHERE wait_event = 'advisory' AND query LIKE '%INSERT INTO moderation_idempotency_keys%'),
			       count(*) FILTER (WHERE wait_event <> 'advisory' AND query LIKE '%moderation_subjects%')
			FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid() AND wait_event_type = 'Lock'
		`).Scan(&parked, &waiting)
		return parked == 1 && waiting == subjectWaiters, err
	}, testkit.WithDescription("one transaction parked before commit and %d waiting on the subject lock", subjectWaiters))
}

// grantOutcome is a grant's result from its own goroutine.
type grantOutcome struct {
	result *moderation.MutationResult
	err    error
}

// TestAppealGrantRacesAReScoreOfTheAppealedCID: an admin's grant of an
// appeal (retracting the automatic label) and a re-score of the same CID
// above the threshold under a new classification result run concurrently.
// Whichever commits first, the label ends inactive and the new result takes
// no label action (I4, R4).
//
// Each order is forced, not left to chance: the first call is parked at its
// idempotency insert (holdIdempotencySave), holding the subject lock with its
// writes uncommitted; the second is started only then and confirmed waiting
// on the subject lock before the first is released.
//
// grant-first bites the absent suppression and a suppression read before
// LockSubject: the re-score starts while the retraction is uncommitted, so
// any read it makes before blocking on the subject lock sees no retraction;
// only a read after the lock (after the grant commits) sees it. Without the
// read, the re-score finds the label inactive and labels it under the new
// result. classification-first passes on the base: the label is still active
// when the re-score runs (unchanged), then the grant retracts it.
func TestAppealGrantRacesAReScoreOfTheAppealedCID(t *testing.T) {
	const iterations = 3
	for _, order := range []struct {
		name string
		// grantFirst: the grant takes the subject lock first.
		grantFirst bool
	}{
		{name: "grant-first", grantFirst: true},
		{name: "classification-first"},
	} {
		t.Run(order.name, func(t *testing.T) {
			for iteration := range iterations {
				t.Run(fmt.Sprintf("iteration %d", iteration), func(t *testing.T) {
					label := fmt.Sprintf("aprace%c%d", order.name[0], iteration)
					h := newAppealResolutionHarness(t, label)
					labelActionID := h.labelAutomatically(t)
					h.appeal(t, h.cidA)
					request := h.retractRequest(t, h.postURI, h.cidA, labelActionID)
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					grant := func() <-chan grantOutcome {
						done := make(chan grantOutcome, 1)
						go func() {
							result, err := h.service.RetractContentLabel(ctx, appealResolutionAdmin, request)
							done <- grantOutcome{result: result, err: err}
						}()
						return done
					}

					var granted <-chan grantOutcome
					var run classifyRun
					if order.grantFirst {
						observer, release := h.holdIdempotencySave(t, appealResolutionAdmin)
						granted = grant()
						waitForParkedAndWaiting(t, observer, 0)
						run = h.startClassify(t, h.postURI)
						waitForParkedAndWaiting(t, observer, 1)
						release()
					} else {
						observer, release := h.holdIdempotencySave(t, classificationInstanceDID)
						run = h.startClassify(t, h.postURI)
						waitForParkedAndWaiting(t, observer, 0)
						granted = grant()
						waitForParkedAndWaiting(t, observer, 1)
						release()
					}

					outcome := <-granted
					require.NoError(t, outcome.err, "the grant commits")
					require.NotNil(t, outcome.result)
					require.Equal(t, moderation.OutcomeApplied, outcome.result.Outcome, "the grant retracts the label")
					require.NoError(t, <-run.done, "the re-score commits")
					h.requireClassified(t, run)

					assert.Zero(t, h.activeNSFWDecisions(t, h.postURI), "the nsfw label is not active")
					assert.Zero(t, h.f.count(t, `
						SELECT count(*) FROM moderation_actions
						WHERE subject_uri = $1 AND classification_result_id IN
							(SELECT id FROM classification_results WHERE subject_uri = $1 AND policy_version = $2)
					`, h.postURI, run.policyVersion), "the new classification result takes no moderation action")
				})
			}
		})
	}
}
