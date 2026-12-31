package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWithdrawalStartupIsAsyncBoundedAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	started := make(chan context.Context, 1)
	returned := make(chan struct{})
	go func() {
		startSavesRevalidationJob(ctx, &wg, func(check context.Context) error {
			started <- check
			<-check.Done()
			return check.Err()
		})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("provider blocked startup")
	}
	select {
	case check := <-started:
		_, bounded := check.Deadline()
		require.True(t, bounded)
		cancel()
		select {
		case <-check.Done():
		case <-time.After(time.Second):
			t.Fatal("shutdown left revalidation running")
		}
	case <-time.After(time.Second):
		t.Fatal("startup did not initiate revalidation")
	}
	wg.Wait()
}
