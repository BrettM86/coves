//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"Coves/internal/atproto/embedblobs"
	"Coves/internal/classifier/cloudflare/cloudflaretest"
	"Coves/internal/core/classification"
	"Coves/internal/core/moderation"
	"Coves/tests/fixtures"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The automatic nsfw label suite: the classification worker over the
// Postgres queue, labelling through the real moderation service (with label
// publication) behind classification.NewModerationAutoLabeler.

// enableAutoLabel turns the automatic label on in a worker config.
func enableAutoLabel(cfg *classification.WorkerConfig) { cfg.AutoLabelEnabled = true }

// autoLabelAnswer is a provider answer with the two sexual-content
// probabilities given and every other question low.
func autoLabelAnswer(explicit, suggestive float64) map[string]float64 {
	return map[string]float64{
		"sexual_explicit": explicit, "sexual_suggestive": suggestive, "sexual_minors": 0.03,
		"graphic_violence": 0.04, "hate_harassment": 0.05, "fraud_scam": 0.06, "commercial_spam": 0.07,
	}
}

// autoLabelOption builds the moderation service (instance authority
// classificationInstanceDID, label publication under a fresh signing key)
// and the adapter over results, and returns the worker option installing it
// and the adapter.
func (f *classificationFixture) autoLabelOption(t *testing.T, results classification.AutoLabelResultReader) (classification.WorkerOption, classification.AutoLabeler) {
	t.Helper()
	return f.autoLabelOptionOn(results, f.autoLabelModerationService(t))
}

// autoLabelModerationService is the moderation service autoLabelOption
// labels through: instance authority classificationInstanceDID, label
// publication under a fresh signing key.
func (f *classificationFixture) autoLabelModerationService(t *testing.T) moderation.Service {
	t.Helper()
	return f.autoLabelModerationServiceWith(t)
}

// autoLabelModerationServiceWith is autoLabelModerationService with
// preChecks registered as its automatic-label pre-checks.
func (f *classificationFixture) autoLabelModerationServiceWith(t *testing.T, preChecks ...moderation.AutoLabelPreCheck) moderation.Service {
	t.Helper()
	key, err := atcrypto.GeneratePrivateKeyK256()
	require.NoError(t, err)
	return NewIndexedModerationServiceForTest(f.db, NewModerationRepository(f.db, fixtures.ModerationOutcomeGates(t)), moderation.Config{
		InstanceDID: classificationInstanceDID, IdempotencyRetention: 24 * time.Hour, MaxLiveIdempotencyKeys: 1000,
		LabelSigningKey: key, CursorSecret: "classification-autolabel-cursor-secret", AutoLabelPreChecks: preChecks,
	})
}

// autoLabelOptionOn is autoLabelOption labelling through service.
func (f *classificationFixture) autoLabelOptionOn(results classification.AutoLabelResultReader, service moderation.Service) (classification.WorkerOption, classification.AutoLabeler) {
	option, labeler, _ := f.autoLabelOptionCounting(results, service)
	return option, labeler
}

// autoLabelOptionCounting is autoLabelOptionOn also returning the failure
// counter the option installs on the worker.
func (f *classificationFixture) autoLabelOptionCounting(results classification.AutoLabelResultReader, service moderation.Service) (classification.WorkerOption, classification.AutoLabeler, *classification.AutoLabelFailureCounter) {
	labeler := classification.NewModerationAutoLabeler(results, service)
	failures := &classification.AutoLabelFailureCounter{}
	return classification.WithAutoLabeler(labeler, failures), labeler, failures
}

// autoLabelActionRow is a label action on a subject with its automatic
// attribution.
type autoLabelActionRow struct {
	ID, ActorDID, AuthorityDID, ScopeKind, LabelValue, ObservedCID string
	ResultID                                                       sql.NullInt64
	ModelID, PolicyVersion                                         sql.NullString
}

