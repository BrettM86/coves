package classification

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"

	"Coves/internal/core/moderation"
)

// Question keys and threshold of the automatic nsfw label rule.
const (
	QuestionSexualExplicit   = "sexual_explicit"
	QuestionSexualSuggestive = "sexual_suggestive"
	// AutoLabelThreshold is the score at or above which either question
	// earns the label.
	AutoLabelThreshold = 0.6
)

// Log codes of the automatic label hook.
const (
	codeAutoLabelFailed                = "auto_label_failed"
	codeAutoLabelSkippedSubjectChanged = "auto_label_skipped_subject_changed"
	codeAutoLabelSkippedTextOnly       = "auto_label_skipped_text_only"
)

// MeetsAutoLabelRule reports whether a stored result of kind earns the
// automatic nsfw label: a post or comment, at least one image sent, and
// sexual_explicit or sexual_suggestive at AutoLabelThreshold or more.
// sexual_minors never contributes.
func MeetsAutoLabelRule(kind SubjectKind, result Result) bool {
	return result.ImagesSent > 0 && meetsAutoLabelScores(kind, result)
}

// meetsAutoLabelScores is the rule without its image requirement.
func meetsAutoLabelScores(kind SubjectKind, result Result) bool {
	if kind != SubjectKindPost && kind != SubjectKindComment {
		return false
	}
	return result.Probabilities[QuestionSexualExplicit] >= AutoLabelThreshold ||
		result.Probabilities[QuestionSexualSuggestive] >= AutoLabelThreshold
}

// AutoLabelCandidate is a stored result the worker asks to label: the job,
// its subject as claimed, the result's model and the job's policy version.
type AutoLabelCandidate struct {
	JobID         int64
	SubjectURI    string
	SubjectCID    string
	SubjectKind   SubjectKind
	ModelID       string
	PolicyVersion string
}

// AutoLabelOutcome is what an automatic label attempt did.
type AutoLabelOutcome string

const (
	// AutoLabelApplied: the label was applied.
	AutoLabelApplied AutoLabelOutcome = "applied"
	// AutoLabelUnchanged: the subject already had the label, or the result
	// had already been used.
	AutoLabelUnchanged AutoLabelOutcome = "unchanged"
	// AutoLabelSkippedSubjectChanged: the subject was edited or is gone since
	// it was classified, so nothing was labelled.
	AutoLabelSkippedSubjectChanged AutoLabelOutcome = "skipped_subject_changed"
)

// AutoLabeler applies the automatic nsfw label for a candidate.
type AutoLabeler interface {
	AutoLabel(ctx context.Context, candidate AutoLabelCandidate) (AutoLabelOutcome, error)
}

// AutoLabelFailureCounter counts failed automatic label attempts since the
// process started. It is safe for concurrent use.
type AutoLabelFailureCounter struct {
	count atomic.Int64
}

// Add adds delta to the count.
func (c *AutoLabelFailureCounter) Add(delta int64) { c.count.Add(delta) }

// Load returns the count.
func (c *AutoLabelFailureCounter) Load() int64 { return c.count.Load() }

// WithAutoLabeler installs the automatic labeler and the counter its failures
// are added to. The worker calls it only while WorkerConfig.AutoLabelEnabled.
func WithAutoLabeler(labeler AutoLabeler, failures *AutoLabelFailureCounter) WorkerOption {
	return func(w *Worker) {
		w.autoLabeler = labeler
		w.autoLabelFailures = failures
	}
}

// WithMetricsAutoLabelFailures makes the metrics report the failure counter.
func WithMetricsAutoLabelFailures(failures *AutoLabelFailureCounter) MetricsOption {
	return func(s *MetricsService) { s.autoLabelFailures = failures }
}

