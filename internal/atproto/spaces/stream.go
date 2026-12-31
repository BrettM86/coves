package spaces

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"Coves/internal/atproto/spaces/worker"
	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/syntax"
	js "github.com/bluesky-social/jetstream-spaces/jetstream"
	"github.com/coder/websocket"
	"github.com/ipfs/go-cid"
)

type Stream struct {
	DebugAddr string
	Cursor    func(context.Context, string) (uint64, error)
	Consumer  saves.Consumer
	Issue     func(string)
	Recover   func(context.Context, Replay)
}

type archiveTransport struct {
	*http.Transport
	host    string
	startup context.Context
}

const archiveRequestTimeout = 10 * time.Second

var errArchiveGate = errors.New("private archive temporarily gated")

type archiveBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b archiveBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

func (t archiveTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != t.host {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrUnavailable
	}
	live := strings.HasSuffix(req.URL.Path, ".subscribeEvents")
	plan := strings.HasSuffix(req.URL.Path, ".planSnapshot")
	artifact := strings.HasSuffix(req.URL.Path, ".getSegment") || strings.HasSuffix(req.URL.Path, ".getBlock")
	negotiate := live || plan || strings.HasSuffix(req.URL.Path, ".getStatus")
	// WithLiveCursor(0) omits cursor, which means tip, not archive start.
	// Preserve the SDK replay path's explicit zero on an empty sealed archive.
	if live && !req.URL.Query().Has("cursor") {
		req = req.Clone(req.Context())
		q := req.URL.Query()
		q.Set("cursor", "0")
		req.URL.RawQuery = q.Encode()
	}
	// Retry only read-only negotiation before receiving a plan or upgrading
	// the socket. Never replay a response body, event or application callback.
	// A missed broker plus daemon catch-up can span several HTTP deadlines.
	for {
		budget := archiveRequestTimeout
		if deadline, ok := t.startup.Deadline(); ok && negotiate && t.startup.Err() == nil {
			budget = min(budget, time.Until(deadline))
		}
		attempt, cancel := context.WithTimeout(req.Context(), budget)
		// coves:allow-bare-client: pinned to the validated loopback host above; no redirects or proxies
		resp, err := t.Transport.RoundTrip(req.WithContext(attempt))
		// A purge can invalidate even the first plan before any frame is applied.
		// Propagate only this request's 503, not a concurrent recovery probe.
		if err == nil && resp.StatusCode == http.StatusServiceUnavailable && (artifact || (live || plan) && t.startup.Err() != nil) {
			cancel()
			_ = resp.Body.Close()
			return nil, errArchiveGate
		}
		if !negotiate || t.startup.Err() != nil || (err == nil && resp.StatusCode != http.StatusServiceUnavailable) || (req.Body != nil && req.GetBody == nil) {
			if err != nil || resp.StatusCode == http.StatusSwitchingProtocols {
				// An upgraded socket has left net/http and must retain its writer.
				cancel()
			} else {
				resp.Body = archiveBody{resp.Body, cancel}
			}
			return resp, err
		}
		cancel()
		if resp != nil {
			_ = resp.Body.Close()
		}
		select {
		case <-t.startup.Done():
			return nil, t.startup.Err()
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(time.Second):
		}
		req = req.Clone(req.Context())
		if req.GetBody != nil {
			req.Body, err = req.GetBody()
			if err != nil {
				return nil, err
			}
		}
	}
}

