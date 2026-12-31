package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"Coves/internal/core/aggregators"
	"Coves/internal/core/bridgedvotes"
	"Coves/internal/core/posts"
)

const (
	// oauthCleanupInterval is how often expired OAuth sessions and pending
	// authorization requests are purged.
	oauthCleanupInterval = time.Hour

	// tokenRefreshInterval is how often aggregator OAuth tokens are checked
	// for imminent expiry. The job refreshes tokens within
	// aggregators.TokenRefreshWindow (30 minutes) of expiry: a fresh token,
	// recorded as expiring in one hour, is outside that window, and at a
	// 10-minute interval at least three ticks fall inside it, so a failed
	// attempt still leaves others before the token actually expires.
	tokenRefreshInterval = 10 * time.Minute

	// tokenRefreshHeartbeatCycles controls how often the refresh job logs
	// that it is alive while it has no work to do. At 18 cycles that is once
	// every three hours — enough to distinguish "idle" from "dead".
	tokenRefreshHeartbeatCycles = 18
)

// runTicker runs work on an interval until ctx is cancelled, recovering from
// panics so a single bad cycle cannot kill the job permanently.
//
// That recovery placement is the point. A recover() guarding the whole
// goroutine logs the panic and then lets the job exit forever, which for
// aggregator token refresh means every aggregator silently stops working at
// the next token expiry — a failure with no error, no alert, and no restart.
// Recovering per cycle turns that into one lost tick.
//
// A cycle runs immediately at startup rather than only after the first full
// interval, matching the dead letter redriver: work that accumulated while the
// process was down should not have to wait out a 30- or 60-minute tick, and a
// frequently-restarted deployment would otherwise never run these jobs at all.
//
// Each cycle's deadline is the interval; runTickerWithTimeout sets another.
func runTicker(ctx context.Context, wg *sync.WaitGroup, name string, interval time.Duration, work func(context.Context)) {
	runTickerWithTimeout(ctx, wg, name, interval, interval, work)
}

// runTickerWithTimeout is runTicker with each cycle bounded by cycleTimeout
// instead of the interval, for a job whose cycle can outlast its interval. A
// cycle still running at a tick delays the next cycle; ticks are not queued.
func runTickerWithTimeout(ctx context.Context, wg *sync.WaitGroup, name string, interval, cycleTimeout time.Duration, work func(context.Context)) {
	wg.Add(1)
	go func() {
		defer wg.Done()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		runGuarded(ctx, name, cycleTimeout, work)

		for {
			select {
			case <-ctx.Done():
				slog.Info("background job stopped", "job", name)
				return
			case <-ticker.C:
				runGuarded(ctx, name, cycleTimeout, work)
			}
		}
	}()
}

// runGuarded executes one cycle, converting a panic into a logged error so the
// surrounding loop survives, and bounding the cycle so a hang cannot stop the
// job permanently.
//
// The deadline is as important as the recover. time.Ticker drops ticks while
// the receiver is busy, so a cycle that blocks forever means the loop never
// re-enters its select: the job stops running, never observes cancellation,
// and logs nothing. That is strictly worse than the panic case, which at least
// leaves a record.
func runGuarded(ctx context.Context, name string, timeout time.Duration, work func(context.Context)) {
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("background job cycle panicked; job continues",
				"job", name,
				"panic", recovered,
			)
		}
	}()

	cycleCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	work(cycleCtx)
}

// expiredRecordCleaner removes OAuth records that have aged out. Declared here
// rather than taking the concrete store so the job body is testable without a
// database.
type expiredRecordCleaner interface {
	CleanupExpiredSessions(ctx context.Context) (int64, error)
	CleanupExpiredAuthRequests(ctx context.Context) (int64, error)
	CleanupExpiredMobileCodes(ctx context.Context) (int64, error)
}

