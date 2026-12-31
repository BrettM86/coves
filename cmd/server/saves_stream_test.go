package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	archiveOwner = "did:plc:ownerownerownerownerowne"
	archiveSpace = "at:space/" + archiveOwner + "/social.coves.feed.saves/self"
	peerOwner    = "did:web:peer.example"
	peerSpace    = "at:space/" + peerOwner + "/social.coves.feed.saves/self"
)

type streamStub struct {
	discoveryStub
	cursor              uint64
	got                 []uint64
	changes             []saves.Change
	denial, coordinated error
}

func (s *streamStub) WithSavesGrant(ctx context.Context, w oauth.SavesGrantWork, op func(context.Context, string, oauth.SavesResourceRequest) error) error {
	if w.OwnerDID == peerOwner {
		return op(ctx, "https://provider.test", func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"space":"` + peerSpace + `","policy":{"$type":"com.atproto.personalspace.policy"}}`))}, nil
		})
	}
	if errors.Is(s.denial, context.DeadlineExceeded) {
		// Grant dispatch can time out before the provider request starts.
		return s.denial
	}
	if errors.Is(s.denial, oauth.ErrSessionBusy) {
		s.denial = nil
		return oauth.ErrSessionBusy
	}
	if s.denial == nil {
		return s.discoveryStub.WithSavesGrant(ctx, w, op)
	}
	s.coordinated = op(ctx, "https://provider.test", func(*http.Request) (*http.Response, error) {
		return nil, s.denial
	})
	return s.coordinated
}

func (*streamStub) SavesStreamWork(_ context.Context, space string) (saves.GrantWork, error) {
	if space == peerSpace {
		return saves.GrantWork{OwnerDID: peerOwner, Generation: 1, Incarnation: "second", Origin: "https://example.org", GrantSessionID: "peer"}, nil
	}
	if space == "at:space/did:web:gone.example/social.coves.feed.saves/self" {
		return saves.GrantWork{OwnerDID: "did:web:gone.example", Origin: "https://example.org"}, saves.ErrFenced
	}
	return saves.GrantWork{OwnerDID: archiveOwner, Generation: 1, Incarnation: "first", Origin: "https://example.org", GrantSessionID: "grant"}, nil
}

func (s *streamStub) SavesStreamCursor(_ context.Context, id string) (uint64, error) {
	if id != "first" {
		return 0, errors.New("unexpected archive")
	}
	return s.cursor, nil
}

func (s *streamStub) ApplySavesChange(_ context.Context, _ string, _ saves.GrantWork, c saves.Change) (string, error) {
	s.got = append(s.got, c.Cursor)
	s.changes = append(s.changes, c)
	if c.Cursor == 13 {
		return "", errors.New("private-canary")
	}
	return "", nil
}

func TestPrivateStreamStartup(t *testing.T) {
	for _, mode := range []string{"disabled", "fatal", "archive replacement", "policy change", "wrong space", "transport", "cancel", "withdrawal", "malformed", "bootstrap", "late status", "denied", "refresh rejected", "empty archive", "recovery outage", "recovery deletion", "busy", "purge", "space absent", "verification deadline"} {
		t.Run(mode, func(t *testing.T) {
			queued := mode == "space absent" || mode == "verification deadline"
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(old)
			var subscribed, requested atomic.Bool
			var warming atomic.Bool
			var plans, statuses atomic.Int32
			s := &streamStub{cursor: 8}
			switch mode {
			case "verification deadline":
				s.denial = context.DeadlineExceeded
			case "busy":
				s.denial = oauth.ErrSessionBusy
			case "denied":
				s.denial = oauth.ErrSavesResourceDenied
			case "refresh rejected":
				s.denial = oauth.ErrRefreshRejected
			case "empty archive":
				s.cursor = 0
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requested.Store(true)
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/xrpc/network.bsky.jetstream.spaces.getStatus":
					if mode == "late status" && statuses.Add(1) <= 4 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if mode == "transport" {
						http.Error(w, "private-canary", http.StatusForbidden)
						return
					}
					if mode == "archive replacement" && subscribed.Load() {
						_, _ = io.WriteString(w, `{"archiveId":"replacement"}`)
						return
					}
					_, _ = io.WriteString(w, `{"archiveId":"first"}`)
				case "/xrpc/network.bsky.jetstream.spaces.planSnapshot":
					// Catalogue reconciliation retries five seconds after a missed broker.
					if mode == "bootstrap" && plans.Add(1) <= 11 {
						http.Error(w, "private-canary", http.StatusServiceUnavailable)
						return
					}
					b, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					if mode == "empty archive" {
						_, _ = io.WriteString(w, `{"plannedThroughSeq":0,"sealedTipSeq":0,"segments":[],"stats":{"segmentsExamined":0,"segmentsMatched":0,"blocksMatched":0,"entries":0}}`)
						return
					}
					assert.Contains(t, string(b), `"afterSeq":8`)
					_, _ = io.WriteString(w, `{"plannedThroughSeq":8,"sealedTipSeq":8,"segments":[],"stats":{"segmentsExamined":0,"segmentsMatched":0,"blocksMatched":0,"entries":0}}`)
				case "/xrpc/network.bsky.jetstream.spaces.subscribeEvents":
					assert.Equal(t, fmt.Sprint(s.cursor), r.URL.Query().Get("cursor"))
					if mode == "empty archive" && !warming.Swap(true) {
						http.Error(w, "private-canary", http.StatusServiceUnavailable)
						return
					}
					subscribed.Store(true)
					up := websocket.Upgrader{Subprotocols: []string{"xrpc.v1.json"}}
					conn, err := up.Upgrade(w, r, nil)
					if !assert.NoError(t, err) {
						return
					}
					defer func() { _ = conn.Close() }()
					if mode == "purge" && !warming.Swap(true) {
						return // the serving gate cancels live sockets before the marker
					}
					switch mode {
					case "cancel":
						cancel()
					case "recovery deletion":
						assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"$type":"message","payload":{"$type":"network.bsky.jetstream.subscribeEvents#scope","seq":13,"space":"`+archiveSpace+`","time":"2024-04-02T01:02:03.000000Z","operation":"spaceDeleted","cause":"authenticatedAuthority"}}`)))
					default:
						if mode == "withdrawal" || mode == "purge" {
							assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"$type":"message","payload":{"$type":"network.bsky.jetstream.subscribeEvents#scope","seq":9,"did":"did:web:gone.example","space":"at:space/did:web:gone.example/social.coves.feed.saves/self","time":"2024-04-02T01:02:03.000000Z","operation":"repoRemoved","cause":"catalogueWithdrawn","lastKnownRev":"3l2rf77f6ww22"}}`)))
						}
						if mode == "malformed" {
							assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"private-canary":`)))
						}
						for _, seq := range []int{10, 13, 16} {
							frame := fmt.Sprintf(`{"$type":"message","payload":{"$type":"network.bsky.jetstream.subscribeEvents#commit","seq":%d,"did":"%s","space":"%s","time":"2024-04-02T01:02:03.000000Z","rev":"3l2rf77f6ww22","operation":"delete","collection":"social.coves.feed.bookmark","rkey":"3l2rf77f6ww22"}}`, seq, archiveOwner, archiveSpace)
							if seq == 10 {
								frame = strings.Replace(frame, `"operation":"delete"`, `"operation":"create","cid":"bafyreigqys5wrhca65o2mexwypmps6rft2fayr4gp43v2mk2smzhwqa4sy","record":{"$type":"social.coves.feed.bookmark","subject":"at://did:web:posts.example/social.coves.community.postv2/post","createdAt":"2024-04-02T01:02:03Z"}`, 1)
							}
							if queued && seq == 13 {
								assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"$type":"message","payload":{"$type":"network.bsky.jetstream.subscribeEvents#scope","seq":11,"space":"`+archiveSpace+`","time":"2024-04-02T01:02:03.000000Z","operation":"spaceDeleted","cause":"authenticatedAuthority"}}`)))
								frame = strings.ReplaceAll(frame, archiveOwner, peerOwner)
							}
							if conn.WriteMessage(websocket.TextMessage, []byte(frame)) != nil {
								return
							}
						}
					}
					_, _, _ = conn.ReadMessage()
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			s.replies = make(chan *http.Response, 6)
			if mode != "disabled" {
				s.wake = make(chan struct{})
			}
			for i := range cap(s.replies) {
				if mode == "space absent" {
					s.replies <- &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"SpaceNotFound"}`))}
					continue
				}
				if mode == "recovery outage" || mode == "recovery deletion" {
					s.replies <- &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{"error":"private-canary"}`))}
					continue
				}
				policy := "com.atproto.personalspace.policy"
				if mode == "policy change" && i > 0 {
					policy = "private-canary"
				}
				space := archiveSpace
				if mode == "wrong space" && i > 0 {
					space = peerSpace
				}
				s.replies <- &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"space":"` + space + `","policy":{"$type":"` + policy + `"}}`))}
			}
			var wg sync.WaitGroup
			startSavesStream(ctx, &wg, s, srv.URL, "")
			wg.Wait()
			require.False(t, errors.Is(ctx.Err(), context.DeadlineExceeded))
			require.Equal(t, mode != "disabled", requested.Load())
			require.Equal(t, mode != "disabled" && mode != "transport", subscribed.Load())
			switch mode {
			case "space absent", "verification deadline":
				require.Equal(t, []uint64{10, 11, 13}, s.got)
				require.Equal(t, saves.Change{Cursor: 10, Space: archiveSpace, Writer: archiveOwner, Operation: "recover"}, s.changes[0])
				require.Equal(t, "spaceDeleted", s.changes[1].Operation)
				require.Equal(t, archiveSpace, s.changes[1].Space)
				require.Equal(t, "delete", s.changes[2].Operation)
				require.Equal(t, peerSpace, s.changes[2].Space)
			case "recovery deletion":
				require.Equal(t, []uint64{13}, s.got)
				require.Equal(t, "spaceDeleted", s.changes[0].Operation)
			case "recovery outage", "busy":
				require.Equal(t, []uint64{10, 13}, s.got)
				require.Equal(t, "recover", s.changes[0].Operation)
				require.Empty(t, s.changes[0].Subject)
			case "withdrawal", "purge":
				require.Equal(t, []uint64{9, 10, 13}, s.got)
				require.Equal(t, "fenced", s.changes[0].Issue)
			case "denied", "refresh rejected":
				require.ErrorIs(t, s.coordinated, s.denial)
				require.Empty(t, s.got)
			case "fatal", "bootstrap", "late status", "empty archive":
				require.Equal(t, []uint64{10, 13}, s.got)
				require.Equal(t, "at://did:web:posts.example/social.coves.community.postv2/post", s.changes[0].Subject)
			case "policy change", "wrong space":
				require.Equal(t, []uint64{10}, s.got)
			default:
				require.Empty(t, s.got)
			}
			require.Equal(t, mode != "disabled" && mode != "cancel", strings.Contains(logs.String(), "ERROR"))
			require.NotContains(t, logs.String(), "private-canary")
			require.NotContains(t, logs.String(), archiveOwner)
		})
	}
}