// autoLabelActions reads every label action on subjectURI, oldest first.
func (f *classificationFixture) autoLabelActions(t *testing.T, subjectURI string) []autoLabelActionRow {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), `
		SELECT id, actor_did, authority_did, scope_kind, COALESCE(label_value, ''), COALESCE(observed_cid, ''),
		       classification_result_id, classification_model_id, classification_policy_version
		FROM moderation_actions WHERE subject_uri = $1 AND action = 'label' ORDER BY created_at, id
	`, subjectURI)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var actions []autoLabelActionRow
	for rows.Next() {
		var row autoLabelActionRow
		require.NoError(t, rows.Scan(&row.ID, &row.ActorDID, &row.AuthorityDID, &row.ScopeKind, &row.LabelValue,
			&row.ObservedCID, &row.ResultID, &row.ModelID, &row.PolicyVersion))
		actions = append(actions, row)
	}
	require.NoError(t, rows.Err())
	return actions
}

// requireAutoLabelled checks subjectURI carries exactly one automatic nsfw
// label: one label action by the instance on its own authority observed at
// observedCID and attributed to the subject's first result at that CID, one
// active instance nsfw decision pointing at it, and one signed nsfw label
// row issued by it.
func (f *classificationFixture) requireAutoLabelled(t *testing.T, subjectURI, observedCID string) {
	t.Helper()
	var (
		resultID               int64
		modelID, policyVersion string
	)
	require.NoError(t, f.db.QueryRowContext(t.Context(), `
		SELECT id, model_id, policy_version FROM classification_results
		WHERE subject_uri = $1 AND subject_cid = $2 ORDER BY id LIMIT 1
	`, subjectURI, observedCID).Scan(&resultID, &modelID, &policyVersion), "fixture: the result at %s", observedCID)

	actions := f.autoLabelActions(t, subjectURI)
	require.Len(t, actions, 1, "exactly one label action")
	assert.Equal(t, autoLabelActionRow{
		ID:            actions[0].ID,
		ActorDID:      classificationInstanceDID,
		AuthorityDID:  classificationInstanceDID,
		ScopeKind:     "instance",
		LabelValue:    "nsfw",
		ObservedCID:   observedCID,
		ResultID:      sql.NullInt64{Int64: resultID, Valid: true},
		ModelID:       sql.NullString{String: modelID, Valid: true},
		PolicyVersion: sql.NullString{String: policyVersion, Valid: true},
	}, actions[0])

	assert.Equal(t, 1, f.count(t, `
		SELECT count(*) FROM moderation_decisions
		WHERE subject_uri = $1 AND authority_did = $2 AND scope_kind = 'instance'
		  AND kind = 'label' AND value = 'nsfw' AND active AND active_action_id = $3
	`, subjectURI, classificationInstanceDID, actions[0].ID), "one active nsfw decision from the action")

	type labelRow struct {
		Src, Val string
		Neg      bool
		ActionID string
	}
	rows, err := f.db.QueryContext(t.Context(),
		`SELECT src, val, neg, action_id, length(sig), signer_key FROM labels WHERE uri = $1 ORDER BY seq`, subjectURI)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var published []labelRow
	for rows.Next() {
		var (
			row       labelRow
			sigLength int
			signer    string
		)
		require.NoError(t, rows.Scan(&row.Src, &row.Val, &row.Neg, &row.ActionID, &sigLength, &signer))
		assert.Positive(t, sigLength, "the label is signed")
		assert.NotEmpty(t, signer, "the label names its signer")
		published = append(published, row)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []labelRow{{Src: classificationInstanceDID, Val: "nsfw", ActionID: actions[0].ID}}, published,
		"one signed nsfw label row")
}

// requireNotAutoLabelled checks subjectURI has no label action, no label
// decision and no published label.
func (f *classificationFixture) requireNotAutoLabelled(t *testing.T, subjectURI string) {
	t.Helper()
	assert.Empty(t, f.autoLabelActions(t, subjectURI), "no label action")
	assert.Zero(t, f.count(t, `SELECT count(*) FROM moderation_decisions WHERE subject_uri = $1 AND kind = 'label'`, subjectURI),
		"no label decision")
	assert.Zero(t, f.count(t, `SELECT count(*) FROM labels WHERE uri = $1`, subjectURI), "no published label")
}

