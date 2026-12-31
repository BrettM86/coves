package spaces

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluesky-social/jetstream-spaces/jetstream/segment"

	"Coves/internal/core/saves"

	js "github.com/bluesky-social/jetstream-spaces/jetstream"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestSavesRecoveryLifecycle(t *testing.T) {
	const did = "did:web:owner.example"
	const space = "at:space/" + did + "/social.coves.feed.saves/self"
	for _, tc := range []struct {
		operation string
		event     js.Event
	}{
		{"identity", js.Event{Kind: js.KindIdentity, DID: did, Identity: &js.Identity{DID: did}}},
		{"repoRemoved", js.Event{Kind: js.KindScope, Space: space, DID: did, Scope: &js.Scope{Operation: "repoRemoved", Cause: "futureReason"}}},
		{"repoRemoved", js.Event{Kind: js.KindScope, Space: space, DID: did, Scope: &js.Scope{Operation: "repoRemoved", Cause: "authorityInventoryWithdrawn"}}},
		{"spaceDeleted", js.Event{Kind: js.KindScope, Space: space, Scope: &js.Scope{Operation: "spaceDeleted", Cause: "authenticatedAuthority"}}},
		{"accountDeleted", js.Event{Kind: js.KindAccount, DID: did, Account: &js.Account{DID: did, Status: "deleted"}}},
		{"inactive", js.Event{Kind: js.KindAccount, DID: did, Account: &js.Account{DID: did, Status: "deactivated"}}},
		{"active", js.Event{Kind: js.KindAccount, DID: did, Account: &js.Account{DID: did, Active: true}}},
		{"verify", js.Event{Kind: js.KindAccount, DID: did, Account: &js.Account{DID: did, Active: true, Status: "unexpected"}}},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			e := tc.event
			e.Seq, e.TimeUS = 7, 1712102400000000
			f, ok := decode(e, 7)
			require.True(t, ok)
			require.Equal(t, tc.operation, f.Operation)
			require.Equal(t, did, f.Writer)
			require.Equal(t, space, f.Space)
			if e.Account != nil {
				e.Account.DID = "did:web:other.example"
			} else {
				e.DID = "did:web:other.example"
			}
			_, ok = decode(e, 7)
			require.False(t, ok, "ambiguous lifecycle target")
		})
	}
}

