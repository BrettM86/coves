package spaces

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"time"

	"Coves/internal/core/saves"

	js "github.com/bluesky-social/jetstream-spaces/jetstream"
)

// Replay shares the consumer's admitted loopback transport and lifetime.
type Replay struct {
	client        *http.Client
	root, archive string
	debugAddr     string
	admission     time.Time
	cursor        func(context.Context, string) (uint64, error)
}

// Read drains sealed windows first. Only an observed event can advance an
// unsealed prefix; an idle socket is not a watermark.
func (r Replay) Read(ctx context.Context, w saves.GrantWork, archive string, target, after uint64, private map[string]string) ([]saves.Frame, saves.RecoveryEvidence, error) {
	e := saves.RecoveryEvidence{Captured: target, Through: after, Private: maps.Clone(private)}
	if e.Private == nil {
		e.Private = make(map[string]string)
	}
	if r.archive != archive || after > target {
		return nil, e, ErrUnavailable
	}
	opts := []js.Option{js.WithSpaces(), js.WithHTTPClient(r.client), js.WithBatchSize(1), js.WithZstdCompression(false), js.WithMaxDownloadAttempts(1)}
	var frames []saves.Frame
	if e.Through < target {
		limit := min(target, e.Through+1_000_000)
		batch, tip, err := snapshot(ctx, r.root, append(opts, js.WithDID(w.OwnerDID.String())), e.Through, limit)
		if err != nil || archiveID(ctx, r.client, r.root) != archive {
			return nil, e, ErrUnavailable
		}
		if tip <= after {
			batch, tip, err = r.livePage(ctx, opts, w, after, target)
			if err != nil || archiveID(ctx, r.client, r.root) != archive {
				return nil, e, ErrUnavailable
			}
		}
		for _, f := range batch {
			// Space-wide deletions bypass the SDK DID filter.
			if f.Operation == "spaceDeleted" && f.Space != saves.SpaceURI(w.OwnerDID) {
				continue
			}
			if f.Space != saves.SpaceURI(w.OwnerDID) || f.Writer != w.OwnerDID.String() {
				return nil, e, ErrUnavailable
			}
			switch f.Operation {
			case "create", "update":
				e.Private[f.Key] = f.CID
			case "delete":
				delete(e.Private, f.Key)
			case "sync", "repoRemoved":
				clear(e.Private)
			case "identity", "active", "inactive", "verify":
			default:
				return nil, e, ErrUnavailable
			}
			frames = append(frames, f)
		}
		e.Through = tip
	}
	return frames, e, nil
}

// A cold import captures the global checkpoint, which may belong to a peer.
// Observe the unfiltered cursor but retain only this owner's events.
func (r Replay) livePage(ctx context.Context, opts []js.Option, w saves.GrantWork, after, target uint64) ([]saves.Frame, uint64, error) {
	sub, err := js.Subscribe(r.root, append(opts, js.WithLiveCursor(after))...)
	if err != nil {
		return nil, 0, ErrUnavailable
	}
	defer func() { _ = sub.Close() }()
	var frames []saves.Frame
	last := after
	remaining := 1024
	for batch, err := range sub.Events(ctx) {
		if err != nil || batch == nil || len(batch.Events()) != 1 || ctx.Err() != nil {
			break
		}
		frame, ok := decode(batch.Events()[0], batch.LastCursor())
		if !ok || frame.Cursor <= last || frame.Cursor > target {
			break
		}
		if frame.Writer == w.OwnerDID.String() || frame.Space == saves.SpaceURI(w.OwnerDID) {
			frames = append(frames, frame)
		}
		last = frame.Cursor
		remaining--
		if last == target || remaining == 0 {
			return frames, last, nil
		}
	}
	return nil, 0, ErrUnavailable
}

type sourcePage struct {
	ID      string  `json:"archiveId"`
	Count   *int    `json:"knownSpaces"`
	Cursor  *string `json:"cursor"`
	Error   string  `json:"error"`
	Account struct {
		Connected bool   `json:"connected"`
		Received  string `json:"receivedCursor"`
		Applied   string `json:"appliedCursor"`
		Error     string `json:"error"`
	} `json:"account"`
	Sources []struct {
		Space         string    `json:"space"`
		Complete      bool      `json:"complete"`
		Authorization string    `json:"authorization"`
		Expires       time.Time `json:"credentialExpiresAt"`
		Error         string    `json:"error"`
	} `json:"sources"`
}

func (r Replay) status(ctx context.Context, cursor string) (sourcePage, error) {
	var page sourcePage
	q := url.Values{"limit": {"100"}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	err := readWorkerStatus(ctx, r.client, r.root, q, &page)
	return page, err
}

// VerifySource checks the exact source, not the aggregate completion count.
func (r Replay) VerifySource(ctx context.Context, space string, e *saves.RecoveryEvidence) error {
	cursor, total := "", -1
	seen := make(map[string]bool)
	var expiry time.Time
	for range 1000 {
		p, err := r.status(ctx, cursor)
		a := p.Account
		if err != nil || p.ID != r.archive || p.Count == nil || p.Sources == nil {
			return ErrUnavailable
		}
		// Shared catch-up and aggregate failures are not owner failures.
		if p.Error != "" || !a.Connected || a.Error != "" || a.Applied == "" || a.Applied != a.Received {
			return saves.ErrWaiting
		}
		if total >= 0 && total != *p.Count {
			return saves.ErrWaiting
		}
		total = *p.Count
		for _, s := range p.Sources {
			if s.Space == "" || seen[s.Space] {
				return ErrUnavailable
			}
			seen[s.Space] = true
			if s.Space == space && s.Complete && s.Authorization == "authorized" && s.Error == "" {
				expiry = s.Expires
			}
		}
		if p.Cursor == nil {
			// A peer can move across the cursor without changing the total.
			if len(seen) != total {
				return saves.ErrWaiting
			}
			if !expiry.After(time.Now()) {
				return ErrUnavailable
			}
			e.SourceComplete, e.SourceAuthorized = true, true
			return nil
		}
		if *p.Cursor == "" || *p.Cursor == cursor || len(p.Sources) == 0 {
			return ErrUnavailable
		}
		cursor = *p.Cursor
	}
	return ErrUnavailable
}
