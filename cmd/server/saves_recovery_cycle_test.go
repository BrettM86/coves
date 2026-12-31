package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/atproto/spaces"
	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/jetstream-spaces/jetstream/segment"
	"github.com/stretchr/testify/require"
)

// CIDv1 of the canonical DAG-CBOR bookmark returned by the fresh inventory.
const freshBookmarkCID = "bafyreigqys5wrhca65o2mexwypmps6rft2fayr4gp43v2mk2smzhwqa4sy"

type recoverySourceStub struct {
	streamStub
	cancel        context.CancelFunc
	mode          string
	result        string
	scrapes       atomic.Int32
	imported      []saves.Frame
	inventory     saves.InventoryProgress
	passes        int
	beforeRequest func(*http.Request) error
}

func (s *recoverySourceStub) CompleteSavesImport(_ context.Context, _ oauth.SavesRecovery, records []saves.Frame) error {
	s.result = "published"
	s.imported = records
	return nil
}

func (s *recoverySourceStub) SavesStreamCursor(ctx context.Context, id string) (uint64, error) {
	if s.mode == "slow progress" && s.scrapes.Load() >= 13 {
		return 9, nil
	}
	return s.streamStub.SavesStreamCursor(ctx, id)
}

func (s *recoverySourceStub) ScheduleSavesRecovery(context.Context) error { return nil }
func (s *recoverySourceStub) PendingSavesRecovery(ctx context.Context) ([]oauth.SavesRecovery, error) {
	if s.mode == "no jobs" {
		s.cancel()
		return nil, nil
	}
	w, err := s.SavesStreamWork(ctx, archiveSpace)
	return []oauth.SavesRecovery{{Work: w, Archive: "first", Through: s.cursor}}, err
}

func (s *recoverySourceStub) CompleteSavesRecovery(_ context.Context, _ oauth.SavesRecovery, _ uint64, _ []saves.Frame) error {
	s.result = "published"
	s.cancel()
	return nil
}

func (s *recoverySourceStub) LoadSavesRecovery(_ context.Context, job *oauth.SavesRecovery) error {
	job.Inventory = s.inventory
	return nil
}

func (*recoverySourceStub) StageSavesRecovery(ctx context.Context, j *oauth.SavesRecovery, through uint64, frames []saves.Frame) error {
	return j.Shadow.Fold(ctx, j.Work, j.Archive, through, frames, nil)
}

func (s *recoverySourceStub) RetrySavesRecovery(ctx context.Context, _ oauth.SavesRecovery, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.result = "retry"
	if errors.Is(cause, saves.ErrInactive) {
		s.result = "hide"
	}
	if errors.Is(cause, saves.ErrWaiting) {
		s.result = "wait"
	}
	s.cancel()
	return nil
}

