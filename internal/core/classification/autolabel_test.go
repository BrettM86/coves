package classification_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/classification"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The automatic nsfw label rule: a post or comment result with at least one
// image sent and sexual_explicit or sexual_suggestive at 0.7 or more.
// sexual_minors never contributes, and a community is never labelled.
func TestMeetsAutoLabelRule(t *testing.T) {
	assert.Equal(t, "sexual_explicit", classification.QuestionSexualExplicit)
	assert.Equal(t, "sexual_suggestive", classification.QuestionSexualSuggestive)
	assert.Equal(t, 0.7, classification.AutoLabelThreshold)

	for _, test := range []struct {
		name   string
		kind   classification.SubjectKind
		scores map[string]float64
		images int
		want   bool
	}{
		{name: "post explicit at the threshold", kind: classification.SubjectKindPost, scores: map[string]float64{"sexual_explicit": 0.7}, images: 1, want: true},
		{name: "post explicit below the threshold", kind: classification.SubjectKindPost, scores: map[string]float64{"sexual_explicit": 0.69}, images: 1, want: false},
		{name: "post suggestive at the threshold", kind: classification.SubjectKindPost, scores: map[string]float64{"sexual_suggestive": 0.7}, images: 1, want: true},
		{name: "post suggestive below the threshold", kind: classification.SubjectKindPost, scores: map[string]float64{"sexual_suggestive": 0.69}, images: 1, want: false},
		{name: "post both below the threshold", kind: classification.SubjectKindPost, scores: map[string]float64{"sexual_explicit": 0.69, "sexual_suggestive": 0.69}, images: 1, want: false},
		{name: "post minors high, others low", kind: classification.SubjectKindPost, scores: map[string]float64{"sexual_minors": 0.99, "sexual_explicit": 0.1, "sexual_suggestive": 0.1}, images: 1, want: false},
		{name: "community explicit high", kind: classification.SubjectKindCommunity, scores: map[string]float64{"sexual_explicit": 0.9}, images: 1, want: false},
		{name: "comment explicit at the threshold", kind: classification.SubjectKindComment, scores: map[string]float64{"sexual_explicit": 0.7}, images: 1, want: true},
		{name: "comment explicit below the threshold", kind: classification.SubjectKindComment, scores: map[string]float64{"sexual_explicit": 0.69}, images: 1, want: false},
		{name: "comment suggestive at the threshold", kind: classification.SubjectKindComment, scores: map[string]float64{"sexual_suggestive": 0.7}, images: 1, want: true},
		{name: "post explicit high, no image sent", kind: classification.SubjectKindPost, scores: map[string]float64{"sexual_explicit": 0.9}, images: 0, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := classification.Result{ModelID: "image-model", Probabilities: test.scores, ImagesSent: test.images}
			assert.Equal(t, test.want, classification.MeetsAutoLabelRule(test.kind, result))
		})
	}
}

// fakeAutoLabeler records every candidate and answers with outcome and err.
type fakeAutoLabeler struct {
	mu         sync.Mutex
	candidates []classification.AutoLabelCandidate
	outcome    classification.AutoLabelOutcome
	err        error
}

func (l *fakeAutoLabeler) AutoLabel(_ context.Context, candidate classification.AutoLabelCandidate) (classification.AutoLabelOutcome, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.candidates = append(l.candidates, candidate)
	if l.err != nil {
		return "", l.err
	}
	return l.outcome, nil
}

func (l *fakeAutoLabeler) received() []classification.AutoLabelCandidate {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]classification.AutoLabelCandidate(nil), l.candidates...)
}

// scoredClassifier answers every request with the image model and scores, or
// fails with err.
type scoredClassifier struct {
	scores map[string]float64
	err    error
}

func (c scoredClassifier) Classify(context.Context, classification.Content, []classification.Question) (classification.Classification, error) {
	if c.err != nil {
		return classification.Classification{}, c.err
	}
	return classification.Classification{ModelID: "image-model", Probabilities: c.scores, InputTokens: 10}, nil
}

// autoLabelJob is post job 31 under policy v3.
func autoLabelJob() classification.ClaimedJob {
	return classification.ClaimedJob{
		ID: 31, SubjectURI: "at://did:plc:author/social.coves.community.post/31",
		SubjectKind: classification.SubjectKindPost, RecordCID: "bafy31",
		Evaluation: classification.Evaluation{PolicyVersion: "v3", TextModelID: "text-model", ImageModelID: "image-model"},
	}
}