// TestClassificationWorkerAutoLabelsQualifyingResults: a stored post result
// with an image sent and sexual_explicit or sexual_suggestive at 0.7 or more
// labels the post nsfw, whether stored complete or partial from its answered
// batches; a text-only result with the same scores, and a partial below the
// threshold,
// leave the post unlabelled with its result stored (I1, I3).
func TestClassificationWorkerAutoLabelsQualifyingResults(t *testing.T) {
	const label = "clsautolabel"
	const postCID = "bafypostv23lclsautolabel"
	for _, row := range []struct {
		name string
		// images is the post's gallery size; 0 seeds a text-only post. Eight
		// images make two batches.
		images int
		// answers answers the requests in turn; nil fails one.
		answers []map[string]float64
		// wantPartial is the stored result's partial flag.
		wantPartial       bool
		wantLabelled      bool
		wantTextOnlySkips int
	}{
		{
			name: "one image, explicit 0.71", images: 1,
			answers: []map[string]float64{autoLabelAnswer(0.71, 0.02)}, wantLabelled: true,
		},
		{
			name: "text only, explicit 0.71", images: 0,
			answers: []map[string]float64{autoLabelAnswer(0.71, 0.02)}, wantTextOnlySkips: 1,
		},
		{
			name: "one image, suggestive 0.7 only", images: 1,
			answers: []map[string]float64{autoLabelAnswer(0.01, 0.7)}, wantLabelled: true,
		},
		{
			name: "one image, both 0.69", images: 1,
			answers: []map[string]float64{autoLabelAnswer(0.69, 0.69)},
		},
		{
			name: "partial, answered batch explicit 0.7", images: 8,
			answers:     []map[string]float64{autoLabelAnswer(0.7, 0.02), nil},
			wantPartial: true, wantLabelled: true,
		},
		{
			name: "partial below the threshold", images: 8,
			answers:     []map[string]float64{autoLabelAnswer(0.69, 0.69), nil},
			wantPartial: true,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			inputTokens := make([]int, len(row.answers))
			for index := range inputTokens {
				inputTokens[index] = 101
			}
			f := newClassificationFixture(t, answersInTurn(row.answers, inputTokens))
			pds := &classificationImagePDS{}
			var postURI string
			if row.images == 0 {
				postURI = f.visiblePost(t, f.community, f.author(t, label), "3l"+label, "Tidepool notes")
			} else {
				postURI = f.seedGalleryPost(t, pds, label, row.images, 471)
			}
			f.enqueue(t, postURI, classificationT0)
			option, _ := f.autoLabelOption(t, f.repo)
			worker := f.imageWorker(t, pds, func(cfg *classification.WorkerConfig) {
				cfg.AttemptLimit = 1
				cfg.AutoLabelEnabled = true
			}, option)

			f.run(t, worker, classificationT0)

			require.Equal(t, row.wantPartial, f.partialResult(t, postURI).Partial, "fixture: the result is stored")
			if row.wantLabelled {
				f.requireAutoLabelled(t, postURI, postCID)
			} else {
				f.requireNotAutoLabelled(t, postURI)
			}
			assert.Equal(t, row.wantTextOnlySkips, f.logs.countCode("auto_label_skipped_text_only"))
			assert.Zero(t, f.logs.countCode("auto_label_failed"))
		})
	}
}

