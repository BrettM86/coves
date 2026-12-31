package spaces

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bluesky-social/jetstream-spaces/appclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBrokerRequiresLiteralLoopback(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("sent secret to a hostname") }))
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, port, _ := strings.Cut(s.Listener.Addr().String(), ":")
	require.Error(t, (Broker{}).Run(ctx, "http://localhost:"+port, "private"))
	require.NoError(t, ctx.Err())
	// Even with a cancelled context locality must fail before SDK.Run.
	cancel()
	require.ErrorIs(t, (Broker{}).Run(ctx, "http://192.0.2.1:"+port, "private"), ErrUnavailable) // coves:allow-host-literal: TEST-NET, no dial
}

func TestBrokerAdmissionThroughReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := make(chan struct{}, 5) // default coordination pool
		fetch, write := make(chan struct{}), make(chan struct{})
		failures := 0
		b := Broker{AuthorizationLimit: 2, Failure: func() { failures++ }, Authorize: func(_ context.Context, _ string, _ []string, send func(Proof) error) error {
			pool <- struct{}{}
			<-fetch
			<-pool
			return send(Proof{})
		}}.backend()
		run := func(ctx context.Context) error {
			return b.Authorize(ctx, appclient.AuthorizationRequest{}, func(appclient.Authorization) error {
				<-write
				return nil
			})
		}
		done := make(chan error, 5)
		for range cap(done) {
			go func() { done <- run(t.Context()) }()
		}
		synctest.Wait()
		calls := len(pool)
		assert.Equal(t, 2, calls)
		assert.Less(t, calls, cap(pool), "ordinary OAuth needs capacity during stalled fetches")
		ctx, cancel := context.WithCancel(t.Context())
		waiter := make(chan error, 1)
		go func() { waiter <- run(ctx) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-waiter:
			assert.Error(t, err)
		default:
			t.Error("cancelled waiter stuck")
		}
		assert.Zero(t, failures, "shutdown cancellation is not a failure")
		expiring, stop := context.WithTimeout(t.Context(), 12*time.Second)
		defer stop()
		assert.ErrorIs(t, run(expiring), ErrUnavailable)
		assert.Equal(t, 1, failures)
		assert.Equal(t, calls, len(pool), "expired waiter must not fetch")
		for range calls {
			fetch <- struct{}{}
		}
		synctest.Wait()
		assert.Empty(t, pool, "stalled writes must still count against admission")
		close(write)
		close(fetch)
		for range cap(done) {
			assert.NoError(t, <-done)
		}
	})
}