// newAutoLabelWorker returns a worker over repo that reads images, logs to
// handler and has the automatic labeler installed with enabled as its switch.
func newAutoLabelWorker(repo classification.Repository, classifier classification.Classifier, handler slog.Handler, enabled bool, labeler classification.AutoLabeler, failures *classification.AutoLabelFailureCounter) *classification.Worker {
	return classification.NewWorker(repo, classifier, classification.Policy{Version: "v3"}, classification.WorkerConfig{
		Evaluation:       classification.Evaluation{PolicyVersion: "v3", TextModelID: "text-model", ImageModelID: "image-model"},
		Concurrency:      1,
		BatchSize:        1,
		TextCharLimit:    8000,
		AttemptLimit:     3,
		RetryBaseDelay:   time.Minute,
		PendingDeferral:  time.Minute,
		DailyRequestCap:  100,
		AutoLabelEnabled: enabled,
	}, time.Now, slog.New(handler),
		classification.WithImageFetcher(cidImageFetcher{}),
		classification.WithAutoLabeler(labeler, failures))
}

// A stored result meeting the rule, complete or partial, reaches the
// automatic labeler as exactly one candidate naming the job's subject, the
// result's model and the job's policy; anything else does not reach it.
func TestWorkerAutoLabelsQualifyingStoredResults(t *testing.T) {
	wantCandidate := classification.AutoLabelCandidate{
		JobID:         31,
		SubjectURI:    "at://did:plc:author/social.coves.community.post/31",
		SubjectCID:    "bafy31",
		SubjectKind:   classification.SubjectKindPost,
		ModelID:       "image-model",
		PolicyVersion: "v3",
	}
	for _, test := range []struct {
		name    string
		enabled bool
		// partial makes the run's request fail at the attempt limit with one
		// answered batch of storedScores stored, so the result is stored
		// through StorePartialResult.
		partial       bool
		storedScores  map[string]float64
		scores        map[string]float64
		discardResult bool
		want          []classification.AutoLabelCandidate
	}{
		{name: "complete result meeting the rule", enabled: true, scores: map[string]float64{"sexual_explicit": 0.7}, want: []classification.AutoLabelCandidate{wantCandidate}},
		{name: "partial result meeting the rule", enabled: true, partial: true, storedScores: map[string]float64{"sexual_explicit": 0.7}, want: []classification.AutoLabelCandidate{wantCandidate}},
		{name: "result not meeting the rule", enabled: true, scores: map[string]float64{"sexual_explicit": 0.3, "sexual_suggestive": 0.2}},
		{name: "result not stored", enabled: true, scores: map[string]float64{"sexual_explicit": 0.7}, discardResult: true},
		{name: "switch off", enabled: false, scores: map[string]float64{"sexual_explicit": 0.7}},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := &deadlineRepository{job: autoLabelJob(), postImages: imageRefs(nineImageCIDs[0])}
			var classifier classification.Classifier = scoredClassifier{scores: test.scores}
			if test.partial {
				base.job.AttemptCount = 2
				base.postImages = imageRefs(nineImageCIDs[0:5]...)
				base.batches = []classification.BatchProgress{{
					Index: 0, ModelID: "image-model", Probabilities: test.storedScores, ImagesSent: 4,
				}}
				classifier = scoredClassifier{err: &classification.ProviderError{Code: classification.ErrorCodeProviderError, HTTPStatus: 503}}
			}
			var repo classification.Repository = base
			if test.discardResult {
				repo = &auditRepository{deadlineRepository: base, discardResult: true}
			}
			labeler := &fakeAutoLabeler{outcome: classification.AutoLabelApplied}
			worker := newAutoLabelWorker(repo, classifier, &recordingHandler{}, test.enabled, labeler, &classification.AutoLabelFailureCounter{})

			require.NoError(t, worker.RunOnce(context.Background()))

			if test.partial {
				require.Len(t, base.partialResults, 1, "the answered batch was stored as a partial result")
			}
			assert.Equal(t, test.want, labeler.received())
		})
	}
}

// recordsWithCode returns the records whose code attribute is code.
func recordsWithCode(records []slog.Record, code string) []slog.Record {
	var matched []slog.Record
	for _, record := range records {
		if attributes(record)["code"] == code {
			matched = append(matched, record)
		}
	}
	return matched
}