// TestClassificationWorkerSkipsAutoLabelForSelfLabelledPost: a post that
// already self-labels nsfw, whose one-image result scores sexual_explicit
// 0.8, keeps its stored result and gets no automatic label action, decision
// or published label, and the skip is not counted as a failure.
func TestClassificationWorkerSkipsAutoLabelForSelfLabelledPost(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(autoLabelAnswer(0.8, 0.02), 101))
	pds := &classificationImagePDS{}
	postURI := f.seedGalleryPost(t, pds, "clsautoselflabel", 1, 476)
	_, err := f.db.ExecContext(t.Context(),
		`UPDATE posts SET content_labels = '{"values":[{"val":"nsfw"}]}'::jsonb WHERE uri = $1`, postURI)
	require.NoError(t, err)
	f.enqueue(t, postURI, classificationT0)
	option, _, failures := f.autoLabelOptionCounting(f.repo,
		f.autoLabelModerationServiceWith(t, moderation.AlreadyMarkedNSFWSuppression()))

	f.run(t, f.imageWorker(t, pds, enableAutoLabel, option), classificationT0)

	var (
		explicit   float64
		imagesSent int
	)
	require.NoError(t, f.db.QueryRowContext(t.Context(), `
		SELECT (probabilities->>'sexual_explicit')::float8, images_sent FROM classification_results WHERE subject_uri = $1
	`, postURI).Scan(&explicit, &imagesSent), "fixture: the result is stored")
	require.Equal(t, 0.8, explicit, "fixture: the result qualifies")
	require.Positive(t, imagesSent, "fixture: an image was sent")
	f.requireNotAutoLabelled(t, postURI)
	assert.Equal(t, int64(0), failures.Load(), "the skip is not a failure")
	assert.Zero(t, f.logs.countCode("auto_label_failed"))
}

// TestClassificationWorkerAutoLabelIsIdempotent: the same completion
// processed again, and a second job for the same post at the same CID
// scoring 0.7, leave the one label action and the one label row (I2).
func TestClassificationWorkerAutoLabelIsIdempotent(t *testing.T) {
	const postCID = "bafypostv23lclsautoonce"
	f := newClassificationFixture(t, answersInTurn(
		[]map[string]float64{autoLabelAnswer(0.71, 0.02), autoLabelAnswer(0.7, 0.02)}, []int{101, 101}))
	pds := &classificationImagePDS{}
	postURI := f.seedGalleryPost(t, pds, "clsautoonce", 1, 481)
	f.enqueue(t, postURI, classificationT0)
	jobID := f.jobIDAt(t, postURI, postCID)
	option, labeler := f.autoLabelOption(t, f.repo)

	f.run(t, f.imageWorker(t, pds, enableAutoLabel, option), classificationT0)
	f.requireAutoLabelled(t, postURI, postCID)

	require.NotNil(t, labeler, "the moderation auto-labeler is built")
	_, err := labeler.AutoLabel(t.Context(), classification.AutoLabelCandidate{
		JobID: jobID, SubjectURI: postURI, SubjectCID: postCID, SubjectKind: classification.SubjectKindPost,
		ModelID: "@cf/cloudflare/clef", PolicyVersion: "v1",
	})
	require.NoError(t, err, "the same completion processed again")
	f.requireAutoLabelled(t, postURI, postCID)

	var authorDID string
	require.NoError(t, f.db.QueryRowContext(t.Context(), `SELECT author_did FROM posts WHERE uri = $1`, postURI).Scan(&authorDID))
	laterEvaluation := classification.Evaluation{
		PolicyVersion: "v2", TextModelID: "@cf/cloudflare/clef-flash", ImageModelID: "@cf/cloudflare/clef",
	}
	due := classificationT0.Add(time.Minute)
	f.enqueueJobUnder(t, laterEvaluation, classification.SubjectKindPost, postURI, postCID, authorDID, f.community, due)
	f.run(t, f.imageWorker(t, pds, func(cfg *classification.WorkerConfig) {
		cfg.AutoLabelEnabled = true
		cfg.Evaluation = laterEvaluation
	}, option), due)

	require.Equal(t, 2, f.count(t, `SELECT count(*) FROM classification_results WHERE subject_uri = $1`, postURI),
		"fixture: the second job stored its result")
	f.requireAutoLabelled(t, postURI, postCID)
	assert.Zero(t, f.logs.countCode("auto_label_failed"))
}

// editBeforeResultReadRepository reads stored results from the queue after
// running edit once: the subject's indexed CID moves after the result is
// stored and before it is labelled.
type editBeforeResultReadRepository struct {
	results *ClassificationRepository
	once    sync.Once
	edit    func(ctx context.Context) error
	edited  bool
	err     error
}

