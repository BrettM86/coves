package oauth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreerrors "Coves/internal/core/errors"
)

// ensurerCall is one call the sign-in profile record hook received.
type ensurerCall struct {
	did         string
	sessionID   string
	calledAt    time.Time
	deadline    time.Time
	hasDeadline bool
}

// recordingEnsurer records each call; when block is set it waits until the
// context it was handed ends, the way a PDS that never answers would.
type recordingEnsurer struct {
	mu    sync.Mutex
	block bool
	calls []ensurerCall
}

func (e *recordingEnsurer) ensure(ctx context.Context, did, sessionID string) {
	deadline, hasDeadline := ctx.Deadline()
	e.mu.Lock()
	e.calls = append(e.calls, ensurerCall{did: did, sessionID: sessionID, calledAt: time.Now(), deadline: deadline, hasDeadline: hasDeadline})
	e.mu.Unlock()
	if e.block {
		<-ctx.Done()
	}
}

func (e *recordingEnsurer) recorded() []ensurerCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]ensurerCall(nil), e.calls...)
}

// completeLoginWithin runs the callback and fails the test if it has not
// returned within limit.
func completeLoginWithin(t *testing.T, limit time.Duration, handler *OAuthHandler, state string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- completeLogin(t, handler, state, cookies) }()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case response := <-done:
		return response
	case <-timer.C:
		t.Fatalf("the OAuth callback did not return within %s while the profile record hook was blocked", limit)
		return nil
	}
}

func sessionCookie(response *httptest.ResponseRecorder) *http.Cookie {
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "coves_session" {
			return cookie
		}
	}
	return nil
}

func TestWebOAuth_CallbackEnsuresTheProfileRecord(t *testing.T) {
	const destination = "/c/orchids?sort=top#reply"

	t.Run("indexed sign-in hands the hook the account DID and session ID", func(t *testing.T) {
		handler, store, _, _ := newCompletionHandler(t)
		handler.userIndexer = &stubIndexer{}
		ensurer := &recordingEnsurer{}
		WithProfileRecordEnsurer(ensurer.ensure)(handler)
		started := startWebLogin(t, handler, destination)
		state := store.states[0]

		response := completeLogin(t, handler, state, started.Result().Cookies())

		require.Equal(t, http.StatusFound, response.Code, response.Body.String())
		assert.Equal(t, destination, response.Header().Get("Location"))
		require.NotNil(t, sessionCookie(response), "the login must still issue a session")
		calls := ensurer.recorded()
		require.Len(t, calls, 1, "the sign-in profile record hook must run exactly once, before the callback returns")
		assert.Equal(t, completionDID, calls[0].did)
		assert.Equal(t, state, calls[0].sessionID)
	})

	t.Run("a hook that never finishes is bounded and the login completes", func(t *testing.T) {
		handler, store, _, _ := newCompletionHandler(t)
		handler.userIndexer = &stubIndexer{}
		ensurer := &recordingEnsurer{block: true}
		WithProfileRecordEnsurer(ensurer.ensure)(handler)
		started := startWebLogin(t, handler, destination)
		state := store.states[0]

		response := completeLoginWithin(t, 10*time.Second, handler, state, started.Result().Cookies())

		require.Equal(t, http.StatusFound, response.Code, response.Body.String())
		assert.Equal(t, destination, response.Header().Get("Location"))
		require.NotNil(t, sessionCookie(response), "the login must still issue a session")
		calls := ensurer.recorded()
		require.Len(t, calls, 1, "the sign-in profile record hook must run exactly once, before the callback returns")
		require.True(t, calls[0].hasDeadline, "the hook's context must carry a deadline so a stalled PDS cannot hold the login")
		remaining := calls[0].deadline.Sub(calls[0].calledAt)
		assert.Greater(t, remaining, time.Duration(0))
		assert.LessOrEqual(t, remaining, 3500*time.Millisecond, "the hook's deadline must be about 3s away, got %s", remaining)
	})

	t.Run("no hook call when the login fails at reinstatement", func(t *testing.T) {
		handler, store, _, _ := newCompletionHandler(t)
		handler.userIndexer = &stubIndexer{err: fmt.Errorf("private restoration details: %w", coreerrors.ErrReinstateFailed)}
		ensurer := &recordingEnsurer{}
		WithProfileRecordEnsurer(ensurer.ensure)(handler)
		started := startWebLogin(t, handler, destination)

		response := completeLogin(t, handler, store.states[0], started.Result().Cookies())

		assertWebLoginError(t, response, "server_error", destination)
		assert.Empty(t, ensurer.recorded(), "a refused login must not write a profile record")
	})

	t.Run("no hook call when indexing does not run", func(t *testing.T) {
		handler, store, _, _ := newCompletionHandler(t)
		ensurer := &recordingEnsurer{}
		WithProfileRecordEnsurer(ensurer.ensure)(handler)
		started := startWebLogin(t, handler, destination)

		response := completeLogin(t, handler, store.states[0], started.Result().Cookies())

		require.Equal(t, http.StatusFound, response.Code, response.Body.String())
		assert.Empty(t, ensurer.recorded(), "the hook runs only after the identity was indexed")
	})
}
