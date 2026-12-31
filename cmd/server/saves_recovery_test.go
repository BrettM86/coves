package main

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type overdueFenceQueue struct{ withdrawalErasureQueue }

func (*overdueFenceQueue) OverdueSavesFences(context.Context) (int64, error) { return 7, nil }

func TestSavesRecoveryAlert(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	runSavesErasureCycle(t.Context(), &overdueFenceQueue{}, time.Now())
	require.Contains(t, logs.String(), "level=ERROR")
	require.Contains(t, logs.String(), "count=7")
}