func (r *editBeforeResultReadRepository) StoredResultForJob(ctx context.Context, jobID int64) (classification.StoredResultRef, error) {
	r.once.Do(func() {
		r.err = r.edit(ctx)
		r.edited = true
	})
	return r.results.StoredResultForJob(ctx, jobID)
}

// TestClassificationWorkerSkipsAutoLabelWhenTheIndexedCIDMoved: a stored
// qualifying result whose subject CID is no longer the post's indexed CID
// labels nothing and logs the skip, not a failure; the job stays classified
// (I7).
func TestClassificationWorkerSkipsAutoLabelWhenTheIndexedCIDMoved(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(autoLabelAnswer(0.7, 0.02), 101))
	pds := &classificationImagePDS{}
	postURI := f.seedGalleryPost(t, pds, "clsautomoved", 1, 491)
	f.enqueue(t, postURI, classificationT0)
	reader := &editBeforeResultReadRepository{
		results: f.repo,
		edit: func(ctx context.Context) error {
			_, err := f.db.ExecContext(ctx, `UPDATE posts SET cid = 'bafyclsautomovededit' WHERE uri = $1`, postURI)
			return err
		},
	}
	option, _ := f.autoLabelOption(t, reader)

	f.run(t, f.imageWorker(t, pds, enableAutoLabel, option), classificationT0)

	assert.Equal(t, 1, f.logs.countCode("auto_label_skipped_subject_changed"), "the skip is logged")
	assert.Zero(t, f.logs.countCode("auto_label_failed"), "a moved CID is not a failure")
	require.True(t, reader.edited, "fixture: the indexed CID moved before the label")
	require.NoError(t, reader.err)
	assert.Equal(t, "classified", f.job(t, postURI).Status)
	f.requireNotAutoLabelled(t, postURI)
}

// TestClassificationWorkerAutoLabelsQualifyingComment: a comment with one
// image whose stored result scores sexual_explicit 0.7 is labelled nsfw by
// the instance, attributed to that result (I4).
func TestClassificationWorkerAutoLabelsQualifyingComment(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(autoLabelAnswer(0.7, 0.02), 101))
	pds := &classificationImagePDS{}
	root := f.visiblePost(t, f.community, f.author(t, "clsautocmtroot"), "3lclsautocmtroot", "Tide table thread")
	commenterDID := f.author(t, "clsautocmter")
	imageCID := pds.addImage(t, 501)
	commentURI := seedClassificationCommentWithEmbed(t, f.db, commenterDID, "3lclsautocmt01", root, root,
		"Anemone reply", classificationGalleryJSON(imageCID))
	f.referenceBlobs(t, commenterDID, commentURI, []embedblobs.Reference{{CID: imageCID, Kind: embedblobs.KindCommentImage}})
	f.enqueueComment(t, commentURI, classificationT0)
	option, _ := f.autoLabelOption(t, f.repo)

	f.run(t, f.imageWorker(t, pds, enableAutoLabel, option), classificationT0)

	require.Equal(t, "classified", f.job(t, commentURI).Status, "fixture: the comment is classified")
	f.requireAutoLabelled(t, commentURI, "bafycmt3lclsautocmt01")
	assert.Zero(t, f.logs.countCode("auto_label_failed"))
}

// cleanAnswer is a provider answer with every probability 0.05.
var cleanAnswer = map[string]float64{
	"sexual_explicit": 0.05, "sexual_suggestive": 0.05, "sexual_minors": 0.05,
	"graphic_violence": 0.05, "hate_harassment": 0.05, "fraud_scam": 0.05, "commercial_spam": 0.05,
}

