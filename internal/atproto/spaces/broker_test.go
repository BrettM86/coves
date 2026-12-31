package spaces

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBrokerPrivateControl(t *testing.T) {
	const space = "at:space/did:plc:aaaaaaaaaaaaaaaaaaaaaaaa/social.coves.feed.saves/self"
	const secret = "local-broker-canary"
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	var failures atomic.Int32
	b := Broker{
		List: func(context.Context) ([]string, error) { return []string{space}, nil },
		Authorize: func(_ context.Context, uri string, excluded []string, send func(Proof) error) error {
			assert.Equal(t, space, uri)
			if len(excluded) == 0 {
				return errors.New("upstream-body-canary: private-refresh-canary")
			}
			assert.Equal(t, []string{"old-grant"}, excluded)
			return send(Proof{GrantID: "current-grant", DelegationToken: "single-use", ClientAttestation: "signed-proof"})
		},
		Failure: func() { failures.Add(1) },
	}
	connected := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/app", r.URL.RequestURI())
		assert.Empty(t, r.Header.Get("Origin"))
		assert.Empty(t, r.Header.Get("Cookie"))
		if !assert.Equal(t, "Bearer "+secret, r.Header.Get("Authorization")) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		u := websocket.Upgrader{Subprotocols: []string{"jetstreamspaces.app.v1"}}
		c, err := u.Upgrade(w, r, nil)
		if assert.NoError(t, err) {
			connected <- c
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx, server.URL, secret) }()
	var conn *websocket.Conn
	select {
	case conn = <-connected:
	case err := <-done:
		t.Fatalf("broker exited without opening private control: %v", err)
	case <-ctx.Done():
		t.Fatal("no authenticated control connection")
	}
	defer func() { _ = conn.Close() }()
	require.Equal(t, "jetstreamspaces.app.v1", conn.Subprotocol())
	deadline, _ := ctx.Deadline()
	require.NoError(t, conn.SetReadDeadline(deadline))
	exchange := func(request string) string {
		t.Helper()
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(request)))
		kind, data, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, websocket.TextMessage, kind)
		return string(data)
	}
	list := exchange(`{"id":"1","method":"listManagedSpaces","params":{}}`)
	var snapshot struct {
		ID     string
		Result struct {
			Spaces   []string
			Revision string
		}
	}
	require.NoError(t, json.Unmarshal([]byte(list), &snapshot))
	require.Equal(t, "1", snapshot.ID)
	require.Equal(t, []string{space}, snapshot.Result.Spaces)
	require.NotEmpty(t, snapshot.Result.Revision)
	failed := exchange(`{"id":"2","method":"getAuthorization","params":{"space":"` + space + `"}}`)
	require.JSONEq(t, `{"id":"2","error":"Unavailable"}`, failed)
	result := exchange(`{"id":"3","method":"getAuthorization","params":{"space":"` + space + `","excludeGrantIds":["old-grant"]}}`)
	require.JSONEq(t, `{"id":"3","result":{"space":"`+space+`","grantId":"current-grant","delegationToken":"single-use","clientAttestation":"signed-proof"}}`, result)
	require.Positive(t, failures.Load(), "transient failures must be measurable without private labels")
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("control loop ignored cancellation")
	}
	for _, private := range []string{secret, space, "old-grant", "current-grant", "single-use", "signed-proof", "upstream-body-canary", "private-refresh-canary"} {
		assert.NotContains(t, logs.String(), private)
	}
}

func TestBrokerRequiresSecret(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unauthenticated dial") }))
	defer server.Close()
	b := Broker{List: func(context.Context) ([]string, error) { return nil, nil }, Authorize: func(context.Context, string, []string, func(Proof) error) error { return nil }, Failure: func() {}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.Error(t, b.Run(ctx, server.URL, ""))
	require.NoError(t, ctx.Err(), "reject invalid configuration before dialing")
}
