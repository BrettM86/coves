package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"Coves/internal/core/saves"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	withdrawalErasureID    = "erasure-7f3a91e2"
	withdrawalErasureOwner = "did:plc:withdrawalerasureowner00"
	withdrawalErasureSpace = "at://did:plc:withdrawalerasureowner00/social.coves.feed.saves/self"
)

// withdrawalErasureQueue is one durable erasure whose erase fails while failing is set.
type withdrawalErasureQueue struct {
	pending  []saves.Erasure
	failing  bool
	attempts []time.Time
	now      time.Time
}

func (q *withdrawalErasureQueue) PendingSavesErasures(context.Context) ([]saves.Erasure, error) {
	return append([]saves.Erasure(nil), q.pending...), nil
}

func (q *withdrawalErasureQueue) EraseSaves(_ context.Context, erasure saves.Erasure) error {
	q.attempts = append(q.attempts, q.now)
	if q.failing {
		return errors.New("erase " + withdrawalErasureSpace + " for " + erasure.OwnerDID + " at " + erasure.Origin + ": connection reset")
	}
	q.pending = nil
	return nil
}

func (q *withdrawalErasureQueue) RetrySavesErasureAt(_ context.Context, erasure saves.Erasure, at time.Time) error {
	for i := range q.pending {
		if q.pending[i].ID == erasure.ID {
			q.pending[i].Attempts++
			q.pending[i].RetryAt = at
		}
	}
	return nil
}

func (q *withdrawalErasureQueue) cycle(now time.Time) {
	q.now = now
	runSavesErasureCycle(context.Background(), q, now)
}

type blockedErasureQueue struct {
	withdrawalErasureQueue
	second, retried bool
}

func (q *blockedErasureQueue) EraseSaves(ctx context.Context, e saves.Erasure) error {
	if e.ID == "first" {
		<-ctx.Done()
		return ctx.Err()
	}
	q.second = ctx.Err() == nil
	return ctx.Err()
}

func (q *blockedErasureQueue) RetrySavesErasureAt(ctx context.Context, e saves.Erasure, _ time.Time) error {
	q.retried = e.ID == "first" && ctx.Err() == nil
	return ctx.Err()
}

func TestWithdrawalBlockedErasure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		q := &blockedErasureQueue{}
		q.pending = []saves.Erasure{{ID: "first"}, {ID: "second"}}
		runSavesErasureCycle(ctx, q, time.Now())
		assert.True(t, q.retried)
		assert.True(t, q.second)
	})
}

func withdrawalLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logged
}

func withdrawalErasure(requested time.Time) saves.Erasure {
	return saves.Erasure{
		ID: withdrawalErasureID, OwnerDID: withdrawalErasureOwner, Origin: "https://coves.example",
		Generation: 1, RequestedAt: requested, RetryAt: requested,
	}
}

// A failed erasure is retried only once its doubling backoff has passed, and
// a successful retry leaves nothing queued.
func TestWithdrawalErasureRetriesWithBackoff(t *testing.T) {
	withdrawalLogs(t)
	start := time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC)
	queue := &withdrawalErasureQueue{pending: []saves.Erasure{withdrawalErasure(start)}, failing: true}
	steps := []struct {
		at        time.Duration
		attempted bool
	}{
		{0, true},
		{30 * time.Second, false},
		{time.Minute, true},
		{2 * time.Minute, false},
		{3 * time.Minute, true},
		{6 * time.Minute, false},
		{7 * time.Minute, true},
	}
	for _, step := range steps {
		before := len(queue.attempts)
		queue.cycle(start.Add(step.at))
		assert.Equal(t, step.attempted, len(queue.attempts) > before, "erasure attempted at +%s", step.at)
	}
	require.Len(t, queue.pending, 1, "a failed erasure stays queued")
	assert.Equal(t, 4, queue.pending[0].Attempts)
	assert.Equal(t, start.Add(15*time.Minute), queue.pending[0].RetryAt, "the fourth failure waits eight minutes")

	queue.failing = false
	queue.cycle(start.Add(15 * time.Minute))
	assert.Empty(t, queue.pending, "a successful retry finishes the erasure")
}

// Overdue alerts follow the original live (24 hours) and residual (30 days)
// deadlines even while the next retry is not due, never name the owner,
// origin, Space, queue item or underlying error, and stop once the erasure
// succeeds.
func TestWithdrawalErasureOverdueAlertsAnonymously(t *testing.T) {
	logged := withdrawalLogs(t)
	start := time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC)
	erasure := withdrawalErasure(start)
	erasure.Attempts, erasure.RetryAt = 12, start.Add(40*24*time.Hour)
	queue := &withdrawalErasureQueue{pending: []saves.Erasure{erasure}, failing: true}
	steps := []struct {
		name  string
		at    time.Duration
		alert string
	}{
		{"before the live deadline", 24*time.Hour - time.Second, ""},
		{"live deadline passed, retry not due", 24 * time.Hour, `"deadline":"live"`},
		{"residual deadline passed, retry not due", 30 * 24 * time.Hour, `"deadline":"residual"`},
	}
	var everything strings.Builder
	for _, step := range steps {
		logged.Reset()
		queue.cycle(start.Add(step.at))
		everything.WriteString(logged.String())
		assert.Empty(t, queue.attempts, "%s: no retry before it is due", step.name)
		alerts := withdrawalOverdueAlerts(logged.String())
		if step.alert == "" {
			assert.Empty(t, alerts, step.name)
			continue
		}
		require.Len(t, alerts, 1, "%s: %s", step.name, logged.String())
		assert.Contains(t, alerts[0], `"level":"ERROR"`)
		assert.Contains(t, alerts[0], `"count":1`)
		assert.Contains(t, alerts[0], step.alert)
	}

	// The retry falls due at 40 days and fails; the overdue alert remains.
	logged.Reset()
	queue.cycle(start.Add(40 * 24 * time.Hour))
	everything.WriteString(logged.String())
	require.Len(t, queue.attempts, 1, "the retry runs once due")
	assert.Len(t, withdrawalOverdueAlerts(logged.String()), 1, "the alert persists while the erasure keeps failing")

	queue.failing = false
	queue.pending[0].RetryAt = start.Add(41 * 24 * time.Hour)
	queue.cycle(start.Add(41 * 24 * time.Hour))
	require.Empty(t, queue.pending, "the retry succeeds")
	logged.Reset()
	queue.cycle(start.Add(41*24*time.Hour + time.Minute))
	everything.WriteString(logged.String())
	assert.Empty(t, withdrawalOverdueAlerts(logged.String()), "the alert clears once the erasure succeeds")

	for _, secret := range []string{withdrawalErasureID, withdrawalErasureOwner, withdrawalErasureSpace, "https://coves.example", "connection reset"} {
		assert.NotContains(t, everything.String(), secret, "erasure logs identify no owner, origin, Space, queue item or underlying error")
	}
}

// withdrawalOverdueAlerts returns the logged overdue erasure alerts.
func withdrawalOverdueAlerts(logs string) []string {
	var alerts []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, `"alert":"saves_erasure_overdue"`) {
			alerts = append(alerts, line)
		}
	}
	return alerts
}