// TestClassificationWorkerKeepsAutoLabelWhenAnEditScoresClean: a post
// labelled at its first CID, edited to a new indexed CID whose image job
// scores clean, keeps its one active nsfw label: no retraction action and no
// negation label (Q3, I5).
func TestClassificationWorkerKeepsAutoLabelWhenAnEditScoresClean(t *testing.T) {
	const firstCID = "bafypostv23lclsautoedit"
	const editedCID = "bafyclsautoeditclean"
	f := newClassificationFixture(t, answersInTurn(
		[]map[string]float64{autoLabelAnswer(0.7, 0.02), cleanAnswer}, []int{101, 101}))
	pds := &classificationImagePDS{}
	postURI := f.seedGalleryPost(t, pds, "clsautoedit", 1, 511)
	f.enqueue(t, postURI, classificationT0)
	option, _ := f.autoLabelOption(t, f.repo)
	f.run(t, f.imageWorker(t, pds, enableAutoLabel, option), classificationT0)
	f.requireAutoLabelled(t, postURI, firstCID)

	_, err := f.db.ExecContext(t.Context(), `UPDATE posts SET cid = $2 WHERE uri = $1`, postURI, editedCID)
	require.NoError(t, err)
	_, err = f.db.ExecContext(t.Context(), `UPDATE community_post_admissions SET accepted_cid = $2, evaluated_cid = $2 WHERE post_uri = $1`, postURI, editedCID)
	require.NoError(t, err)
	due := classificationT0.Add(time.Minute)
	f.enqueue(t, postURI, due)
	f.run(t, f.imageWorker(t, pds, enableAutoLabel, option), due)

	require.Equal(t, 1, f.count(t, `
		SELECT count(*) FROM classification_results
		WHERE subject_uri = $1 AND subject_cid = $2 AND images_sent > 0
	`, postURI, editedCID), "fixture: the edit's clean image result is stored")
	f.requireAutoLabelled(t, postURI, firstCID)
	assert.Zero(t, f.count(t, `SELECT count(*) FROM moderation_actions WHERE subject_uri = $1 AND action = 'retract-label'`, postURI),
		"a clean re-score retracts nothing")
	assert.Zero(t, f.count(t, `SELECT count(*) FROM labels WHERE uri = $1 AND neg`, postURI), "no negation label")
	assert.Zero(t, f.logs.countCode("auto_label_failed"))
}

// TestAutoLabelRetractedByAnAdminKeepsItsAttribution: an admin retracts an
// automatic nsfw label at the post's current CID; the negation label is
// published, and the admin log serves the label action with the result's
// attribution and the retraction without one (I6).
func TestAutoLabelRetractedByAnAdminKeepsItsAttribution(t *testing.T) {
	const postCID = "bafypostv23lclsautoretract"
	f := newClassificationFixture(t, cloudflaretest.Canned(autoLabelAnswer(0.7, 0.02), 101))
	pds := &classificationImagePDS{}
	postURI := f.seedGalleryPost(t, pds, "clsautoretract", 1, 521)
	f.enqueue(t, postURI, classificationT0)
	service := f.autoLabelModerationService(t)
	option, _ := f.autoLabelOptionOn(f.repo, service)
	f.run(t, f.imageWorker(t, pds, enableAutoLabel, option), classificationT0)
	f.requireAutoLabelled(t, postURI, postCID)
	labelAction := f.autoLabelActions(t, postURI)[0]

	subject := moderation.StrongRef{URI: postURI, CID: postCID}
	retracted, err := service.RetractContentLabel(t.Context(), "did:plc:clsautoretractadmin", moderation.RetractContentLabelRequest{
		ActionID: labelAction.ID, ReviewedSubject: &subject, ExpectedVersion: "v1", IdempotencyKey: "retract-automatic",
	})
	require.NoError(t, err)
	require.Equal(t, moderation.OutcomeApplied, retracted.Outcome)
	assert.Equal(t, 1, f.count(t, `
		SELECT count(*) FROM labels WHERE uri = $1 AND val = 'nsfw' AND neg AND action_id = $2
	`, postURI, retracted.Action.ID), "the negation label is published")

	var want moderation.AutomaticAttributionView
	require.NoError(t, f.db.QueryRowContext(t.Context(), `
		SELECT id, model_id, policy_version FROM classification_results WHERE subject_uri = $1 AND subject_cid = $2
	`, postURI, postCID).Scan(&want.ResultID, &want.ModelID, &want.PolicyVersion))
	page, err := service.ListAdminActions(t.Context(), moderation.ListAdminActionsParams{
		ListActionsParams: moderation.ListActionsParams{Subject: postURI},
	})
	require.NoError(t, err)
	automatic := map[string]*moderation.AutomaticAttributionView{}
	for _, view := range page.Actions {
		automatic[view.Action.Action] = view.Automatic
	}
	require.Len(t, page.Actions, 2, "the label and its retraction")
	require.Contains(t, automatic, moderation.ActionLabel)
	require.Contains(t, automatic, moderation.ActionRetractLabel)
	assert.Equal(t, &want, automatic[moderation.ActionLabel], "the label action carries its result's attribution")
	assert.Nil(t, automatic[moderation.ActionRetractLabel], "an admin retraction is not automatic")
}

