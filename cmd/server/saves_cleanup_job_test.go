package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type savesCleanerFake struct {
	called       chan struct{}
	once         sync.Once
	abandonAfter time.Duration
	err          error
}

func (f *savesCleanerFake) CleanupExpiredSavesAuthorizations(_ context.Context, abandonAfter time.Duration) (int64, error) {
	f.once.Do(func() {
		f.abandonAfter = abandonAfter
		close(f.called)
	})
	return 0, f.err
}

// The saves cleanup sweeps on start with a request age past the start
// lifetime, and logs a sweep failure.
func TestStartSavesAuthorizationCleanupJob(t *testing.T) {
	var logged bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	cleaner := &savesCleanerFake{called: make(chan struct{}), err: errors.New("saves sweep exploded")}
	ctx, cancel := context.WithCancel(context.Background())
	var waitGroup sync.WaitGroup
	startSavesAuthorizationCleanupJob(ctx, &waitGroup, cleaner)
	select {
	case <-cleaner.called:
	case <-time.After(5 * time.Second):
		t.Fatal("the saves sweep did not run in the first cycle")
	}
	cancel()
	waitGroup.Wait()

	require.Equal(t, savesAbandonedRequestAge, cleaner.abandonAfter)
	require.Greater(t, savesAbandonedRequestAge, 10*time.Minute, "only requests older than a start's lifetime are abandoned")
	require.NotContains(t, logged.String(), "saves sweep exploded")
	require.Contains(t, logged.String(), `"operation":"saves_cleanup"`)
	require.Contains(t, logged.String(), `"category":"store"`)
}
