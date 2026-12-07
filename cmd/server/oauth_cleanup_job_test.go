package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// oauthCleanerFake implements all three OAuth cleanup sweeps. Each sweep
// closes its channel on first call and returns its configured result.
type oauthCleanerFake struct {
	sessionsCalled, requestsCalled, codesCalled chan struct{}
	sessionsOnce, requestsOnce, codesOnce       sync.Once

	sessionsCount, requestsCount, codesCount int64
	sessionsErr, requestsErr, codesErr       error
}

func newOAuthCleanerFake() *oauthCleanerFake {
	return &oauthCleanerFake{
		sessionsCalled: make(chan struct{}),
		requestsCalled: make(chan struct{}),
		codesCalled:    make(chan struct{}),
	}
}

func (f *oauthCleanerFake) CleanupExpiredSessions(context.Context) (int64, error) {
	f.sessionsOnce.Do(func() { close(f.sessionsCalled) })
	return f.sessionsCount, f.sessionsErr
}

func (f *oauthCleanerFake) CleanupExpiredAuthRequests(context.Context) (int64, error) {
	f.requestsOnce.Do(func() { close(f.requestsCalled) })
	return f.requestsCount, f.requestsErr
}

func (f *oauthCleanerFake) CleanupExpiredMobileCodes(context.Context) (int64, error) {
	f.codesOnce.Do(func() { close(f.codesCalled) })
	return f.codesCount, f.codesErr
}

func TestStartOAuthCleanupJob_MobileCodeSweep(t *testing.T) {
	errCodes := errors.New("mobile code sweep exploded")
	errSessions := errors.New("session sweep exploded")

	tests := []struct {
		name   string
		setup  func(*oauthCleanerFake)
		verify func(t *testing.T, records []map[string]any)
	}{
		{
			name:  "B4a code sweep error is logged at ERROR and other sweeps still run",
			setup: func(f *oauthCleanerFake) { f.codesErr = errCodes },
			verify: func(t *testing.T, records []map[string]any) {
				found := false
				for _, record := range records {
					if record["level"] == "ERROR" && record["error"] == "mobile code sweep exploded" {
						found = true
					}
				}
				require.True(t, found, "expected an ERROR record carrying the code sweep error; got %v", records)
			},
		},
		{
			name:   "B4b session sweep error does not stop the code sweep",
			setup:  func(f *oauthCleanerFake) { f.sessionsErr = errSessions },
			verify: func(*testing.T, []map[string]any) {},
		},
		{
			name: "B4c wrapped context.Canceled from code sweep is not logged at ERROR",
			setup: func(f *oauthCleanerFake) {
				f.codesErr = fmt.Errorf("delete expired mobile codes: %w", context.Canceled)
			},
			verify: func(t *testing.T, records []map[string]any) {
				for _, record := range records {
					require.NotEqual(t, "ERROR", record["level"], "unexpected ERROR record: %v", record)
				}
			},
		},
		{
			name:  "B4d completion log reports removed mobile codes",
			setup: func(f *oauthCleanerFake) { f.codesCount = 2 },
			verify: func(t *testing.T, records []map[string]any) {
				var completion map[string]any
				for _, record := range records {
					if record["level"] == "INFO" && record["msg"] == "OAuth cleanup completed" {
						completion = record
					}
				}
				require.NotNil(t, completion, "expected an INFO \"OAuth cleanup completed\" record; got %v", records)
				require.Equal(t, float64(2), completion["expired_mobile_codes_removed"])
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))
			t.Cleanup(func() { slog.SetDefault(previousLogger) })

			cleaner := newOAuthCleanerFake()
			tc.setup(cleaner)

			ctx, cancel := context.WithCancel(context.Background())
			var waitGroup sync.WaitGroup
			startOAuthCleanupJob(ctx, &waitGroup, cleaner)

			waitCtx, stopWaiting := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopWaiting()
			var missing []string
			for _, sweep := range []struct {
				name   string
				called chan struct{}
			}{
				{"session sweep", cleaner.sessionsCalled},
				{"auth request sweep", cleaner.requestsCalled},
				{"code sweep", cleaner.codesCalled},
			} {
				select {
				case <-sweep.called:
				case <-waitCtx.Done():
					missing = append(missing, sweep.name)
				}
			}
			cancel()
			waitGroup.Wait()

			for _, name := range missing {
				t.Errorf("%s not called in the first cycle", name)
			}
			if len(missing) > 0 {
				t.FailNow()
			}

			var records []map[string]any
			for _, line := range strings.Split(strings.TrimSpace(logged.String()), "\n") {
				if line == "" {
					continue
				}
				var record map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &record))
				records = append(records, record)
			}
			tc.verify(t, records)
		})
	}
}
