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
		requeued, err := repository.RequeueStaleEvaluations(ctx, current, classificationStaleSweepMaxSubjects)
		logClassificationMaintenance("classification stale-evaluation sweep", "subjects_requeued", requeued, err)
	})

	retentionDays := a.cfg.Classifier.ClosedJobRetentionDays
	if retentionDays == 0 {
		slog.Info("classification closed-job prune disabled", "enable_with", "CLASSIFIER_CLOSED_JOB_RETENTION_DAYS>0")
		return
	}
	retention := time.Duration(retentionDays) * 24 * time.Hour
	runTicker(ctx, waitGroup, "classification-closed-job-prune", classificationPruneInterval, func(ctx context.Context) {
		deleted, err := repository.PruneClosedJobs(ctx, current, retention, classificationPruneBatchSize, classificationPruneMaxBatches)
		logClassificationMaintenance("classification closed-job prune", "jobs_deleted", deleted, err)
	})
}

// logClassificationMaintenance logs one maintenance run's count, or its
// failure by a fixed code and the Postgres SQLSTATE when there is one: the
// error can wrap subject detail.
func logClassificationMaintenance(job, countKey string, count int, err error) {
	switch {
	case err == nil:
		if count > 0 {
			slog.Info(job+" completed", countKey, count)
		}
	case errors.Is(err, context.Canceled):
	case errors.Is(err, context.DeadlineExceeded):
		slog.Warn(job+" outlasted its interval", countKey, count, "error_code", "classification_maintenance_timed_out")
	default:
		slog.Error(job+" failed", countKey, count, "error_code", "classification_maintenance_failed",
			"sqlstate", postgresRepo.PostgresSQLState(err))
	}
}