// autoLabel runs the automatic label hook for a stored result. A failure is
// logged and counted; it never changes the job or the stored result.
func (w *Worker) autoLabel(ctx context.Context, job ClaimedJob, result Result) {
	if !w.cfg.AutoLabelEnabled || w.autoLabeler == nil {
		return
	}
	if !meetsAutoLabelScores(job.SubjectKind, result) {
		return
	}
	if result.ImagesSent == 0 {
		w.logger.LogAttrs(ctx, slog.LevelInfo, "automatic nsfw label skipped: no image was classified",
			slog.String("code", codeAutoLabelSkippedTextOnly), slog.Int64("job_id", job.ID))
		return
	}
	labelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stateWriteTimeout)
	defer cancel()
	outcome, err := w.autoLabeler.AutoLabel(labelCtx, AutoLabelCandidate{
		JobID: job.ID, SubjectURI: job.SubjectURI, SubjectCID: job.RecordCID, SubjectKind: job.SubjectKind,
		ModelID: result.ModelID, PolicyVersion: job.Evaluation.PolicyVersion,
	})
	if err != nil {
		if w.autoLabelFailures != nil {
			w.autoLabelFailures.Add(1)
		}
		w.logger.LogAttrs(ctx, slog.LevelError, "automatic nsfw label failed",
			slog.String("code", codeAutoLabelFailed), slog.Int64("job_id", job.ID), slog.String("error", err.Error()))
		return
	}
	if outcome == AutoLabelSkippedSubjectChanged {
		w.logger.LogAttrs(ctx, slog.LevelDebug, "automatic nsfw label skipped: subject changed since classification",
			slog.String("code", codeAutoLabelSkippedSubjectChanged), slog.Int64("job_id", job.ID))
	}
}

// StoredResultRef is a job's persisted result: its ID and the subject CID it
// scored.
type StoredResultRef struct {
	ID         int64
	SubjectCID string
}

// AutoLabelResultReader reads a job's persisted result.
type AutoLabelResultReader interface {
	StoredResultForJob(ctx context.Context, jobID int64) (StoredResultRef, error)
}

// AutomaticLabelService applies automatic labels; moderation.Service is one.
type AutomaticLabelService interface {
	AutoLabelContent(ctx context.Context, request moderation.AutoLabelRequest) (*moderation.MutationResult, error)
}

// NewModerationAutoLabeler labels through the moderation service. It labels
// the persisted result's subject CID, not the claimed job's: a job repointed
// at a newer CID stores the newer one.
func NewModerationAutoLabeler(results AutoLabelResultReader, labels AutomaticLabelService) AutoLabeler {
	return moderationAutoLabeler{results: results, labels: labels}
}

type moderationAutoLabeler struct {
	results AutoLabelResultReader
	labels  AutomaticLabelService
}

func (l moderationAutoLabeler) AutoLabel(ctx context.Context, candidate AutoLabelCandidate) (AutoLabelOutcome, error) {
	stored, err := l.results.StoredResultForJob(ctx, candidate.JobID)
	if err != nil {
		return "", fmt.Errorf("reading the stored result: %w", err)
	}
	mutation, err := l.labels.AutoLabelContent(ctx, moderation.AutoLabelRequest{
		Subject:  moderation.StrongRef{URI: candidate.SubjectURI, CID: stored.SubjectCID},
		ResultID: stored.ID, ModelID: candidate.ModelID, PolicyVersion: candidate.PolicyVersion,
	})
	if errors.Is(err, moderation.ErrContentChanged) || errors.Is(err, moderation.ErrSubjectNotFound) {
		return AutoLabelSkippedSubjectChanged, nil
	}
	if err != nil {
		return "", fmt.Errorf("applying the automatic label: %w", err)
	}
	if mutation == nil {
		return "", errors.New("applying the automatic label: no result")
	}
	switch mutation.Outcome {
	case moderation.OutcomeApplied:
		return AutoLabelApplied, nil
	case moderation.OutcomeUnchanged:
		return AutoLabelUnchanged, nil
	default:
		return "", fmt.Errorf("applying the automatic label: unexpected outcome %q", mutation.Outcome)
	}
}