// A failed automatic label is an Error with a fixed code and counted, and
// leaves the result stored; a subject changed since the result is a Debug
// skip, counted nowhere; a text-only result meeting the scores is an Info
// skip that never reaches the labeler.
func TestWorkerAutoLabelFailuresAndSkipsAreLogged(t *testing.T) {
	t.Run("labeler error", func(t *testing.T) {
		repo := &deadlineRepository{job: autoLabelJob(), postImages: imageRefs(nineImageCIDs[0])}
		handler := &recordingHandler{}
		failures := &classification.AutoLabelFailureCounter{}
		labeler := &fakeAutoLabeler{err: errors.New("moderation store unavailable")}
		worker := newAutoLabelWorker(repo, scoredClassifier{scores: map[string]float64{"sexual_explicit": 0.9}}, handler, true, labeler, failures)

		require.NoError(t, worker.RunOnce(context.Background()))

		failed := recordsWithCode(handler.records, "auto_label_failed")
		require.Len(t, failed, 1, "one auto_label_failed record")
		assert.Equal(t, slog.LevelError, failed[0].Level)
		assert.Equal(t, "31", attributes(failed[0])["job_id"])
		assert.EqualValues(t, 1, failures.Load(), "the failure is counted")
		assert.Len(t, repo.results, 1, "the result stays stored")
	})

	t.Run("subject changed", func(t *testing.T) {
		repo := &deadlineRepository{job: autoLabelJob(), postImages: imageRefs(nineImageCIDs[0])}
		handler := &recordingHandler{}
		failures := &classification.AutoLabelFailureCounter{}
		labeler := &fakeAutoLabeler{outcome: classification.AutoLabelSkippedSubjectChanged}
		worker := newAutoLabelWorker(repo, scoredClassifier{scores: map[string]float64{"sexual_explicit": 0.9}}, handler, true, labeler, failures)

		require.NoError(t, worker.RunOnce(context.Background()))

		for _, record := range handler.records {
			assert.Less(t, record.Level, slog.LevelWarn, "unexpected %s record %q", record.Level, record.Message)
		}
		skipped := recordsWithCode(handler.records, "auto_label_skipped_subject_changed")
		require.Len(t, skipped, 1, "one auto_label_skipped_subject_changed record")
		assert.Equal(t, slog.LevelDebug, skipped[0].Level)
		assert.EqualValues(t, 0, failures.Load(), "a skip is not a failure")
	})

	t.Run("text-only result", func(t *testing.T) {
		repo := &deadlineRepository{job: autoLabelJob()}
		handler := &recordingHandler{}
		labeler := &fakeAutoLabeler{outcome: classification.AutoLabelApplied}
		worker := newAutoLabelWorker(repo, scoredClassifier{scores: map[string]float64{"sexual_explicit": 0.9}}, handler, true, labeler, &classification.AutoLabelFailureCounter{})

		require.NoError(t, worker.RunOnce(context.Background()))

		require.Len(t, repo.results, 1)
		require.Equal(t, 0, repo.results[0].ImagesSent, "the post has no image")
		skipped := recordsWithCode(handler.records, "auto_label_skipped_text_only")
		require.Len(t, skipped, 1, "one auto_label_skipped_text_only record")
		assert.Equal(t, slog.LevelInfo, skipped[0].Level)
		assert.Equal(t, "31", attributes(skipped[0])["job_id"])
		assert.Empty(t, labeler.received(), "a text-only result never reaches the labeler")
	})
}

// The metrics report the automatic labels applied, as the repository counts
// them, and the failures the worker counted since the process started.
func TestMetricsServiceReportsAutoLabels(t *testing.T) {
	failures := &classification.AutoLabelFailureCounter{}
	failures.Add(1)
	failures.Add(1)
	service := classification.NewMetricsService(
		metricsRepositoryFake{metrics: classification.Metrics{AutoLabelsApplied: 5}}, nil, time.Now,
		classification.WithMetricsAutoLabelFailures(failures))

	metrics, err := service.Metrics(context.Background())

	require.NoError(t, err)
	assert.EqualValues(t, 5, metrics.AutoLabelsApplied)
	assert.EqualValues(t, 2, metrics.AutoLabelsFailed)
}