// partialLabelledThenRetracted labels an eight-image post from a partial
// result (first batch explicit 0.7, second batch failing, so the job ends
// failed) and has an admin retract that label. Every later request the
// fixture's provider receives answers in turn from later. It returns the post
// URI, the stored result's ID and the worker option labelling through the
// same moderation service.
func partialLabelledThenRetracted(t *testing.T, label string, later []map[string]float64) (*classificationFixture, *classificationImagePDS, string, int64, classification.WorkerOption) {
	t.Helper()
	answers := append([]map[string]float64{autoLabelAnswer(0.7, 0.02), nil}, later...)
	inputTokens := make([]int, len(answers))
	for index := range inputTokens {
		inputTokens[index] = 101
	}
	f := newClassificationFixture(t, answersInTurn(answers, inputTokens))
	pds := &classificationImagePDS{}
	postURI := f.seedGalleryPost(t, pds, label, 8, 531)
	postCID := "bafypostv23l" + label
	f.enqueue(t, postURI, classificationT0)
	service := f.autoLabelModerationService(t)
	option, _ := f.autoLabelOptionOn(f.repo, service)
	adjust := func(cfg *classification.WorkerConfig) {
		cfg.AttemptLimit = 1
		cfg.AutoLabelEnabled = true
	}
	f.run(t, f.imageWorker(t, pds, adjust, option), classificationT0)
	require.Equal(t, "failed", f.job(t, postURI).Status, "fixture: the partial result leaves its job failed")
	require.True(t, f.partialResult(t, postURI).Partial, "fixture: the result is partial")
	f.requireAutoLabelled(t, postURI, postCID)

	subject := moderation.StrongRef{URI: postURI, CID: postCID}
	retracted, err := service.RetractContentLabel(t.Context(), "did:plc:clsautorelabeladmin", moderation.RetractContentLabelRequest{
		ActionID: f.autoLabelActions(t, postURI)[0].ID, ReviewedSubject: &subject, ExpectedVersion: "v1",
		IdempotencyKey: "retract-" + label,
	})
	require.NoError(t, err)
	require.Equal(t, moderation.OutcomeApplied, retracted.Outcome, "fixture: the admin retracts the label")
	return f, pds, postURI, f.partialResult(t, postURI).ID, option
}

// reviveFailedJobs revives the fixture's failed v1 jobs through the
// re-enqueue repository, as an operator re-enqueue does.
func (f *classificationFixture) reviveFailedJobs(t *testing.T) {
	t.Helper()
	report, err := NewClassificationReenqueueRepository(f.db, 0).EnqueuePostsAndComments(t.Context(), repointEvaluation,
		time.Unix(0, 0), time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, report.Revived, "fixture: the failed job is revived")
}