func (s *recoverySourceStub) WithSavesInventory(ctx context.Context, work saves.GrantWork, op func(context.Context, string, oauth.SavesResourceRequest) error) error {
	return op(ctx, "https://provider.test", func(r *http.Request) (*http.Response, error) {
		if s.beforeRequest != nil {
			if err := s.beforeRequest(r); err != nil {
				return nil, err
			}
		}
		body := `{"space":"` + saves.SpaceURI(work.OwnerDID) + `","policy":{"$type":"com.atproto.personalspace.policy"}}`
		switch r.URL.Path {
		case "/xrpc/com.atproto.server.getSession":
			body = `{"did":"` + work.OwnerDID.String() + `","active":true}`
			if s.mode == "inactive" || s.mode == "cancel inactive" {
				body = `{"did":"` + archiveOwner + `","active":false}`
				if s.mode == "cancel inactive" {
					defer s.cancel()
				}
			}
		case "/xrpc/com.atproto.space.listRecords":
			body = `{"records":[]}`
			if s.mode == "large" || s.mode == "large changed" {
				start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
				end := min(start+100, 3101)
				if s.mode == "large changed" && s.passes == 1 {
					end = min(end, 3100)
				}
				var rows []string
				for i := start; i < end; i++ {
					key := syntax.NewTID(1720000000000000+int64(i), 1).String()
					rows = append(rows, `{"rkey":"`+key+`","collection":"social.coves.feed.bookmark","cid":"`+freshBookmarkCID+`","value":{"$type":"social.coves.feed.bookmark","subject":"at://did:web:posts.example/social.coves.community.postv2/post","createdAt":"2024-04-02T01:02:03Z"}}`)
				}
				if len(rows) == 0 {
					s.passes++
				} else {
					body = fmt.Sprintf(`{"cursor":"%d","records":[%s]}`, end, strings.Join(rows, ","))
				}
			}
			if (s.mode == "fresh import" || s.mode == "mismatched CID") && r.URL.Query().Get("cursor") == "" && r.URL.Query().Get("excludeValues") != "true" {
				cid := freshBookmarkCID
				if s.mode == "mismatched CID" {
					cid = "bafyreigj3fwnwjuzr35k2kuzmb5dixxczrzjhqkr5srlqplsh6gq3bj3si"
				}
				body = `{"cursor":"next","records":[{"rkey":"3l2rf77f6ww23","collection":"social.coves.feed.bookmark","cid":"` + cid + `",` +
					`"value":{"$type":"social.coves.feed.bookmark","subject":"at://did:web:posts.example/social.coves.community.postv2/post","createdAt":"2024-04-02T01:02:03Z"}}]}`
			}
			if s.mode == "paginated" {
				body = `{"cursor":"next","records":[{"rkey":"3l2rf77f6ww23","collection":"social.coves.feed.bookmark","cid":"bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"}]}`
				if r.URL.Query().Get("cursor") == "next" {
					body = `{"records":[{"rkey":"3l2rf77f6ww24","collection":"social.coves.feed.bookmark","cid":"bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"}]}`
				}
			}
			if s.mode == "missing bookmark" {
				body = `{"records":[{"rkey":"3l2rf77f6ww22","collection":"social.coves.feed.bookmark","cid":"bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"}]}`
			}
			if s.mode == "truncated" {
				body = `{"records":[],"cursor":"stuck"}`
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
}

func TestSavesFreshImportWorker(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &recoverySourceStub{mode: "fresh import", cancel: cancel}
	w, err := s.SavesStreamWork(ctx, archiveSpace)
	require.NoError(t, err)
	w.Generation = 2
	job := oauth.SavesRecovery{Work: w, Archive: "first", Through: 8, FreshImport: true}
	// No replay is available to supply or corroborate the record.
	require.NoError(t, recoverScope(ctx, s, spaces.Replay{}, &job))
	require.Len(t, s.imported, 1)
	r := s.imported[0]
	require.Equal(t, archiveSpace, r.Space)
	require.Equal(t, archiveOwner, r.Writer)
	require.Equal(t, "3l2rf77f6ww23", r.Key)
	require.Equal(t, freshBookmarkCID, r.CID)
	require.Equal(t, "at://did:web:posts.example/social.coves.community.postv2/post", r.Record["subject"])
	require.Equal(t, "2024-04-02T01:02:03Z", r.Record["createdAt"])
}

func TestSavesFreshImportWorkerSlowProvider(t *testing.T) {
	t.Run("uniform", func(t *testing.T) { checkSlowImport(t, 5500*time.Millisecond, 5500*time.Millisecond) })
	t.Run("slow probes", func(t *testing.T) { checkSlowImport(t, 2*time.Second, 12*time.Second) })
}

func checkSlowImport(t *testing.T, page, probe time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		s := &recoverySourceStub{mode: "fresh import"}
		w, err := s.SavesStreamWork(t.Context(), archiveSpace)
		require.NoError(t, err)
		w.Generation = 2
		// All six requests fit the OAuth client's individual timeout, but
		// the two checks together don't fit after four list requests.
		var spaceChecked, sessionChecked bool
		s.beforeRequest = func(r *http.Request) error {
			delay := probe
			if r.URL.Path == "/xrpc/com.atproto.space.listRecords" {
				delay = page
			}
			select {
			case <-r.Context().Done():
				return r.Context().Err()
			case <-time.After(delay):
			}
			switch r.URL.Path {
			case "/xrpc/com.atproto.space.getSpace":
				spaceChecked = true
			case "/xrpc/com.atproto.server.getSession":
				sessionChecked = true
			}
			return nil
		}
		for range 3 {
			job := oauth.SavesRecovery{Work: w, Archive: "first", Through: 8, FreshImport: true}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			err = recoverScope(ctx, s, spaces.Replay{}, &job)
			cancel()
			if err == nil {
				require.True(t, spaceChecked && sessionChecked)
				require.Len(t, s.imported, 1)
				require.Equal(t, "3l2rf77f6ww23", s.imported[0].Key)
				return
			}
			require.ErrorIs(t, err, saves.ErrWaiting)
			require.Empty(t, s.result)
			s.inventory = job.Inventory
		}
		t.Fatal("matching inventory never reached publication")
	})
}

// Mirror the store's retry_at order, five-second delay and 150-second
// checkpoint lifetime. The real ticker and worker control all elapsed time.
type freshImportQueue struct {
	recoverySourceStub
	jobs     []oauth.SavesRecovery
	saved    map[syntax.DID]time.Time
	progress map[syntax.DID]saves.InventoryProgress
	expired  int
	changing map[syntax.DID]bool
}

func (q *freshImportQueue) PendingSavesRecovery(context.Context) ([]oauth.SavesRecovery, error) {
	var due []oauth.SavesRecovery
	for i := range q.jobs {
		job := &q.jobs[i]
		owner := job.Work.OwnerDID
		if _, checkpoint := q.progress[owner]; q.changing[owner] && checkpoint {
			// A fenced write clears the scan and sets retry_at to now,
			// behind already waiting peers (saved encodes retry_at - 5s).
			job.Through++
			delete(q.progress, owner)
			q.saved[owner] = time.Now().Add(-5 * time.Second)
		}
		if time.Since(q.saved[owner]) >= 5*time.Second {
			due = append(due, *job)
		}
	}
	slices.SortStableFunc(due, func(a, b oauth.SavesRecovery) int {
		return q.saved[a.Work.OwnerDID].Compare(q.saved[b.Work.OwnerDID])
	})
	return due, nil
}

func (q *freshImportQueue) LoadSavesRecovery(_ context.Context, job *oauth.SavesRecovery) error {
	owner := job.Work.OwnerDID
	if saved, ok := q.saved[owner]; ok {
		if time.Since(saved) < 150*time.Second {
			job.Inventory = q.progress[owner]
		} else {
			q.expired++
		}
	}
	return nil
}

func (q *freshImportQueue) RetrySavesRecovery(_ context.Context, job oauth.SavesRecovery, cause error) error {
	if !errors.Is(cause, saves.ErrWaiting) {
		q.result = cause.Error()
		q.cancel()
		return nil
	}
	q.saved[job.Work.OwnerDID] = time.Now()
	q.progress[job.Work.OwnerDID] = job.Inventory
	return nil
}

func (q *freshImportQueue) CompleteSavesImport(_ context.Context, job oauth.SavesRecovery, records []saves.Frame) error {
	if len(records) != 1 || records[0].Writer != job.Work.OwnerDID.String() {
		return errors.New("missing or wrong owner's bookmark")
	}
	q.jobs = slices.DeleteFunc(q.jobs, func(j oauth.SavesRecovery) bool { return j.Work.OwnerDID == job.Work.OwnerDID })
	if len(q.jobs) == 0 {
		q.cancel()
	}
	return nil
}

func TestSavesFreshImportWorkerHealthyPeers(t *testing.T) {
	// Exercise both completed scans and mid-scan checkpoints. Changing
	// the page reservation alone can make one batch fit by coincidence.
	t.Run("four pages", func(t *testing.T) { checkHealthyPeers(t, 5500*time.Millisecond, 10, 0) })
	t.Run("three pages", func(t *testing.T) { checkHealthyPeers(t, 7*time.Second, 10, 0) })
	t.Run("two repeatedly invalidated scans", func(t *testing.T) { checkHealthyPeers(t, 7*time.Second, 3, 2) })
}

func checkHealthyPeers(t *testing.T, delay time.Duration, peers, changing int) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
		defer cancel()
		q := &freshImportQueue{saved: make(map[syntax.DID]time.Time), progress: make(map[syntax.DID]saves.InventoryProgress)}
		q.changing = make(map[syntax.DID]bool)
		q.mode, q.cancel = "fresh import", cancel
		q.beforeRequest = func(r *http.Request) error {
			select {
			case <-r.Context().Done():
				return r.Context().Err()
			case <-time.After(delay):
				return nil
			}
		}
		for i := range peers {
			w, err := q.SavesStreamWork(ctx, archiveSpace)
			require.NoError(t, err)
			w.Generation = 2
			w.OwnerDID = syntax.DID(fmt.Sprintf("did:web:peer%d.example", i))
			q.changing[w.OwnerDID] = i < changing
			q.jobs = append(q.jobs, oauth.SavesRecovery{Work: w, Archive: "first", Through: 8, FreshImport: true})
		}
		runSavesRecovery(ctx, q, spaces.Replay{})
		require.Empty(t, q.result)
		for _, job := range q.jobs {
			require.True(t, q.changing[job.Work.OwnerDID], "%s still pending after %d expired checkpoints", job.Work.OwnerDID, q.expired)
			require.Greater(t, job.Through, uint64(9), "%s must restart repeatedly", job.Work.OwnerDID)
		}
		require.Len(t, q.jobs, changing)
	})
}