func TestSavesLiveCursorLag(t *testing.T) {
	debug := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "jetstream_spaces_account_recovery_active 0\nprocess_start_time_seconds 1.7e+09\njetstream_ingest_next_seq 24\njetstream_ingest_readable_log_durable_seq 20\n")
	}))
	defer debug.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"plannedThroughSeq":1,"sealedTipSeq":1}`)
	}))
	defer server.Close()
	checkpoint := uint64(11)
	r := Replay{
		client: server.Client(), root: server.URL, archive: "first", debugAddr: debug.Listener.Addr().String(), admission: time.Now(),
		cursor: func(_ context.Context, archive string) (uint64, error) {
			require.Equal(t, "first", archive)
			return checkpoint, nil
		},
	}
	lag, known := r.CursorLag(t.Context())
	require.True(t, known)
	require.Equal(t, uint64(12), lag)
	checkpoint = 23
	lag, known = r.CursorLag(t.Context())
	require.True(t, known)
	require.Zero(t, lag)
	debug.Close()
	_, known = r.CursorLag(t.Context())
	require.False(t, known)
}

func TestSavesRecoveryGauges(t *testing.T) {
	const idle = "jetstream_spaces_account_recovery_active 0\n"
	const start = idle + "process_start_time_seconds 1.7e+09\n"
	const next = "jetstream_ingest_next_seq 1.234567e+06\n"
	const durable = "jetstream_ingest_readable_log_durable_seq 1e+06\n"
	require.Equal(t, writerSample{1700000000, 1234567, 1000000}, parseWriter([]byte(start+next+durable)))
	for _, text := range []string{
		strings.TrimPrefix(start, idle) + next + durable, idle + start + next + durable,
		next + durable, start + next, start + durable, start + next + next + durable,
		start + next + durable + `jetstream_ingest_next_seq{instance="other"} 1`,
		start + next + durable + "jetstream_ingest_next_seq 1 1234",
	} {
		require.Zero(t, parseWriter([]byte(text)))
	}
	for _, value := range []string{"0", "-1", "NaN", "+Inf", "1.5", "1.00000000000000001", "2e+15", "1234568", "1 1234"} {
		require.Zero(t, parseWriter([]byte(start+next+"jetstream_ingest_readable_log_durable_seq "+value)))
	}
}

func TestSavesRecoveryGap(t *testing.T) {
	for _, pending := range []bool{true, false} {
		body := `{"archiveId":"first","knownSpaces":1,"account":{"connected":true,"receivedCursor":"7","appliedCursor":"7","replayGapAt":"2026-01-01T00:00:00Z"},"sources":[{"space":"owner","complete":true,"authorization":"authorized","credentialExpiresAt":"2099-01-01T00:00:00Z"}]}`
		if pending {
			body = strings.Replace(body, `"connected"`, `"error":"reconciliation pending","connected"`, 1)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
		var e saves.RecoveryEvidence
		err := (Replay{client: srv.Client(), root: srv.URL, archive: "first"}).VerifySource(t.Context(), "owner", &e)
		srv.Close()
		require.Equal(t, pending, err != nil)
		require.Equal(t, !pending, e.SourceComplete)
	}
}

func TestSavesRecoveryPeerChurn(t *testing.T) {
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = `{"archiveId":"first","account":{"connected":true,"receivedCursor":"7","appliedCursor":"7"},`
		if r.URL.Query().Has("cursor") {
			switch pages.Add(1) {
			case 1:
				_, _ = io.WriteString(w, prefix+`"knownSpaces":3,"sources":[{"space":"peer"}]}`)
			case 2, 3, 4:
				_, _ = io.WriteString(w, prefix+`"knownSpaces":2,"sources":[]}`)
			default:
				_, _ = io.WriteString(w, prefix+`"knownSpaces":2,"sources":[{"space":"peer"}]}`)
			}
			return
		}
		_, _ = io.WriteString(w, prefix+`"knownSpaces":2,"cursor":"next","sources":[{"space":"owner","complete":true,"authorization":"authorized","credentialExpiresAt":"2099-01-01T00:00:00Z"}]}`)
	}))
	defer srv.Close()
	r := Replay{client: srv.Client(), root: srv.URL, archive: "first"}
	for range 4 {
		var e saves.RecoveryEvidence
		require.ErrorIs(t, r.VerifySource(t.Context(), "owner", &e), saves.ErrWaiting)
		require.False(t, e.SourceComplete)
	}
	var e saves.RecoveryEvidence
	require.NoError(t, r.VerifySource(t.Context(), "owner", &e))
	require.True(t, e.SourceComplete)
	require.ErrorIs(t, r.VerifySource(t.Context(), "missing", &saves.RecoveryEvidence{}), ErrUnavailable)
}

func TestSavesRecoveryQuietTail(t *testing.T) {
	const owner = "did:web:owner.example"
	const space = "at:space/" + owner + "/social.coves.feed.saves/self"
	const key = "3l2rf77f6ww22"
	const cid = "bafyreigqys5wrhca65o2mexwypmps6rft2fayr4gp43v2mk2smzhwqa4sy"
	const envelope = `{"$type":"message","payload":{"did":"` + owner + `","space":"` + space + `","time":"2024-04-02T01:02:03.000000Z","$type":"network.bsky.jetstream.subscribeEvents#`
	const reset = envelope + `sync","seq":1,"sync":{"did":"` + owner + `","rev":"3l2rf77f6ww22","seq":0,"time":"2024-04-02T01:02:03Z"}}}`
	const commit = envelope + `commit","collection":"social.coves.feed.bookmark","rkey":"` + key + `","rev":"3l2rf77f6ww22",`
	const create = commit + `"seq":2,"operation":"create","cid":"` + cid + `","record":{"$type":"social.coves.feed.bookmark","subject":"at://did:web:posts.example/social.coves.community.postv2/post","createdAt":"2024-04-02T01:02:03Z"}}}`
	const remove = commit + `"seq":3,"operation":"delete"}}`
	for _, mode := range []string{"first writer", "peer target", "delete", "missing target", "archive replaced"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			after, target := uint64(0), uint64(2)
			var prior map[string]string
			messages := []string{reset, create}
			switch mode {
			case "peer target":
				target = 3
				messages = append(messages, strings.ReplaceAll(remove, owner, "did:web:peer.example"))
			case "delete":
				after, target = 2, 3
				prior = map[string]string{key: cid}
				messages = []string{remove}
			case "missing target":
				messages = []string{reset, remove} // a later cursor cannot stand in for 2
			}
			var replaced atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/xrpc/network.bsky.jetstream.spaces.getStatus":
					if replaced.Load() {
						_, _ = io.WriteString(w, `{"archiveId":"second"}`)
						return
					}
					_, _ = io.WriteString(w, `{"archiveId":"first"}`)
				case "/xrpc/network.bsky.jetstream.spaces.planSnapshot":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"plannedThroughSeq":0,"sealedTipSeq":0,"segments":[],"stats":{"segmentsExamined":0,"segmentsMatched":0,"blocksMatched":0,"entries":0}}`)
				case "/xrpc/network.bsky.jetstream.spaces.subscribeEvents":
					if strings.Contains(req.URL.Query().Encode(), url.QueryEscape(owner)) {
						t.Error("owner-filtered subscription cannot observe a peer target")
					}
					up := websocket.Upgrader{Subprotocols: []string{"xrpc.v1.json"}}
					conn, err := up.Upgrade(w, req, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = conn.Close() }()
					replaced.Store(mode == "archive replaced")
					// An omitted cursor subscribes from tip and receives nothing.
					if req.URL.Query().Get("cursor") != strconv.FormatUint(after, 10) {
						t.Error("did not resume at the committed prefix")
						return
					}
					for _, msg := range messages {
						if conn.WriteMessage(websocket.TextMessage, []byte(msg)) != nil {
							return
						}
					}
					_, _, _ = conn.ReadMessage() // no EOF or extra write to flush the last event
				default:
					t.Errorf("unexpected archive request %s", req.URL.Path)
				}
			}))
			defer srv.Close()
			client := &http.Client{Transport: archiveTransport{&http.Transport{}, srv.Listener.Addr().String(), ctx}}
			defer client.CloseIdleConnections()
			r := Replay{client: client, root: srv.URL, archive: "first"}
			frames, e, err := r.Read(ctx, saves.GrantWork{OwnerDID: owner}, "first", target, after, prior)
			if mode == "missing target" || mode == "archive replaced" {
				require.Error(t, err)
				require.Less(t, e.Through, target)
				return
			}
			require.NoError(t, err, "a quiet, unsealed archive must replay through the committed target")
			require.NoError(t, ctx.Err())
			require.Equal(t, target, e.Through)
			if mode == "delete" {
				require.Len(t, frames, 1)
				require.Equal(t, "delete", frames[0].Operation)
				require.Equal(t, uint64(3), frames[0].Cursor)
				require.Equal(t, map[string]string{}, e.Private)
				return
			}
			require.Len(t, frames, 2)
			require.Equal(t, "sync", frames[0].Operation)
			require.Equal(t, uint64(1), frames[0].Cursor)
			require.Equal(t, "create", frames[1].Operation)
			require.Equal(t, uint64(2), frames[1].Cursor)
			require.Equal(t, map[string]string{key: cid}, e.Private)
		})
	}
}

func TestSavesRecoverySparse(t *testing.T) {
	const owner = "did:web:example.org"
	path := filepath.Join(t.TempDir(), "seg_0000000000.jss")
	writer, err := segment.New(segment.Config{Path: path, MaxEventsPerBlock: 8, FormatVersion: segment.FormatVersion2})
	require.NoError(t, err)
	for i, key := range []string{"3l2rf77f6ww22", "3l2rf77f6ww22", "3l2rf77f6ww23", "3l2rf77f6ww24", "3l2rf77f6ww25"} {
		row := segment.Event{Seq: uint64(i + 1), WitnessedAt: 1712102400000000, DID: owner, Space: saves.SpaceURI(owner), Kind: segment.KindCreate, Collection: "social.coves.feed.bookmark", Rkey: key, Rev: "3l2rf77f6ww22", Payload: []byte{0xa0}}
		if i == 1 {
			row.Kind, row.Payload = segment.KindDelete, nil
		}
		if i == 4 {
			row.DID = "did:web:other.example"
			row.Space = saves.SpaceURI("did:web:other.example")
		}
		_, err = writer.Append(row)
		require.NoError(t, err)
	}
	_, err = writer.Seal()
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	var plans atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".getStatus") {
			_, _ = io.WriteString(w, `{"archiveId":"first"}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".getSegment") {
			w.Header().Set("Jetstream-Format-Version", "2")
			http.ServeFile(w, r, path)
			return
		}
		plans.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"plannedThroughSeq":1000000,"sealedTipSeq":1000000,"segments":[{"name":"seg_0000000000.jss","index":0,"checksum":"aaaaaaaaaaaaaaaa","formatVersion":2,"minSeq":1,"maxSeq":5,"mode":"segment"}],"stats":{"segmentsExamined":1,"segmentsMatched":1,"blocksMatched":1,"entries":1}}`)
	}))
	defer srv.Close()
	frames, e, err := (Replay{client: srv.Client(), root: srv.URL, archive: "first"}).Read(t.Context(), saves.GrantWork{OwnerDID: owner}, "first", 1000000, 0, nil)
	require.NoError(t, err)
	require.Len(t, frames, 4)
	require.Equal(t, int32(1), plans.Load())
	require.Equal(t, map[string]string{"3l2rf77f6ww23": "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua", "3l2rf77f6ww24": "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"}, e.Private)
}