// TestAutoLabelDoesNotReapplyARetractedLabelAfterItsIdempotencyRecordExpires:
// a partial result labels its post, an admin retracts, the label's
// idempotency record expires and is swept, and the failed job is revived and
// stores again at the same CID under the same result ID. The revived result
// applies no second automatic action and publishes no new label: the
// retraction stands.
func TestAutoLabelDoesNotReapplyARetractedLabelAfterItsIdempotencyRecordExpires(t *testing.T) {
	const label = "clsautorelabel"
	f, pds, postURI, resultID, option := partialLabelledThenRetracted(t, label,
		[]map[string]float64{autoLabelAnswer(0.7, 0.02), nil})

	_, err := f.db.ExecContext(t.Context(), `
		UPDATE moderation_idempotency_keys SET expires_at = NOW() - interval '1 minute'
		WHERE actor_did = $1 AND key LIKE 'classification-result:%'
	`, classificationInstanceDID)
	require.NoError(t, err)
	swept, err := NewModerationRepository(f.db, fixtures.ModerationOutcomeGates(t)).DeleteExpiredIdempotencyKeys(t.Context(), time.Now())
	require.NoError(t, err)
	require.Positive(t, swept, "fixture: the automatic label's idempotency record is swept")

	f.reviveFailedJobs(t)
	// The revived job is due at the database's NOW().
	due := time.Now().Add(time.Minute)
	f.run(t, f.imageWorker(t, pds, func(cfg *classification.WorkerConfig) {
		cfg.AttemptLimit = 1
		cfg.AutoLabelEnabled = true
	}, option), due)

	require.Len(t, f.sent(t), 4, "fixture: the revived job sent both batches again")
	require.Equal(t, resultID, f.partialResult(t, postURI).ID, "fixture: the revived job re-stored the same result")
	assert.Equal(t, 1, f.count(t, `
		SELECT count(*) FROM moderation_actions WHERE subject_uri = $1 AND action = 'label'
	`, postURI), "no second automatic label action")
	assert.Zero(t, f.count(t, `
		SELECT count(*) FROM moderation_decisions WHERE subject_uri = $1 AND kind = 'label' AND active
	`, postURI), "the retraction stands")
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM labels WHERE uri = $1 AND NOT neg`, postURI),
		"no new nsfw label is published")
	assert.Zero(t, f.logs.countCode("auto_label_failed"))
}

// TestAutoLabelLabelsARevivedResultRepointedAtANewCID: a partial result
// labels its post, an admin retracts, and the failed job is revived and
// repointed at a new CID by an unchanged-fields rewrite within the
// idempotency retention. The re-stored result, same ID and new CID, labels
// the post at the new CID rather than failing.
func TestAutoLabelLabelsARevivedResultRepointedAtANewCID(t *testing.T) {
	const label = "clsautorepoint"
	const newCID = "bafyclsautorepointnew"
	f, pds, postURI, resultID, option := partialLabelledThenRetracted(t, label,
		[]map[string]float64{autoLabelAnswer(0.7, 0.02), nil})

	f.reviveFailedJobs(t)
	require.NoError(t, rewritePost(t.Context(), f.db, f.repo, postURI, newCID, "", false))
	// The revived job is due at the database's NOW().
	due := time.Now().Add(time.Minute)
	f.run(t, f.imageWorker(t, pds, func(cfg *classification.WorkerConfig) {
		cfg.AttemptLimit = 1
		cfg.AutoLabelEnabled = true
	}, option), due)

	require.Equal(t, resultID, f.partialResult(t, postURI).ID, "fixture: the revived job re-stored the same result")
	require.Equal(t, []string{newCID}, f.resultCIDs(t, postURI), "fixture: the result now scores the new CID")
	assert.Zero(t, f.logs.countCode("auto_label_failed"), "a repointed result is not a failure")
	actions := f.autoLabelActions(t, postURI)
	require.Len(t, actions, 2, "the retracted label and the new one")
	assert.Equal(t, newCID, actions[1].ObservedCID)
	assert.Equal(t, sql.NullInt64{Int64: resultID, Valid: true}, actions[1].ResultID)
	assert.Equal(t, 1, f.count(t, `
		SELECT count(*) FROM moderation_decisions
		WHERE subject_uri = $1 AND kind = 'label' AND value = 'nsfw' AND active AND active_action_id = $2
	`, postURI, actions[1].ID), "the new label is active")
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM labels WHERE uri = $1 AND NOT neg AND action_id = $2`,
		postURI, actions[1].ID), "the new label is published")
}
