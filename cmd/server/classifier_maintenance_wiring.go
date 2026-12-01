package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	postgresRepo "Coves/internal/db/postgres"
)

// The classification queue's maintenance jobs. The stale-evaluation sweep
// re-queues work stranded under an old policy or model every 5 minutes, up
// to 200 subjects per run. The closed-job prune deletes old closed jobs every
// hour, at most 10 batches of 5,000 per run. Both run once at startup.
const (
	classificationStaleSweepInterval    = 5 * time.Minute
	classificationStaleSweepMaxSubjects = 200
	classificationPruneInterval         = time.Hour
	classificationPruneBatchSize        = 5000
	classificationPruneMaxBatches       = 10
)

// startClassificationMaintenanceJobs starts the stale-evaluation sweep and,
// unless CLASSIFIER_CLOSED_JOB_RETENTION_DAYS is 0, the closed-job prune,
// when the classifier is enabled. Logs carry counts and fixed codes only,
// never subject identifiers.
func (a *application) startClassificationMaintenanceJobs(ctx context.Context, waitGroup *sync.WaitGroup) {
	repository := a.classificationRepo
	if repository == nil {
		return
	}
	current := a.classificationEvaluation
	runTicker(ctx, waitGroup, "classification-stale-evaluation-sweep", classificationStaleSweepInterval, func(ctx context.Context) {
		sweep, err := repository.RequeueStaleEvaluations(ctx, current, classificationStaleSweepMaxSubjects)
		logClassificationMaintenance("classification stale-evaluation sweep", err,
			slog.Int("subjects_relabeled", sweep.Relabeled),
			slog.Int("subjects_recreated", sweep.Recreated),
			slog.Int("subjects_closed_not_visible", sweep.ClosedNotVisible))
	})

	retentionDays := a.cfg.Classifier.ClosedJobRetentionDays
	if retentionDays == 0 {
		slog.Info("classification closed-job prune disabled", "enable_with", "CLASSIFIER_CLOSED_JOB_RETENTION_DAYS>0")
		return
	}
	retention := time.Duration(retentionDays) * 24 * time.Hour
	runTicker(ctx, waitGroup, "classification-closed-job-prune", classificationPruneInterval, func(ctx context.Context) {
		deleted, err := repository.PruneClosedJobs(ctx, current, retention, classificationPruneBatchSize, classificationPruneMaxBatches)
		logClassificationMaintenance("classification closed-job prune", err, slog.Int("jobs_deleted", deleted))
	})
}

// logClassificationMaintenance logs one maintenance run's counts, given as
// slog.Int attributes, or its failure by a fixed code and the Postgres
// SQLSTATE when there is one: the error can wrap subject detail. A run that
// succeeds with every count zero is not logged.
func logClassificationMaintenance(job string, err error, counts ...slog.Attr) {
	args := make([]any, 0, len(counts)+4)
	anyCounted := false
	for _, count := range counts {
		args = append(args, count)
		if count.Value.Int64() > 0 {
			anyCounted = true
		}
	}
	switch {
	case err == nil:
		if anyCounted {
			slog.Info(job+" completed", args...)
		}
	case errors.Is(err, context.Canceled):
	case errors.Is(err, context.DeadlineExceeded):
		slog.Warn(job+" outlasted its interval", append(args, "error_code", "classification_maintenance_timed_out")...)
	default:
		slog.Error(job+" failed", append(args, "error_code", "classification_maintenance_failed",
			"sqlstate", postgresRepo.PostgresSQLState(err))...)
	}
}
