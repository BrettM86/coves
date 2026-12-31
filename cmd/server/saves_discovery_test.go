package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/oauth"
)

type discoveryStub struct {
	generation int64
	wake       chan struct{}
	replies    chan *http.Response
	recorded   chan string
	started    chan context.Context
}

func (s *discoveryStub) SavesDiscoveryWake() <-chan struct{} { return s.wake }
func (s *discoveryStub) SavesDiscoveryWork(ctx context.Context) ([]oauth.SavesGrantWork, error) {
	if s.started != nil {
		s.started <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []oauth.SavesGrantWork{{OwnerDID: "did:plc:ownerownerownerownerowne", Generation: s.generation}}, nil
}

func (s *discoveryStub) WithSavesGrant(ctx context.Context, _ oauth.SavesGrantWork, op func(context.Context, string, oauth.SavesResourceRequest) error) error {
	return op(ctx, "https://provider.test", func(*http.Request) (*http.Response, error) {
		return <-s.replies, nil
	})
}

func (s *discoveryStub) RecordSavesSpace(_ context.Context, _ oauth.SavesGrantWork, space string) error {
	s.recorded <- space
	return nil
}

func TestDiscoveryWakesRespectDueTimes(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		delay  time.Duration
	}{
		{400, `{"error":"SpaceNotFound"}`, time.Minute},
		{429, ``, 2 * time.Minute},
		{400, `{"error":"InvalidRequest","message":"No service configured for com.atproto.space.getSpace"}`, 24 * time.Hour},
	} {
		t.Run(tc.body+http.StatusText(tc.status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var wg sync.WaitGroup
				s := &discoveryStub{wake: make(chan struct{}, 1), replies: make(chan *http.Response, 4)}
				for range cap(s.replies) {
					rr := httptest.NewRecorder()
					rr.WriteHeader(tc.status)
					_, _ = rr.WriteString(tc.body)
					s.replies <- rr.Result()
				}
				startSavesDiscoveryJob(ctx, &wg, s)
				synctest.Wait()
				s.wake <- struct{}{}
				synctest.Wait()
				require.Len(t, s.replies, 3)
				if tc.status == 429 {
					<-time.After(time.Minute)
					synctest.Wait()
					require.Len(t, s.replies, 2)
				}
				<-time.After(tc.delay - time.Second)
				synctest.Wait()
				remaining := len(s.replies)
				require.GreaterOrEqual(t, remaining, 2)
				<-time.After(time.Second)
				synctest.Wait()
				require.Len(t, s.replies, remaining-1)
				s.generation++
				s.wake <- struct{}{}
				synctest.Wait()
				require.Len(t, s.replies, remaining-2)
				cancel()
				wg.Wait()
			})
		})
	}
}

func TestDiscoveryJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var wg sync.WaitGroup
		s := &discoveryStub{wake: make(chan struct{}, 1), replies: make(chan *http.Response, 1), recorded: make(chan string, 1)}
		reply := func(status int, body string) {
			rr := httptest.NewRecorder()
			rr.WriteHeader(status)
			_, _ = rr.WriteString(body)
			s.replies <- rr.Result()
		}
		reply(400, `{"error":"SpaceNotFound"}`)
		startSavesDiscoveryJob(ctx, &wg, s)
		synctest.Wait()
		require.Empty(t, s.replies, "startup discovers even without a new activation")
		require.Empty(t, s.recorded)
		const uri = "at:space/did:plc:ownerownerownerownerowne/social.coves.feed.saves/self"
		reply(200, `{"space":"`+uri+`","policy":{"$type":"com.atproto.personalspace.policy"}}`)
		<-time.After(time.Minute)
		synctest.Wait()
		require.Len(t, s.recorded, 1)
		require.Equal(t, uri, <-s.recorded)
		reply(403, `{"error":"NotAuthorized"}`)
		s.wake <- struct{}{}
		synctest.Wait()
		require.Empty(t, s.replies, "activation triggers discovery before the next tick")
		require.Empty(t, s.recorded)
		s.started = make(chan context.Context, 1)
		s.wake <- struct{}{}
		synctest.Wait()
		require.Len(t, s.started, 1)
		running := <-s.started
		_, bounded := running.Deadline()
		require.True(t, bounded)
		cancel()
		wg.Wait()
		require.ErrorIs(t, running.Err(), context.Canceled)
	})
}
