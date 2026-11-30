package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"Coves/internal/config"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seenPostsRetentionSweeperFake returns results in order (0 once they run
// out), fails its first call with firstError, and runs onFirstCall during
// call 1 when set.
type seenPostsRetentionSweeperFake struct {
	calls       atomic.Int64
	results     []int64
	firstError  error
	onFirstCall func()
}

func (f *seenPostsRetentionSweeperFake) SweepExpiredSeenPosts(ctx context.Context) (int64, error) {
	call := f.calls.Add(1)
	if call == 1 && f.onFirstCall != nil {
		f.onFirstCall()
	}
	if call == 1 && f.firstError != nil {
		return 0, f.firstError
	}
	if index := int(call - 1); index < len(f.results) {
		return f.results[index], nil
	}
	return 0, nil
}

var _ seenPostsRetentionSweeper = (*seenPostsRetentionSweeperFake)(nil)

func captureSeenPostsRetentionLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	var logged bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	return &logged
}

func assertSeenPostsRetentionLogCarriesNoIdentifiers(t *testing.T, logged string) {
	t.Helper()

	assert.NotContains(t, logged, "did:", "seen-posts retention logs must never carry a viewer DID")
	assert.NotContains(t, logged, "at://", "seen-posts retention logs must never carry a post URI")
}

func TestApplication_WiresSeenPostsRetention(t *testing.T) {
	app := &application{cfg: &config.Config{}, credentialCipher: credentialciphertest.Fixed()}
	app.buildRepositories()

	require.NotNil(t, app.seenPostsRetentionSweeper, "buildRepositories must wire the seen-posts retention sweeper")
}

func TestStartSeenPostsRetentionJob_DrainsFullBatchesThenHolds(t *testing.T) {
	logged := captureSeenPostsRetentionLog(t)

	ctx, cancel := context.WithCancel(context.Background())
	var waitGroup sync.WaitGroup
	sweeper := &seenPostsRetentionSweeperFake{results: []int64{10000, 3}}
	startSeenPostsRetentionJob(ctx, &waitGroup, sweeper, time.Hour)
	t.Cleanup(func() {
		cancel()
		requireDiscoverHotCleanupJobStops(t, &waitGroup)
	})

	testkit.WaitFor(t, time.Second, func() (bool, error) {
		return sweeper.calls.Load() == 2, nil
	}, testkit.WithPollInterval(time.Millisecond),
		testkit.WithDescription("the startup cycle to sweep the full batch and then the short one"))

	testkit.Holds(t, 150*time.Millisecond, func() (bool, error) {
		return sweeper.calls.Load() == 2, nil
	}, testkit.WithPollInterval(5*time.Millisecond),
		testkit.WithDescription("the cycle to stop after the short batch until the next tick"))

	cancel()
	requireDiscoverHotCleanupJobStops(t, &waitGroup)
	assert.Regexp(t, `level=INFO .*removed=10003`, logged.String(),
		"the cycle must log the drained total at INFO")
	assertSeenPostsRetentionLogCarriesNoIdentifiers(t, logged.String())
}

func TestStartSeenPostsRetentionJob_LogsErrorAndStopsCycle(t *testing.T) {
	logged := captureSeenPostsRetentionLog(t)

	ctx, cancel := context.WithCancel(context.Background())
	var waitGroup sync.WaitGroup
	sweeper := &seenPostsRetentionSweeperFake{
		results:    []int64{0, 10000, 10000},
		firstError: errors.New("seen posts retention sentinel failure"),
	}
	startSeenPostsRetentionJob(ctx, &waitGroup, sweeper, time.Hour)
	t.Cleanup(func() {
		cancel()
		requireDiscoverHotCleanupJobStops(t, &waitGroup)
	})

	testkit.WaitFor(t, time.Second, func() (bool, error) {
		return sweeper.calls.Load() == 1, nil
	}, testkit.WithPollInterval(time.Millisecond),
		testkit.WithDescription("the startup cycle to call the sweep"))

	testkit.Holds(t, 150*time.Millisecond, func() (bool, error) {
		return sweeper.calls.Load() == 1, nil
	}, testkit.WithPollInterval(5*time.Millisecond),
		testkit.WithDescription("a failed sweep to end the cycle without another call"))

	cancel()
	requireDiscoverHotCleanupJobStops(t, &waitGroup)

	var errorRecord string
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, "seen posts retention sentinel failure") {
			errorRecord = line
			break
		}
	}
	require.NotEmpty(t, errorRecord, "an ERROR log record must carry the sweep error")
	assertSeenPostsRetentionLogCarriesNoIdentifiers(t, logged.String())
}

func TestStartSeenPostsRetentionJob_StopsCycleWhenContextEnds(t *testing.T) {
	logged := captureSeenPostsRetentionLog(t)

	ctx, cancel := context.WithCancel(context.Background())
	sweeper := &seenPostsRetentionSweeperFake{
		results:     []int64{10000, 10000},
		onFirstCall: cancel,
	}
	var waitGroup sync.WaitGroup
	// An hourly interval leaves only the startup cycle; cancelling during its
	// first call also stops the job, so the wait below means that cycle has
	// completed.
	startSeenPostsRetentionJob(ctx, &waitGroup, sweeper, time.Hour)
	t.Cleanup(cancel)
	requireDiscoverHotCleanupJobStops(t, &waitGroup)

	assert.Equal(t, int64(1), sweeper.calls.Load(),
		"a full batch returned after the context ended must not lead to another sweep call")
	assert.Regexp(t, `level=INFO msg="seen posts retention cycle stopped" .*reason="context canceled".*removed=10000`, logged.String(),
		"a cycle stopped by shutdown must log a stop record with the partial count")
	assert.NotContains(t, logged.String(), "seen posts retention sweep completed",
		"a cycle that stopped early must not be logged as completed")
	assert.NotContains(t, logged.String(), "level=ERROR", "shutdown is not a sweep failure")
	assertSeenPostsRetentionLogCarriesNoIdentifiers(t, logged.String())
}