// Run never surfaces transport details. Only a confirmed gate or socket interruption
// can restart admission, never a processing or checkpoint failure.
func (s Stream) Run(ctx context.Context, root string) {
	u, err := worker.Loopback.Root(root)
	if err != nil {
		s.Consumer.Alert()
		return
	}
	root = u.String()
	var archive string
	admission := time.Now()
	for s.session(ctx, root, u.Host, &archive, admission) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// LiveArchiveID checks identity only. Status cannot prove backfill is enabled.
func LiveArchiveID(ctx context.Context, root string) string {
	u, err := worker.Loopback.Root(root)
	if err != nil {
		return ""
	}
	client := archiveClient(ctx, u.Host)
	defer client.CloseIdleConnections()
	return archiveID(ctx, client, u.String())
}

func archiveClient(startup context.Context, host string) *http.Client {
	// coves:allow-bare-client: private daemon at the operator's literal loopback address only, never follow redirects
	return &http.Client{
		// coves:allow-bare-client: the loopback-only subscription must not use environment proxies
		Transport:     archiveTransport{&http.Transport{}, host, startup},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (s Stream) session(ctx context.Context, root, host string, admitted *string, admission time.Time) bool {
	startup, finish := context.WithTimeout(ctx, time.Minute)
	defer finish()
	client := archiveClient(startup, host)
	defer client.CloseIdleConnections()
	// Status is not freshness evidence. Recheck identity after PDS work,
	// immediately before the DB transaction. Operators must fence hot swaps.
	apply := s.Consumer.Apply
	s.Consumer.Apply = func(ctx context.Context, id string, w saves.GrantWork, c saves.Change) (string, error) {
		finish()
		if archiveID(ctx, client, root) != id {
			return "", ErrUnavailable
		}
		return apply(ctx, id, w, c)
	}
	if archive := archiveID(startup, client, root); archive != "" && (*admitted == "" || *admitted == archive) {
		*admitted = archive
		cursor, err := s.Cursor(startup, archive)
		if err == nil {
			if s.Recover != nil {
				worker, cancel := context.WithCancel(ctx)
				var wg sync.WaitGroup
				wg.Go(func() {
					s.Recover(worker, Replay{client: client, root: root, archive: archive, debugAddr: s.DebugAddr, admission: admission, cursor: s.Cursor})
				})
				defer wg.Wait()
				defer cancel()
			}
			return s.consume(ctx, client, root, archive, cursor)
		}
	}
	if ctx.Err() == nil {
		s.Consumer.Alert()
	}
	return false
}

// The SDK may deliver good rows on both sides of a corrupt sealed row BEFORE
// reporting its error. Drain a bounded snapshot successfully before applying
// any of it. Pure live mode stops on a too-old cursor instead of silently
// re-entering that unsafe mixed delivery path.
func (s Stream) consume(ctx context.Context, client *http.Client, root, archive string, cursor uint64) bool {
	opts := []js.Option{js.WithSpaces(), js.WithHTTPClient(client), js.WithBatchSize(1), js.WithZstdCompression(false), js.WithMaxDownloadAttempts(1)}
	stop := func() {
		if ctx.Err() == nil {
			s.Consumer.Alert()
		}
	}
	process := func(frame saves.Frame) bool {
		attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		issue, err := s.Consumer.Process(attempt, archive, frame)
		if issue != "" {
			s.Issue(issue)
		}
		return err == nil
	}
	const window = 128
	for {
		limit := cursor + window
		frames, tip, err := snapshot(ctx, root, opts, cursor, limit)
		if errors.Is(err, errArchiveGate) {
			return true
		}
		if err != nil {
			stop()
			return false
		}
		for _, frame := range frames {
			if !process(frame) {
				return false
			}
		}
		cursor = max(cursor, tip)
		if tip < limit {
			break
		}
	}
	sub, err := js.Subscribe(root, append(opts, js.WithLiveCursor(cursor))...)
	if err != nil {
		stop()
		return false
	}
	defer func() { _ = sub.Close() }()
	for batch, err := range sub.Events(ctx) {
		if errors.Is(err, errArchiveGate) {
			return true
		}
		// The pinned SDK also emits decoding errors and permanent failures.
		// Accept only its reconnect notice with a transport-level read cause.
		if err != nil && strings.HasPrefix(err.Error(), "jetstream: live tail reconnecting: read: ") &&
			(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || websocket.CloseStatus(err) == websocket.StatusGoingAway) {
			return true
		}
		if err != nil || batch == nil || len(batch.Events()) != 1 {
			break
		}
		frame, ok := decode(batch.Events()[0], batch.LastCursor())
		if !ok {
			break
		}
		if !process(frame) {
			return false
		}
	}
	stop()
	return false
}

func snapshot(ctx context.Context, root string, opts []js.Option, cursor, limit uint64) ([]saves.Frame, uint64, error) {
	sub, err := js.Subscribe(root, append(opts, js.WithAfterSeq(cursor), js.WithBeforeSeq(limit), js.WithSnapshotOnly())...)
	if err != nil {
		return nil, 0, ErrUnavailable
	}
	var frames []saves.Frame
	last := cursor
	for batch, err := range sub.Events(ctx) {
		if err != nil || batch == nil || len(batch.Events()) != 1 {
			_ = sub.Close()
			if errors.Is(err, errArchiveGate) {
				return nil, 0, errArchiveGate
			}
			return nil, 0, ErrUnavailable
		}
		frame, ok := decode(batch.Events()[0], batch.LastCursor())
		if !ok || frame.Cursor <= last || frame.Cursor > limit {
			_ = sub.Close()
			return nil, 0, ErrUnavailable
		}
		// Re-plan a dense filtered range at its scoped page boundary. The
		// abandoned subscription never supplies rows, even for staging.
		if len(frames) == 1024 {
			_ = sub.Close()
			return snapshot(ctx, root, opts, cursor, last)
		}
		frames = append(frames, frame)
		last = frame.Cursor
	}
	stats := sub.Stats()
	if sub.Close() != nil || ctx.Err() != nil || stats.Pages == 0 || stats.PlannedThrough != stats.SealedTip || stats.SealedTip > limit || (len(frames) > 0 && last > stats.SealedTip) {
		return nil, 0, ErrUnavailable
	}
	return frames, stats.SealedTip, nil
}

func archiveID(ctx context.Context, client *http.Client, root string) string {
	var status struct {
		ID string `json:"archiveId"`
	}
	if readWorkerStatus(ctx, client, root, url.Values{"limit": {"1"}}, &status) != nil || strings.TrimSpace(status.ID) == "" {
		return ""
	}
	return status.ID
}

func decode(e js.Event, cursor uint64) (saves.Frame, bool) {
	f := saves.Frame{Cursor: cursor, TimeUS: e.TimeUS, Space: e.Space, Writer: e.DID}
	if e.Seq != cursor || cursor == 0 || (e.TimeUS <= 0 && (e.Identity != nil || e.Account != nil || e.Scope != nil)) {
		return f, false
	}
	if e.Identity != nil || e.Account != nil {
		did, err := syntax.ParseDID(e.DID)
		if err != nil || e.Space != "" || e.Commit != nil || e.Sync != nil || e.Scope != nil {
			return f, false
		}
		f.Space = saves.SpaceURI(did)
		if e.Identity != nil {
			f.Operation = "identity"
			return f, e.Kind == js.KindIdentity && e.Account == nil && e.Identity.DID == e.DID
		}
		f.Operation = "inactive"
		if e.Account.Active {
			f.Operation = "active"
			if e.Account.Status != "" {
				f.Operation = "verify"
			}
		} else if e.Account.Status == "deleted" {
			f.Operation = "accountDeleted"
		}
		return f, e.Kind == js.KindAccount && e.Account.DID == e.DID
	}
	if e.Scope != nil {
		ref, err := syntax.ParseSpaceRef(e.Space)
		if err != nil || saves.SpaceURI(ref.SpaceAuthority()) != e.Space || e.Kind != js.KindScope || e.Sync != nil || e.Commit != nil {
			return f, false
		}
		f.Operation = e.Scope.Operation
		f.Writer = ref.SpaceAuthority().String()
		if f.Operation == "spaceDeleted" {
			return f, e.DID == "" && e.Scope.LastKnownRev == ""
		}
		_, err = syntax.ParseTID(e.Scope.LastKnownRev)
		return f, f.Operation == "repoRemoved" && f.Writer == e.DID && (e.Scope.LastKnownRev == "" || err == nil)
	}
	if e.Kind == js.KindSync && e.Sync != nil && e.Commit == nil && e.Sync.DID == e.DID {
		f.Operation = "sync"
		return f, true
	}
	c := e.Commit
	if e.Kind != js.KindCommit || c == nil || e.Sync != nil {
		return f, false
	}
	switch c.Operation {
	case js.OpDelete:
		if len(c.RecordCBOR) != 0 {
			return f, false
		}
	case js.OpCreate, js.OpUpdate:
		if len(c.RecordCBOR) == 0 {
			return f, false
		}
		sum, err := (cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: 0x12, MhLength: 32}).Sum(c.RecordCBOR)
		if err != nil || sum.String() != c.CID {
			return f, false
		}
	default:
		return f, false
	}
	f.Operation, f.Collection, f.Key, f.CID, f.Record = string(c.Operation), c.Collection, c.Rkey, c.CID, c.Record
	return f, true
}