// startOAuthCleanupJob purges expired OAuth sessions, abandoned authorization
// requests, and expired unredeemed mobile auth codes (with the sessions they
// name) on an interval, so none of those tables grows without bound. Each
// sweep runs regardless of whether the others fail.
//
// The cleaner is resolved once, by the caller, rather than re-derived inside
// every cycle: the previous shape returned early on a nil store with no log,
// so wrapping the OAuth store in any decorator would have turned this into a
// silent hourly no-op while both tables grew without bound — discovered
// eventually as disk pressure, with nothing pointing back here.
func startOAuthCleanupJob(ctx context.Context, wg *sync.WaitGroup, cleaner expiredRecordCleaner) {
	runTicker(ctx, wg, "oauth-cleanup", oauthCleanupInterval, func(ctx context.Context) {
		sessions, err := cleaner.CleanupExpiredSessions(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("failed to clean up expired OAuth sessions", "error", err)
		}
		requests, err := cleaner.CleanupExpiredAuthRequests(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("failed to clean up expired OAuth auth requests", "error", err)
		}
		mobileCodes, err := cleaner.CleanupExpiredMobileCodes(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("failed to clean up expired mobile auth codes", "error", err)
		}
		if sessions > 0 || requests > 0 || mobileCodes > 0 {
			slog.Info("OAuth cleanup completed",
				"expired_sessions_removed", sessions,
				"expired_auth_requests_removed", requests,
				"expired_mobile_codes_removed", mobileCodes,
			)
		}
	})
}

// savesAbandonedRequestAge is how old a private saves pending request must be
// before the cleanup removes it with no live start holding it: well past a
// start's ten-minute lifetime, so a start still between its provider round
// trip and its record is never swept.
const savesAbandonedRequestAge = 30 * time.Minute

// savesAuthorizationCleaner sweeps abandoned private saves authorization
// secrets. An interface so the job body is testable without a database.
type savesAuthorizationCleaner interface {
	CleanupExpiredSavesAuthorizations(ctx context.Context, abandonAfter time.Duration) (int64, error)
}

// startSavesAuthorizationCleanupJob retires unfinished saves authorizations
// past their deadline with their pending requests and grants, and removes
// orphan pending requests, on the OAuth cleanup interval. It runs whether or
// not saves enrollment is enabled, since rows can outlive enrollment.
func startSavesAuthorizationCleanupJob(ctx context.Context, wg *sync.WaitGroup, cleaner savesAuthorizationCleaner) {
	runTicker(ctx, wg, "saves-authorization-cleanup", oauthCleanupInterval, func(ctx context.Context) {
		removed, err := cleaner.CleanupExpiredSavesAuthorizations(ctx, savesAbandonedRequestAge)
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("failed to clean up expired saves authorizations", "operation", "saves_cleanup", "category", "store")
		}
		if removed > 0 {
			slog.Info("saves authorization cleanup completed", "removed", removed)
		}
	})
}

// expiringTokenRefresher renews aggregator OAuth tokens that are close to
// expiry. An interface rather than the concrete service so the job body can be
// exercised without a database.
type expiringTokenRefresher interface {
	RefreshExpiringTokens(ctx context.Context, expiryBuffer time.Duration) (int, []error)
}

// acceptanceQueuePass is one walk of the acceptance engine's backlog.
// Declared as an interface so this job body is testable without an engine, a
// PDS or a database behind it.
type acceptanceQueuePass interface {
	RunPass(ctx context.Context) (posts.PassReport, error)
}

// bridgedVoteSweeper is the seam startBridgedVotePollJob drives: one poll cycle
// against the bridge's vote-aggregate side channel. *bridgedvotes.Poller
// satisfies it.
type bridgedVoteSweeper interface {
	Sweep(ctx context.Context) (bridgedvotes.Report, error)
}

// startBridgedVotePollJob runs the bridged-vote poller on an interval. Bridge
// outages are transient: a failed sweep is logged and the next tick retries.
// runGuarded deadline-bounds each sweep at the interval so a stalled bridge
// cannot permanently stop the rotation.
//
// The guard is defensive only: config.Validate rejects a non-positive interval
// and main.go checks the concrete poller for nil, so reaching the early return
// means one of those was bypassed, which is worth a line in the log.
func startBridgedVotePollJob(ctx context.Context, wg *sync.WaitGroup, poller bridgedVoteSweeper, interval time.Duration) {
	if poller == nil || interval <= 0 {
		slog.Warn("bridged vote poll job not started",
			"poller_present", poller != nil,
			"interval", interval,
		)
		return
	}

	runTicker(ctx, wg, "bridged-vote-poll", interval, func(ctx context.Context) {
		report, err := poller.Sweep(ctx)
		if err != nil {
			// Cancellation alone is shutdown; joinSweepErrors guarantees a real
			// fault joined with a canceled leaf does not classify as canceled.
			if !errors.Is(err, context.Canceled) {
				slog.Error("bridged vote poll sweep failed",
					"error", err,
					"matched_hosts", report.MatchedHosts,
					"failed_hosts", report.FailedHosts,
					"candidates", report.Candidates,
					"applied", report.Applied,
					"marked", report.Marked,
				)
			}
			return
		}

		// Three quiet outcomes need telling apart. A sweep that found no
		// bridged community at all is the normal state of a fresh instance
		// and logs at debug. One that saw stored community hosts and matched
		// none of them to the trust list is the misconfiguration this poller
		// cannot otherwise surface: identity resolution stored one URL form,
		// the operator configured another, and every sweep returns nil. A
		// hosted-only deployment has no trust list to match, so it never warns.
		switch {
		case report.TrustedHosts > 0 && report.MatchedHosts == 0 && report.StoredHosts > 0:
			slog.Warn("bridged vote poll matched no community PDS URL to a trusted bridge host",
				"trusted_hosts", report.TrustedHosts,
				"stored_hosts", report.StoredHosts,
			)
		case report.Candidates > 0 || report.PoisonMarked > 0:
			slog.Info("bridged vote poll sweep completed",
				"matched_hosts", report.MatchedHosts,
				"candidates", report.Candidates,
				"fetched", report.Fetched,
				"applied", report.Applied,
				"stale", report.Stale,
				"marked", report.Marked,
				"poison_marked", report.PoisonMarked,
			)
		default:
			slog.Debug("bridged vote poll sweep found nothing to poll",
				"matched_hosts", report.MatchedHosts)
		}
	})
}

