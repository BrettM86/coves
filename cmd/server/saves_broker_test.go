package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/spaces"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type brokerSourceStub struct {
	discoveryStub
	signing bool
}

func (s *brokerSourceStub) CanSignSavesDelegation() bool { return s.signing }

func (*brokerSourceStub) SavesBrokerCatalogue(context.Context) ([]string, error) { return nil, nil }

func (*brokerSourceStub) AuthorizeSavesSpace(ctx context.Context, space string, _ []string, fetch oauth.SavesDelegationFetch, send func(spaces.Proof) error) error {
	token, err := fetch(ctx, "https://provider.test", "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa", func(r *http.Request) (*http.Response, error) {
		body := `{"token":"new-proof"}`
		if r.URL.Path == "/xrpc/com.atproto.space.getSpace" {
			body = `{"space":"` + space + `","policy":{"$type":"com.atproto.personalspace.policy"}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if err != nil {
		return err
	}
	return send(spaces.Proof{GrantID: "opaque", DelegationToken: token, ClientAttestation: "attestation"})
}

func TestBrokerServerLifecycle(t *testing.T) {
	const secret = "private-broker-token"
	file := t.TempDir() + "/token"
	require.NoError(t, os.WriteFile(file, []byte(secret+"\n"), 0o600))
	connections := make(chan *websocket.Conn, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer "+secret, r.Header.Get("Authorization"))
		u := websocket.Upgrader{Subprotocols: []string{"jetstreamspaces.app.v1"}}
		c, err := u.Upgrade(w, r, nil)
		if assert.NoError(t, err) {
			connections <- c
		}
	}))
	defer server.Close()
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	source := &brokerSourceStub{}
	startSavesBroker(ctx, &wg, source, server.URL, file, 5)
	wg.Wait()
	require.Empty(t, connections, "disabled authorization must not dial")
	source.wake = make(chan struct{})
	public, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	startSavesBroker(public, &wg, source, server.URL, file, 5)
	wg.Wait()
	require.Empty(t, connections, "public client must not dial")
	require.Contains(t, logs.String(), "signing key")
	source.signing = true
	startSavesBroker(ctx, &wg, source, server.URL, file, 1)
	startSavesBroker(ctx, &wg, source, "", "", 5)
	startSavesBroker(ctx, &wg, source, server.URL, file+"-missing", 5)
	wg.Wait()
	require.Empty(t, connections)
	startSavesBroker(ctx, &wg, source, server.URL, file, 5)
	next := func() *websocket.Conn {
		select {
		case c := <-connections:
			return c
		case <-ctx.Done():
			t.Fatal("no broker connection")
			return nil
		}
	}
	require.NoError(t, next().Close())
	c := next()
	defer func() { _ = c.Close() }()
	deadline, _ := ctx.Deadline()
	require.NoError(t, c.SetReadDeadline(deadline))
	const uri = "at:space/did:plc:aaaaaaaaaaaaaaaaaaaaaaaa/social.coves.feed.saves/self"
	require.NoError(t, c.WriteMessage(websocket.TextMessage, []byte(`{"id":"1","method":"getAuthorization","params":{"space":"`+uri+`"}}`)))
	_, body, err := c.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(body), `"delegationToken":"new-proof"`)
	cancel()
	stopped := make(chan struct{})
	go func() { wg.Wait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("broker outlived server")
	}
	require.NotEmpty(t, logs.String(), "missing token file should produce a safe configuration failure")
	for _, value := range []string{secret, uri, file, "new-proof"} {
		require.NotContains(t, logs.String(), value)
	}
}
