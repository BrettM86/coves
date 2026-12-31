package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/atproto/spaces"
	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

type recoverySource interface {
	ScheduleSavesRecovery(context.Context) error
	PendingSavesRecovery(context.Context) ([]oauth.SavesRecovery, error)
	WithSavesInventory(context.Context, saves.GrantWork, func(context.Context, string, oauth.SavesResourceRequest) error) error
	CompleteSavesRecovery(context.Context, oauth.SavesRecovery, uint64, []saves.Frame) error
	CompleteSavesImport(context.Context, oauth.SavesRecovery, []saves.Frame) error
	LoadSavesRecovery(context.Context, *oauth.SavesRecovery) error
	StageSavesRecovery(context.Context, *oauth.SavesRecovery, uint64, []saves.Frame) error
	RetrySavesRecovery(context.Context, oauth.SavesRecovery, error) error
}

var _ recoverySource = (*oauth.OAuthHandler)(nil)

func runSavesRecovery(ctx context.Context, source recoverySource, replay spaces.Replay) {
	var wg sync.WaitGroup
	var nextSweep time.Time
	// Scheduling hints only. Always reload the current revision and sealed
	// progress from the store, even when resuming on the very next tick.
	type reservation struct {
		work    saves.GrantWork
		archive string
		through uint64
		due     time.Time
	}
	active := make(map[syntax.DID]reservation)
	runTickerWithTimeout(ctx, &wg, "saves-recovery", 3*time.Second, 5*time.Minute, func(cycle context.Context) {
		// Live gaps are already queued. Keep the catalogue sweep and health
		// probes at their usual cadence while dispatching due work promptly.
		if !time.Now().Before(nextSweep) {
			nextSweep = time.Now().Add(time.Minute)
			if lag, known := replay.CursorLag(cycle); known {
				slog.Info("private saves stream health", "live_cursor_lag", lag)
			} else {
				slog.Warn("private saves stream health", "live_cursor_lag", "unknown")
			}
			if err := source.ScheduleSavesRecovery(cycle); err != nil {
				slog.Error("cannot schedule private recovery")
				return
			}
		}
		listed := time.Now()
		jobs, err := source.PendingSavesRecovery(cycle)
		if err != nil {
			slog.Error("cannot list private recovery")
			return
		}
		// Preserve retry order within each group. A checkpoint missing after
		// its five-second retry delay no longer needs a reserved slot.
		var continuing []oauth.SavesRecovery
		waiting := jobs[:0]
		for _, job := range jobs {
			owner := job.Work.OwnerDID
			slot, ok := active[owner]
			if ok && job.FreshImport && slot.work == job.Work && slot.archive == job.Archive && slot.through == job.Through {
				continuing = append(continuing, job)
			} else {
				// A restarted scan must rejoin the queue even before its old retry is due.
				delete(active, owner)
				waiting = append(waiting, job)
			}
		}
		for owner, slot := range active {
			if !listed.Before(slot.due) {
				delete(active, owner)
			}
		}
		failures := 0
		deadline, _ := cycle.Deadline()
		var yield time.Time
		for i, job := range append(continuing, waiting...) {
			// Two serial continuations plus a turn for other due work fit
			// comfortably inside the 150s idle cutoff. Re-list after that
			// turn, rather than draining a stale, potentially long batch.
			if i >= len(continuing) && len(active) != 0 {
				if job.FreshImport && len(active) >= 2 {
					continue
				}
				if yield.IsZero() {
					yield = time.Now().Add(5 * time.Second)
				} else if !time.Now().Before(yield) {
					break
				}
			}
			budget := 30 * time.Second
			if job.FreshImport {
				// Allow two full authenticated requests plus setup and publication.
				budget = 2*oauth.RequestTimeout + 5*time.Second
			}
			if cycle.Err() != nil || time.Until(deadline) < budget {
				break
			}
			delete(active, job.Work.OwnerDID)
			attempt, cancel := context.WithTimeout(cycle, budget)
			err := recoverScope(attempt, source, replay, &job)
			cancel()
			inactive := errors.Is(err, saves.ErrInactive)
			if err != nil && (cycle.Err() == nil || inactive) {
				if !errors.Is(err, saves.ErrWaiting) {
					failures++
				}
				parent := ctx
				if inactive {
					// Socket teardown must not discard authenticated inactivity.
					parent = context.WithoutCancel(ctx)
				}
				retry, stop := context.WithTimeout(parent, 2*time.Second)
				if retryErr := source.RetrySavesRecovery(retry, job, err); retryErr != nil {
					slog.Error("cannot schedule private recovery retry")
				} else if job.FreshImport && errors.Is(err, saves.ErrWaiting) && job.Inventory.Matched != nil {
					active[job.Work.OwnerDID] = reservation{
						work: job.Work, archive: job.Archive, through: job.Through,
						due: time.Now().Add(5 * time.Second),
					}
				}
				stop()
			}
		}
		if failures > 0 {
			slog.Warn("private scopes awaiting recovery", "count", failures)
		}
	})
	wg.Wait()
}

func recoverScope(ctx context.Context, source recoverySource, replay spaces.Replay, job *oauth.SavesRecovery) error {
	if err := source.LoadSavesRecovery(ctx, job); err != nil {
		return err
	}
	if job.FreshImport {
		var records []saves.Frame
		err := source.WithSavesInventory(ctx, job.Work, func(ctx context.Context, host string, send oauth.SavesResourceRequest) error {
			var err error
			records, err = pds.FreshSavesInventory(ctx, host, job.Work.OwnerDID, send, &job.Inventory)
			if err != nil && !errors.Is(err, saves.ErrWaiting) && !errors.Is(err, saves.ErrInactive) {
				// Provider failures belong to this scope, not the cursor
				// sampled before the scan. Publication errors do not.
				return errors.Join(saves.ErrScopeRetry, err)
			}
			return err
		})
		if err != nil {
			return err
		}
		return source.CompleteSavesImport(ctx, *job, records)
	}
	frames, evidence, err := replay.Read(ctx, job.Work, job.Archive, job.Through, job.Shadow.Through, job.Shadow.Private)
	if err != nil {
		return err
	}
	if evidence.Through > job.Shadow.Through {
		if err := source.StageSavesRecovery(ctx, job, evidence.Through, frames); err != nil {
			return err
		}
	}
	if evidence.Through < job.Through {
		return saves.ErrWaiting
	}
	owner := job.Work.OwnerDID
	err = source.WithSavesInventory(ctx, job.Work, func(ctx context.Context, host string, send oauth.SavesResourceRequest) error {
		var err error
		evidence.Provider, err = pds.SavesInventory(ctx, host, owner, send, evidence.Private, &job.Inventory)
		return err
	})
	if err != nil {
		return err
	}
	evidence.InventoryComplete = true
	if err := replay.VerifySource(ctx, saves.SpaceURI(owner), &evidence); err != nil {
		return err
	}
	if !evidence.Complete() {
		return spaces.ErrUnavailable
	}
	// Even matching empty inventories cannot exclude a queued create/delete.
	next := replay.DurableBoundary(ctx, job.Through)
	if next == 0 || replay.VerifySource(ctx, saves.SpaceURI(owner), &evidence) != nil {
		return saves.ErrWaiting
	}
	return source.CompleteSavesRecovery(ctx, *job, next, nil)
}
