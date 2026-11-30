package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	postgresRepo "Coves/internal/db/postgres"
)

type seenPostsRetentionSweeper interface {
	SweepExpiredSeenPosts(ctx context.Context) (int64, error)
}

const seenPostsRetentionInterval = time.Hour

// startSeenPostsRetentionJob drains expired feed_seen_posts rows each interval,
// sweeping until a batch comes back short, a sweep fails, or ctx ends. A cycle
// that a sweep error ends while ctx is live logs only that ERROR, with its
// partial count. A cycle that ctx ends early logs a stop record with its
// partial count instead of a completion: WARN when it ran out of time, since
// retention is then behind, and INFO at shutdown.
func startSeenPostsRetentionJob(ctx context.Context, waitGroup *sync.WaitGroup, sweeper seenPostsRetentionSweeper, interval time.Duration) {
	runTicker(ctx, waitGroup, "seen-posts-retention", interval, func(ctx context.Context) {
		var totalRemoved int64
		for ctx.Err() == nil {
			removed, err := sweeper.SweepExpiredSeenPosts(ctx)
			if err != nil {
				if !errors.Is(ctx.Err(), context.Canceled) {
					slog.Error("seen posts retention sweep failed", "error", err, "removed", totalRemoved)
				}
				if ctx.Err() == nil {
					return
				}
				break
			}
			totalRemoved += removed
			if removed < postgresRepo.SeenPostsRetentionBatchSize {
				break
			}
		}
		if reason := ctx.Err(); reason != nil {
			level := slog.LevelInfo
			if errors.Is(reason, context.DeadlineExceeded) {
				level = slog.LevelWarn
			}
			slog.Log(ctx, level, "seen posts retention cycle stopped", "reason", reason, "removed", totalRemoved)
			return
		}
		if totalRemoved > 0 {
			slog.Info("seen posts retention sweep completed", "removed", totalRemoved)
		}
	})
}