// seenPostsRetentionOverrunSweeper returns full batches until the cycle's
// context ends, then fails with that context's error, like a sweep cut off
// mid-query by the cycle deadline.
type seenPostsRetentionOverrunSweeper struct {
	cutOff atomic.Int64
}

func (s *seenPostsRetentionOverrunSweeper) SweepExpiredSeenPosts(ctx context.Context) (int64, error) {
	select {
	case <-ctx.Done():
		s.cutOff.Add(1)
		return 0, ctx.Err()
	case <-time.After(time.Millisecond):
		return 10000, nil
	}
}

func TestStartSeenPostsRetentionJob_WarnsWhenCycleOverrunsDeadline(t *testing.T) {
	logged := captureSeenPostsRetentionLog(t)

	ctx, cancel := context.WithCancel(context.Background())
	var waitGroup sync.WaitGroup
	// A short interval is also the cycle deadline, so the endless backlog
	// runs the startup cycle out of time.
	sweeper := &seenPostsRetentionOverrunSweeper{}
	startSeenPostsRetentionJob(ctx, &waitGroup, sweeper, 50*time.Millisecond)
	t.Cleanup(func() {
		cancel()
		requireDiscoverHotCleanupJobStops(t, &waitGroup)
	})

	testkit.WaitFor(t, 2*time.Second, func() (bool, error) {
		return sweeper.cutOff.Load() >= 1, nil
	}, testkit.WithPollInterval(time.Millisecond),
		testkit.WithDescription("the cycle deadline to cut off a sweep"))
	// The log is read only after the job stops, so it is not read while
	// the job is still writing to it.
	cancel()
	requireDiscoverHotCleanupJobStops(t, &waitGroup)

	output := logged.String()
	assert.Regexp(t, `level=WARN msg="seen posts retention cycle stopped" .*reason="context deadline exceeded".*removed=[1-9][0-9]*`, output,
		"a cycle that runs out of time must log a WARN stop record with the partial count")
	assert.Regexp(t, `level=ERROR msg="seen posts retention sweep failed" .*context deadline exceeded`, output,
		"a sweep cut off by the cycle deadline must be logged as a failure")
	assert.NotContains(t, output, "seen posts retention sweep completed",
		"a cycle that stopped early must not be logged as completed")
	assertSeenPostsRetentionLogCarriesNoIdentifiers(t, output)
}

// seenPostsRetentionSecondCallFailureSweeper returns one full batch, then
// fails with a database error while the cycle's context is still live.
type seenPostsRetentionSecondCallFailureSweeper struct {
	calls atomic.Int64
}

func (s *seenPostsRetentionSecondCallFailureSweeper) SweepExpiredSeenPosts(ctx context.Context) (int64, error) {
	if s.calls.Add(1) == 1 {
		return 10000, nil
	}
	return 0, errors.New("seen posts retention sentinel database failure")
}

func TestStartSeenPostsRetentionJob_PartialDrainEndingInErrorIsNotCompleted(t *testing.T) {
	logged := captureSeenPostsRetentionLog(t)

	ctx, cancel := context.WithCancel(context.Background())
	var waitGroup sync.WaitGroup
	sweeper := &seenPostsRetentionSecondCallFailureSweeper{}
	startSeenPostsRetentionJob(ctx, &waitGroup, sweeper, time.Hour)
	t.Cleanup(func() {
		cancel()
		requireDiscoverHotCleanupJobStops(t, &waitGroup)
	})

	testkit.WaitFor(t, time.Second, func() (bool, error) {
		return sweeper.calls.Load() == 2, nil
	}, testkit.WithPollInterval(time.Millisecond),
		testkit.WithDescription("the startup cycle to sweep a full batch and then fail"))

	testkit.Holds(t, 150*time.Millisecond, func() (bool, error) {
		return sweeper.calls.Load() == 2, nil
	}, testkit.WithPollInterval(5*time.Millisecond),
		testkit.WithDescription("a failed sweep to end the cycle without another call"))

	cancel()
	requireDiscoverHotCleanupJobStops(t, &waitGroup)

	output := logged.String()
	assert.Regexp(t, `level=ERROR msg="seen posts retention sweep failed" .*seen posts retention sentinel database failure.*removed=10000`, output,
		"the ERROR record must carry the sweep error and the partial count")
	assert.NotContains(t, output, "seen posts retention sweep completed",
		"a cycle that stopped on a sweep error must not be logged as completed")
	assert.NotContains(t, output, "seen posts retention cycle stopped",
		"a sweep error with a live context is not a context stop")
	assertSeenPostsRetentionLogCarriesNoIdentifiers(t, output)
}
