//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"Coves/internal/core/classification"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The image-only half of the image worker suite: with a policy marking the
// sexual questions imageOnly, a post's images go to the image model with no
// text and only those questions, and its text goes to the text model in one
// more batch with the other questions.

// useSexualImageOnlyPolicy builds the fixture's workers with the default
// policy, sexual_explicit, sexual_suggestive and sexual_minors marked
// imageOnly.
func (f *classificationFixture) useSexualImageOnlyPolicy(t *testing.T) {
	t.Helper()
	policy, err := classification.LoadPolicy("")
	require.NoError(t, err)
	for index := range policy.Questions {
		switch policy.Questions[index].Key {
		case "sexual_explicit", "sexual_suggestive", "sexual_minors":
			policy.Questions[index].ImageOnly = true
		}
	}
	f.policy = &policy
}

// sentQuestions returns the question keys of every recorded request, in
// request order, each request's keys sorted.
func (f *classificationFixture) sentQuestions(t *testing.T) [][]string {
	t.Helper()
	requests := f.transport.Requests()
	asked := make([][]string, 0, len(requests))
	for _, request := range requests {
		var body struct {
			Questions map[string]json.RawMessage `json:"questions"`
		}
		require.NoError(t, json.Unmarshal(request.Body, &body))
		keys := make([]string, 0, len(body.Questions))
		for key := range body.Questions {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		asked = append(asked, keys)
	}
	return asked
}

// seedFiveImagePost seeds a visible post titled "Rock pool census" with a
// five-image gallery, widths firstWidth onward, every image referenced. It
// returns the post URI.
func (f *classificationFixture) seedFiveImagePost(t *testing.T, pds *classificationImagePDS, label string, firstWidth int) string {
	t.Helper()
	authorDID := f.author(t, label)
	rkey := "3l" + label
	postURI := postV2URI(authorDID, rkey)
	cids := make([]string, 0, 5)
	for offset := range 5 {
		cids = append(cids, pds.addImage(t, firstWidth+offset))
	}
	f.referenceBlobs(t, authorDID, postURI, postImageReferences(cids...))
	require.Equal(t, postURI, f.visiblePostWithEmbed(t, f.community, authorDID, rkey,
		"Rock pool census", "", classificationGalleryJSON(cids...)))
	return postURI
}

// fiveImagePostText is the classified text of seedFiveImagePost's post.
const fiveImagePostText = "Community: Test Community\n\nRock pool census"

// failingStoreResultRepository fails every StoreResult, so a run keeps its
// stored batches.
type failingStoreResultRepository struct {
	classification.Repository
}

func (failingStoreResultRepository) StoreResult(context.Context, classification.ClaimedJob, classification.Result) (bool, error) {
	return false, errors.New("failingStoreResultRepository: result write refused")
}

// The literal question keys of each request kind, sorted.
var (
	imageOnlyRequestKeys = []string{"sexual_explicit", "sexual_minors", "sexual_suggestive"}
	textRequestKeys      = []string{"commercial_spam", "fraud_scam", "graphic_violence", "hate_harassment"}
)

// The stored answers of each batch: only the asked questions are kept.
var (
	imageOnlyBatchOneAnswers = map[string]float64{"sexual_explicit": 0.61, "sexual_suggestive": 0.12, "sexual_minors": 0.03}
	imageOnlyBatchTwoAnswers = map[string]float64{"sexual_explicit": 0.11, "sexual_suggestive": 0.72, "sexual_minors": 0.02}
	imageOnlyTextAnswers     = map[string]float64{"graphic_violence": 0.14, "hate_harassment": 0.55, "fraud_scam": 0.86, "commercial_spam": 0.07}
	// imageOnlyResult is the per-question maximum across the three batches.
	imageOnlyResult = map[string]float64{
		"sexual_explicit": 0.61, "sexual_suggestive": 0.72, "sexual_minors": 0.03,
		"graphic_violence": 0.14, "hate_harassment": 0.55, "fraud_scam": 0.86, "commercial_spam": 0.07,
	}
)

// TestClassificationWorkerSplitsImageOnlyQuestionsFromTheText: with the
// sexual questions imageOnly, a five-image post sends two image-model
// requests with no text asking only the imageOnly questions, then one
// text-model request with the post's text asking the other questions. The
// three batches are stored at indexes 0, 1 and 2 with their models; when the
// result write fails, the run after the claim lease sends nothing, stores
// the per-question maximum under the image model and leaves no batch behind
// (B11).
func TestClassificationWorkerSplitsImageOnlyQuestionsFromTheText(t *testing.T) {
	f := newClassificationFixture(t, answersInTurn(
		[]map[string]float64{classificationBatchOne, classificationBatchTwo, classificationBatchThree},
		[]int{101, 202, 303}))
	f.useSexualImageOnlyPolicy(t)
	pds := &classificationImagePDS{}
	postURI := f.seedFiveImagePost(t, pds, "clsimgonly", 501)
	f.enqueue(t, postURI, classificationT0)
	f.workerRepository = failingStoreResultRepository{Repository: f.repo}
	failingWorker := f.imageWorker(t, pds, nil)
	f.clock.Set(classificationT0)

	require.ErrorContains(t, failingWorker.RunOnce(t.Context()), "result write refused",
		"fixture: the run reaches the refused result write")

	assert.Equal(t, []classificationSentRequest{
		{URL: classificationImageModelURL, State: "", HasImages: true, Widths: []int{501, 502, 503, 504}},
		{URL: classificationImageModelURL, State: "", HasImages: true, Widths: []int{505}},
		{URL: classificationTextModelURL, State: fiveImagePostText},
	}, f.sent(t))
	assert.Equal(t, [][]string{imageOnlyRequestKeys, imageOnlyRequestKeys, textRequestKeys}, f.sentQuestions(t))
	assert.Equal(t, []classificationBatchRow{
		{Index: 0, ModelID: "@cf/cloudflare/clef", Probabilities: imageOnlyBatchOneAnswers, ImagesSent: 4, ImagesSkipped: 0},
		{Index: 1, ModelID: "@cf/cloudflare/clef", Probabilities: imageOnlyBatchTwoAnswers, ImagesSent: 1, ImagesSkipped: 0},
		{Index: 2, ModelID: "@cf/cloudflare/clef-flash", Probabilities: imageOnlyTextAnswers, ImagesSent: 0, ImagesSkipped: 0},
	}, f.batches(t, postURI))
	assert.Equal(t, "queued", f.job(t, postURI).Status, "the job keeps its claim until the lease runs out")

	f.workerRepository = nil
	f.run(t, f.imageWorker(t, pds, nil), time.Date(2026, 11, 12, 12, 6, 0, 0, time.UTC))

	assert.Len(t, f.sent(t), 3, "the run after the lease sends no request")
	assert.Equal(t, "classified", f.job(t, postURI).Status)
	assert.Equal(t, classificationResultRow{
		ModelID:       "@cf/cloudflare/clef",
		Probabilities: imageOnlyResult,
		ImagesSent:    5,
		ImagesSkipped: 0,
	}, f.result(t, postURI))
	assert.Empty(t, f.batches(t, postURI), "the result write removes the batches")
	imageRequests, imageTokens := f.usage(t, "@cf/cloudflare/clef", "2026-11-12")
	textRequests, textTokens := f.usage(t, "@cf/cloudflare/clef-flash", "2026-11-12")
	assert.Equal(t, 2, imageRequests)
	assert.Equal(t, 303, imageTokens)
	assert.Equal(t, 1, textRequests)
	assert.Equal(t, 303, textTokens)
}

// TestClassificationWorkerResumesTheTextBatchAfterTheDailyCap: under a daily
// cap of three with one text request already used, the first day sends the
// two image requests and the cap refuses the text batch, keeping the image
// batches and storing no result; the next UTC day sends only the text
// request and stores the result, each request counted for its model on the
// day it was sent (B12).
func TestClassificationWorkerResumesTheTextBatchAfterTheDailyCap(t *testing.T) {
	f := newClassificationFixture(t, answersInTurn(
		[]map[string]float64{classificationBatchOne, classificationBatchTwo, classificationBatchThree},
		[]int{101, 202, 303}))
	f.useSexualImageOnlyPolicy(t)
	pds := &classificationImagePDS{}
	capThree := func(cfg *classification.WorkerConfig) { cfg.DailyRequestCap = 3 }
	postURI := f.seedFiveImagePost(t, pds, "clsimgonlycap", 601)
	f.enqueue(t, postURI, classificationT0)
	reserved, err := f.repo.ReserveRequest(t.Context(), "@cf/cloudflare/clef-flash", classificationT0, 3)
	require.NoError(t, err)
	require.True(t, reserved, "fixture: one text request is used before the run")

	f.run(t, f.imageWorker(t, pds, capThree), classificationT0)

	assert.Equal(t, []classificationSentRequest{
		{URL: classificationImageModelURL, State: "", HasImages: true, Widths: []int{601, 602, 603, 604}},
		{URL: classificationImageModelURL, State: "", HasImages: true, Widths: []int{605}},
	}, f.sent(t), "day 1 sends the two image requests")
	assert.Equal(t, [][]string{imageOnlyRequestKeys, imageOnlyRequestKeys}, f.sentQuestions(t))
	held := f.job(t, postURI)
	assert.Equal(t, "queued", held.Status, "the job waits for the next day's budget")
	assert.Equal(t, 0, held.AttemptCount)
	assert.Equal(t, 0, f.count(t, `SELECT count(*) FROM classification_results WHERE subject_uri = $1`, postURI))
	assert.Equal(t, []classificationBatchRow{
		{Index: 0, ModelID: "@cf/cloudflare/clef", Probabilities: imageOnlyBatchOneAnswers, ImagesSent: 4, ImagesSkipped: 0},
		{Index: 1, ModelID: "@cf/cloudflare/clef", Probabilities: imageOnlyBatchTwoAnswers, ImagesSent: 1, ImagesSkipped: 0},
	}, f.batches(t, postURI))

	f.run(t, f.imageWorker(t, pds, capThree), time.Date(2026, 11, 13, 0, 5, 0, 0, time.UTC))

	assert.Equal(t, []classificationSentRequest{
		{URL: classificationImageModelURL, State: "", HasImages: true, Widths: []int{601, 602, 603, 604}},
		{URL: classificationImageModelURL, State: "", HasImages: true, Widths: []int{605}},
		{URL: classificationTextModelURL, State: fiveImagePostText},
	}, f.sent(t), "day 2 sends only the text request")
	assert.Equal(t, [][]string{imageOnlyRequestKeys, imageOnlyRequestKeys, textRequestKeys}, f.sentQuestions(t))
	assert.Equal(t, "classified", f.job(t, postURI).Status)
	assert.Equal(t, classificationResultRow{
		ModelID:       "@cf/cloudflare/clef",
		Probabilities: imageOnlyResult,
		ImagesSent:    5,
		ImagesSkipped: 0,
	}, f.result(t, postURI))
	assert.Empty(t, f.batches(t, postURI), "the result write removes the batches")
	for _, row := range []struct {
		modelID, usageDate string
		requests, tokens   int
	}{
		{"@cf/cloudflare/clef-flash", "2026-11-12", 1, 0},
		{"@cf/cloudflare/clef", "2026-11-12", 2, 303},
		{"@cf/cloudflare/clef-flash", "2026-11-13", 1, 303},
		{"@cf/cloudflare/clef", "2026-11-13", 0, 0},
	} {
		requests, tokens := f.usage(t, row.modelID, row.usageDate)
		assert.Equal(t, row.requests, requests, "%s requests on %s", row.modelID, row.usageDate)
		assert.Equal(t, row.tokens, tokens, "%s input tokens on %s", row.modelID, row.usageDate)
	}
}

// TestClassificationTextScopedQuestionAlertsOnItsOwnKey: with sexual_minors
// imageOnly and sexual_minors_text scoped to image posts, a one-image post's
// image request is asked sexual_minors and its text request
// sexual_minors_text; the stored result keeps each key's answer from its own
// request, and only sexual_minors_text, over its own threshold, raises an
// alert (textScope B5).
func TestClassificationTextScopedQuestionAlertsOnItsOwnKey(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	require.NoError(t, os.WriteFile(policyPath, []byte(`{"version": "test-text-scope-t1-1", "questions": [
		{"key": "sexual_minors", "type": "noul", "instructions": "Give the probability that the image matches test question A.", "requiresImage": true, "imageOnly": true},
		{"key": "sexual_minors_text", "type": "noul", "instructions": "Give the probability that the text matches test question B.", "textScope": "imagePosts"}
	]}`), 0o600))
	policy, err := classification.LoadPolicy(policyPath)
	require.NoError(t, err)
	thresholds, err := classification.ParseScoreAlerts("sexual_minors:0.35,sexual_minors_text:0.45", policy)
	require.NoError(t, err)
	// Each request is answered for both keys; only its asked key is kept.
	f := newClassificationFixture(t, answersInTurn([]map[string]float64{
		{"sexual_minors": 0.1, "sexual_minors_text": 0.9},
		{"sexual_minors": 0.9, "sexual_minors_text": 0.5},
	}, []int{101, 202}))
	f.policy = &policy
	sender := &signalSender{}
	pds := &classificationImagePDS{}
	worker, _ := f.scoreAlertWorker(t, pds, thresholds, sender,
		classification.ScoreAlertDeliveryConfig{AttemptLimit: 8, RetryBaseDelay: time.Minute})
	postURI := f.imagePost(t, pds, f.author(t, "clstextscope"), "3lclstxscope01", "Tide line driftwood")
	f.enqueue(t, postURI, classificationT0)

	f.run(t, worker, classificationT0)

	assert.Equal(t, [][]string{{"sexual_minors"}, {"sexual_minors_text"}}, f.sentQuestions(t))
	assert.Equal(t, "classified", f.job(t, postURI).Status)
	assert.Equal(t, map[string]float64{"sexual_minors": 0.1, "sexual_minors_text": 0.5}, f.result(t, postURI).Probabilities)
	alerts := f.scoreAlerts(t)
	require.Len(t, alerts, 1, "exactly one score alert")
	assert.Equal(t, f.resultID(t, postURI), alerts[0].ResultID)
	assert.Equal(t, "sexual_minors_text", alerts[0].QuestionKey)
}