func TestSavesFreshImportWorkerContinuation(t *testing.T) {
	for _, mode := range []string{"large", "large changed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s := &recoverySourceStub{mode: mode}
			w, err := s.SavesStreamWork(ctx, archiveSpace)
			require.NoError(t, err)
			w.Generation = 2
			job := oauth.SavesRecovery{Work: w, Archive: "first", Through: 8, FreshImport: true}
			// 32 nonempty pages and a terminal empty page per pass exceed the 64-page budget.
			first := job
			err = recoverScope(ctx, s, spaces.Replay{}, &first)
			require.Equal(t, 1, s.passes)
			require.ErrorIs(t, err, saves.ErrWaiting)
			require.Empty(t, s.result)
			s.inventory = first.Inventory
			err = recoverScope(ctx, s, spaces.Replay{}, &job)
			if mode == "large changed" {
				require.ErrorIs(t, err, pds.ErrSavesDiscoveryRejected)
				require.Empty(t, s.result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 2, s.passes)
			require.Len(t, s.imported, 3101)
			for _, frame := range s.imported {
				require.Equal(t, freshBookmarkCID, frame.CID)
				require.Equal(t, "at://did:web:posts.example/social.coves.community.postv2/post", frame.Record["subject"])
			}
		})
	}
}

func TestSavesFreshImportWorkerRejectsMismatchedCID(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &recoverySourceStub{mode: "mismatched CID", cancel: cancel}
	w, err := s.SavesStreamWork(ctx, archiveSpace)
	require.NoError(t, err)
	w.Generation = 2
	job := oauth.SavesRecovery{Work: w, Archive: "first", Through: 8, FreshImport: true}
	// Both scans agree, but the CID does not identify the supplied value.
	err = recoverScope(ctx, s, spaces.Replay{}, &job)
	require.Empty(t, s.result, "must not publish even an empty inventory on mismatch")
	require.ErrorIs(t, err, pds.ErrSavesDiscoveryRejected)
}

func TestSavesRecoveryShortCycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	s := &recoverySourceStub{cancel: cancel}
	runSavesRecovery(ctx, s, spaces.Replay{})
	require.Empty(t, s.result)
}

func TestSavesRecoveryWorker(t *testing.T) {
	for _, mode := range []string{"no jobs", "paginated", "verified empty", "under replay", "missing bookmark", "inactive", "cancel inactive", "truncated", "expired", "queued pair", "stalled", "lease gap", "restarted", "missing", "stale", "wrong archive", "unbound", "reconciling", "not serving", "peer failure", "account lag", "slow progress"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "no jobs" {
				logs := withdrawalLogs(t)
				defer func() { require.Contains(t, logs.String(), `"live_cursor_lag":14`) }()
			} else {
				t.Parallel()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
			defer cancel()
			s := &recoverySourceStub{mode: mode, cancel: cancel}
			s.wake = make(chan struct{})
			s.cursor = 8
			if mode == "verified empty" || mode == "queued pair" || mode == "reconciling" || mode == "not serving" {
				s.cursor = 0
			}
			scrapes := &s.scrapes
			// Scrape zero is the cycle health sample, not part of the replay barrier.
			scrapes.Store(-1)
			debug := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/metrics" || r.Header.Get("Authorization") != "" || r.Header.Get("Cache-Control") == "" {
					t.Error("unexpected debug request")
				}
				n := scrapes.Add(1)
				next, durable, started := 9, 8, 1700000000
				if n > 1 {
					next, durable = 10, 9 // peer moved the tip; don't chase it
				}
				switch mode {
				case "no jobs":
					next, durable = 23, 19
				case "slow progress":
					next, durable = 9+int(n), 9+int(n)
				case "verified empty", "reconciling", "not serving":
					next, durable = 1, 1
				case "queued pair":
					next, durable = 3, 3
				case "stalled":
					durable = 8
				case "lease gap":
					next, durable = 4097, 4097
				case "restarted":
					started += int(n)
				case "missing":
					return
				case "stale":
					w.Header().Set("Age", "60")
				}
				_, _ = fmt.Fprintf(w, "process_start_time_seconds %d\njetstream_ingest_next_seq %d\njetstream_ingest_readable_log_durable_seq %d\n", started, next, durable)
				_, _ = fmt.Fprintf(w, "jetstream_spaces_account_recovery_active %d\n", map[bool]int{true: 1}[mode == "reconciling"])
			}))
			defer debug.Close()
			path := filepath.Join(t.TempDir(), "seg_0000000000.jss")
			if mode == "paginated" {
				writer, err := segment.New(segment.Config{Path: path, MaxEventsPerBlock: 8, FormatVersion: segment.FormatVersion2})
				require.NoError(t, err)
				for i, key := range []string{"3l2rf77f6ww22", "3l2rf77f6ww22", "3l2rf77f6ww23", "3l2rf77f6ww24"} {
					row := segment.Event{Seq: uint64(i + 1), WitnessedAt: 1712102400000000, DID: archiveOwner, Space: archiveSpace, Kind: segment.KindCreate, Collection: "social.coves.feed.bookmark", Rkey: key, Rev: "3l2rf77f6ww22", Payload: []byte{0xa0}}
					if i == 1 {
						row.Kind, row.Payload = segment.KindDelete, nil
					}
					_, err = writer.Append(row)
					require.NoError(t, err)
				}
				_, err = writer.Seal()
				require.NoError(t, err)
				require.NoError(t, writer.Close())
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/xrpc/network.bsky.jetstream.spaces.getStatus":
					header := `{"archiveId":"first","knownSpaces":2,"phase":"steady","account":{"connected":true,"receivedCursor":"7","appliedCursor":"7"},`
					if mode == "wrong archive" && scrapes.Load() > 0 {
						header = strings.Replace(header, "first", "other", 1)
					}
					if mode == "peer failure" {
						header += `"error":"other source failed",`
					}
					if mode == "account lag" {
						header = strings.Replace(header, `"appliedCursor":"7"`, `"appliedCursor":"6"`, 1)
					}
					body := header + `"sources":[{"space":"at:space/did:web:a.example/social.coves.feed.saves/self"}],"cursor":"second"}`
					if r.URL.Query().Get("cursor") == "second" {
						body = header + `"sources":[{"space":"` + archiveSpace + `","complete":true,"authorization":"authorized","credentialExpiresAt":"2099-01-01T00:00:00Z"}]}`
						if mode == "expired" {
							body = strings.Replace(body, "2099", "2001", 1)
						}
					}
					_, _ = io.WriteString(w, body)
				case "/xrpc/network.bsky.jetstream.spaces.getSegment":
					w.Header().Set("Jetstream-Format-Version", "2")
					http.ServeFile(w, r, path)
				case "/xrpc/network.bsky.jetstream.spaces.planSnapshot":
					if mode == "not serving" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					request, _ := io.ReadAll(r.Body)
					body := `{"plannedThroughSeq":8,"sealedTipSeq":8,"segments":[],"stats":{"segmentsExamined":0,"segmentsMatched":0,"blocksMatched":0,"entries":0}}`
					if s.cursor == 0 {
						body = strings.ReplaceAll(body, ":8", ":0")
					} else if string(request) == `{"beforeSeq":1}` {
						body = strings.ReplaceAll(body, ":8", ":1")
					}
					if mode == "paginated" && strings.Contains(string(request), archiveOwner) {
						body = `{"plannedThroughSeq":8,"sealedTipSeq":8,"segments":[{"name":"seg_0000000000.jss","index":0,"checksum":"aaaaaaaaaaaaaaaa","formatVersion":2,"minSeq":1,"maxSeq":4,"mode":"segment"}],"stats":{"segmentsExamined":1,"segmentsMatched":1,"blocksMatched":1,"entries":1}}`
					}
					if mode == "under replay" {
						body = strings.ReplaceAll(body, ":8", ":7")
					}
					_, _ = io.WriteString(w, body)
				default:
					<-ctx.Done()
				}
			}))
			defer srv.Close()
			var wg sync.WaitGroup
			addr := debug.Listener.Addr().String()
			if mode == "unbound" {
				addr = ""
			}
			startSavesStream(ctx, &wg, s, srv.URL, addr)
			wg.Wait()
			want := "retry"
			switch mode {
			case "no jobs":
				want = ""
			case "verified empty", "paginated", "slow progress":
				want = "published"
			case "under replay", "queued pair", "stalled", "lease gap", "restarted", "missing", "stale", "wrong archive", "unbound", "reconciling", "not serving", "account lag", "peer failure":
				want = "wait"
			default:
				require.Zero(t, scrapes.Load())
			}
			if mode == "inactive" || mode == "cancel inactive" {
				want = "hide"
			}
			require.Equal(t, want, s.result)
		})
	}
}