// startAcceptanceQueueJob walks the undecided admission backlog on an interval.
//
// It is the PULL half of admission (docs/POSTS.md §5.6). The
// synchronous write path and the firehose consumer both push work at the
// engine, and neither can see a subject that was left undecided because a
// credential expired or a lookup blipped — this pass is the only thing that
// eventually reaches those, so a deployment where it stops running is one where
// posts quietly stay invisible.
//
// Nothing here fails the process: a pass that could not read the backlog is
// logged and the next tick tries again, because the reason a backlog is
// unreadable is almost always the database being briefly unavailable, which the
// rest of the AppView is already reporting.
func startAcceptanceQueueJob(ctx context.Context, wg *sync.WaitGroup, queue acceptanceQueuePass, interval time.Duration) {
	if queue == nil || interval <= 0 {
		return
	}

	runTicker(ctx, wg, "acceptance-queue", interval, func(ctx context.Context) {
		report, err := queue.RunPass(ctx)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				slog.Error("acceptance queue pass failed", "error", err)
			}
			return
		}

		// Deferrals and failures are reported apart because they mean opposite
		// things to whoever is deciding whether to page: a pass that defers
		// everything is usually credentials and will clear, while a pass that
		// FAILS everything is a bug. A quiet pass logs nothing, which is the
		// common case on an instance that hosts no communities.
		if report.Processed > 0 || report.Failed > 0 {
			slog.Info("acceptance queue pass completed",
				"listed", report.Listed,
				"processed", report.Processed,
				"settled", report.Settled,
				"deferred", report.Deferred,
				"failed", report.Failed,
			)
		}
	})
}

// startAggregatorTokenRefreshJob proactively refreshes aggregator OAuth tokens
// before they expire.
//
// This complements the on-demand refresh inside APIKeyService (which uses a
// much shorter buffer): without it, an aggregator that goes idle long enough
// for its token to expire would find its next request rejected rather than
// transparently refreshed.
func startAggregatorTokenRefreshJob(ctx context.Context, wg *sync.WaitGroup, refresher expiringTokenRefresher) {
	cycleCount := 0
	runTicker(ctx, wg, "aggregator-token-refresh", tokenRefreshInterval, func(ctx context.Context) {
		cycleCount++

		refreshed, errs := refresher.RefreshExpiringTokens(ctx, aggregators.TokenRefreshWindow)

		// Cancellation during shutdown is not a failure. Logging it at ERROR
		// meant every clean deploy produced error-rate noise.
		reportable := errs[:0:0]
		for _, err := range errs {
			if !errors.Is(err, context.Canceled) {
				reportable = append(reportable, err)
			}
		}

		switch {
		case len(reportable) > 0:
			slog.Warn("aggregator token refresh completed with errors",
				"refreshed", refreshed,
				"failed", len(reportable),
			)
			for _, err := range reportable {
				slog.Error("aggregator token refresh error", "error", err)
			}
		case refreshed > 0:
			slog.Info("aggregator token refresh completed", "refreshed", refreshed)
		case cycleCount%tokenRefreshHeartbeatCycles == 0:
			slog.Info("aggregator token refresh heartbeat: running, no tokens needed refresh",
				"cycles_completed", cycleCount,
			)
		}
	})
}
