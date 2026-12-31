package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"
)

func startSavesRevalidationJob(ctx context.Context, wg *sync.WaitGroup, check func(context.Context) error) {
	runTicker(ctx, wg, "saves-grant-check", time.Minute, func(ctx context.Context) {
		if err := check(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("some private grants could not be verified")
		}
	})
}

// savesErasureQueue is the durable queue of local saves erasures.
type savesErasureQueue interface {
	PendingSavesErasures(ctx context.Context) ([]saves.Erasure, error)
	EraseSaves(ctx context.Context, erasure saves.Erasure) error
	RetrySavesErasureAt(ctx context.Context, erasure saves.Erasure, at time.Time) error
}

// runSavesErasureCycle runs one pass of the erasure queue at now.
func runSavesErasureCycle(ctx context.Context, q savesErasureQueue, now time.Time) {
	if monitor, ok := q.(interface {
		OverdueSavesFences(context.Context) (int64, error)
	}); ok {
		if n, err := monitor.OverdueSavesFences(ctx); err != nil {
			slog.Error("cannot verify private archive retention")
		} else if n > 0 {
			slog.Error("private archive retirement overdue", "count", n)
		}
	}
	pending, err := q.PendingSavesErasures(ctx)
	if err != nil {
		slog.Error("cannot list saves erasures")
		return
	}
	overdue := make(map[string]int)
	for _, item := range pending {
		if !now.Before(item.RetryAt) && ctx.Err() == nil {
			attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := q.EraseSaves(attempt, item)
			cancel()
			if err == nil {
				continue
			}
			retry, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			err = q.RetrySavesErasureAt(retry, item, now.Add(saves.Backoff(item.Attempts+1)))
			stop()
			if err != nil {
				slog.Error("cannot schedule saves erasure retry")
			}
		}
		switch age := now.Sub(item.RequestedAt); {
		case age >= 30*24*time.Hour:
			overdue["residual"]++
		case age >= 24*time.Hour:
			overdue["live"]++
		}
	}
	for deadline, count := range overdue {
		slog.Error("saves erasure overdue", "alert", "saves_erasure_overdue", "deadline", deadline, "count", count)
	}
	if monitor, ok := q.(interface {
		SavesHealth(context.Context) (oauth.SavesHealth, error)
	}); ok {
		sampleCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		sample, err := monitor.SavesHealth(sampleCtx)
		if err != nil {
			slog.Warn("private saves health unavailable")
			return
		}
		slog.Info("private saves health", "pending_replay_gap", sample.PendingReplayGap,
			"import_backlog", sample.ImportBacklog, "failed_grants", sample.FailedGrants, "rejected", sample.Rejected)
	}
}
