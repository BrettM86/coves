package spaces

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"Coves/internal/core/saves"

	js "github.com/bluesky-social/jetstream-spaces/jetstream"
	"github.com/bluesky-social/jetstream-spaces/jetstream/segment"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivateStreamStalledPlan(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 13*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/xrpc/network.bsky.jetstream.spaces.getStatus" {
			_, _ = io.WriteString(w, `{"archiveId":"first"}`)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"private-canary":`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	alerts := 0
	stream := Stream{Cursor: func(context.Context, string) (uint64, error) { return 0, nil }, Consumer: saves.Consumer{Alert: func() { alerts++ }}}
	stream.Run(ctx, server.URL)
	require.NoError(t, ctx.Err())
	require.Equal(t, 1, alerts)
}

func TestPrivateStreamMixedBlock(t *testing.T) {
	const owner = "did:web:example.org"
	const space = "at:space/" + owner + "/social.coves.feed.saves/self"
	for _, mode := range []string{"malformed", "clean", "segment", "plan", "upgrade"} {
		malformed := mode == "malformed"
		path := filepath.Join(t.TempDir(), "seg_0000000000.jss")
		writer, err := segment.New(segment.Config{Path: path, MaxEventsPerBlock: 4, FormatVersion: segment.FormatVersion2})
		require.NoError(t, err)
		for i := uint64(1); i <= 3; i++ {
			row := segment.Event{Seq: i, WitnessedAt: 1712102400000000, DID: owner, Space: space, Kind: segment.KindDelete, Collection: "social.coves.feed.bookmark", Rkey: "3l2rf77f6ww22", Rev: "3l2rf77f6ww22"}
			if i == 2 {
				if !malformed {
					continue
				}
				row.Kind, row.Payload = segment.KindCreate, []byte{0xa1, 0x61, 'a', 0x63, 0xed, 0xa0, 0xbc}
			}
			_, err = writer.Append(row)
			require.NoError(t, err)
		}
		_, err = writer.Seal()
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		var cursor uint64
		alerts := 0
		var plans, upgrades atomic.Int32
		admissions := 0
		stream := Stream{Cursor: func(context.Context, string) (uint64, error) {
			admissions++
			return cursor, nil
		}, Consumer: saves.Consumer{
			Verify: func(context.Context, string) (saves.GrantWork, string, error) {
				return saves.GrantWork{Origin: "local", OwnerDID: owner, Generation: 1, Incarnation: "one", GrantSessionID: "grant"}, "com.atproto.personalspace.policy", nil
			},
			Apply: func(_ context.Context, _ string, _ saves.GrantWork, c saves.Change) (string, error) {
				cursor = c.Cursor
				return "", nil
			}, Alert: func() { alerts++ },
		}}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/xrpc/network.bsky.jetstream.spaces.getStatus":
				_, _ = io.WriteString(w, `{"archiveId":"first"}`)
			case "/xrpc/network.bsky.jetstream.spaces.planSnapshot":
				n := plans.Add(1)
				if mode == "plan" && n == 2 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if (mode == "plan" || mode == "upgrade") && n > 1 {
					body, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(body), `"afterSeq":3`) {
						t.Errorf("%s: did not resume committed checkpoint: %s", mode, body)
					}
					_, _ = io.WriteString(w, `{"plannedThroughSeq":3,"sealedTipSeq":3,"segments":[],"stats":{"segmentsExamined":0,"segmentsMatched":0,"blocksMatched":0,"entries":0}}`)
					return
				}
				plan := `{"plannedThroughSeq":3,"sealedTipSeq":3,"segments":[{"name":"seg_0000000000.jss","index":0,"checksum":"aaaaaaaaaaaaaaaa","formatVersion":2,"minSeq":1,"maxSeq":3,"mode":"segment"}],"stats":{"segmentsExamined":1,"segmentsMatched":1,"blocksMatched":1,"entries":1}}`
				if mode == "plan" {
					plan = strings.Replace(plan, `:3,"sealedTipSeq":3`, `:128,"sealedTipSeq":128`, 1)
				}
				_, _ = io.WriteString(w, plan)
			case "/xrpc/network.bsky.jetstream.spaces.getSegment":
				if mode == "segment" && plans.Load() == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Jetstream-Format-Version", "2")
				http.ServeFile(w, r, path)
			default:
				if mode == "upgrade" && upgrades.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				cancel()
			}
		}))
		stream.Run(ctx, server.URL)
		if malformed {
			stream.Run(ctx, server.URL)
		}
		ended := ctx.Err()
		cancel()
		server.Close()
		if malformed {
			require.Zero(t, cursor)
			require.Equal(t, 2, alerts)
		} else {
			require.Equal(t, uint64(3), cursor)
			if mode != "clean" {
				assert.Equal(t, 2, admissions, mode)
				assert.Zero(t, alerts, mode)
				assert.Equal(t, context.Canceled, ended, mode)
			}
		}
	}
}

func TestPrivateStreamEnvelope(t *testing.T) {
	e := js.Event{DID: "did:web:example.org", Seq: 7, Kind: js.KindSync, Sync: &js.Sync{DID: "did:web:other.org"}}
	_, ok := decode(e, 7)
	require.False(t, ok)
	e.Sync.DID = e.DID
	frame, ok := decode(e, 7)
	require.True(t, ok)
	require.Equal(t, "sync", frame.Operation)
	e.Kind, e.Sync = js.KindCommit, nil
	// Canonical empty DAG-CBOR map, with its CID. Content validation is
	// separate: only a trusted envelope can retire an invalid replacement.
	e.Commit = &js.Commit{Operation: js.OpCreate, RecordCBOR: []byte{0xa0}, CID: "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"}
	_, ok = decode(e, 7)
	require.True(t, ok)
	e.Commit.RecordCBOR = []byte{0x80}
	_, ok = decode(e, 7)
	require.False(t, ok)
}
