package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/atproto/spaces"
	"Coves/internal/core/saves"
)

type streamSource interface {
	discoverySource
	SavesStreamWork(context.Context, string) (saves.GrantWork, error)
	SavesStreamCursor(context.Context, string) (uint64, error)
	ApplySavesChange(context.Context, string, saves.GrantWork, saves.Change) (string, error)
}

func startSavesStream(ctx context.Context, wg *sync.WaitGroup, source streamSource, root, debugAddr string) {
	if root == "" || source.SavesDiscoveryWake() == nil {
		return
	}
	verify := func(ctx context.Context, space string) (saves.GrantWork, string, error) {
		w, err := source.SavesStreamWork(ctx, space)
		if err != nil {
			return w, "", err
		}
		err = source.WithSavesGrant(ctx, w, func(ctx context.Context, host string, send oauth.SavesResourceRequest) error {
			result, err := pds.DiscoverSavesSpace(ctx, host, w.OwnerDID, send)
			if err != nil {
				return err
			}
			// The provider may already have deleted this Space while the
			// deletion event is still behind this bookmark in the stream.
			if result.Outcome == pds.SavesSpaceAbsent || result.Outcome == pds.SavesSpacesUnsupported {
				return saves.ErrScopeRetry
			}
			if result.Outcome != pds.SavesSpaceFound || result.Space.URI != space {
				return spaces.ErrUnavailable
			}
			return nil
		})
		if errors.Is(err, oauth.ErrSessionBusy) || errors.Is(err, context.DeadlineExceeded) {
			// The session wait already exhausted its lock budget. Retain only
			// trusted membership for the transactional delay, not dispatch.
			w.GrantSessionID = ""
			return w, "", saves.ErrScopeRetry
		}
		// DiscoverSavesSpace requires the exact personal policy on every call.
		if errors.Is(err, pds.ErrSavesDiscoveryRetry) {
			return w, "", saves.ErrScopeRetry
		}
		return w, "com.atproto.personalspace.policy", err
	}
	counts := make(map[string]uint64)
	lookup := source.SavesStreamWork
	if h, ok := source.(*oauth.OAuthHandler); ok {
		lookup = h.SavesLifecycleWork
	}
	stream := spaces.Stream{Cursor: source.SavesStreamCursor, Consumer: saves.Consumer{Lookup: lookup, Verify: verify, Apply: source.ApplySavesChange, Alert: func() {
		if ctx.Err() == nil {
			slog.Error("private saves stream stopped")
		}
	}}, Issue: func(code string) {
		counts[code]++
		slog.Warn("private stream rejection", "code", code, "total", counts[code])
	}}
	if recovery, ok := source.(recoverySource); ok {
		stream.DebugAddr = debugAddr
		stream.Recover = func(ctx context.Context, replay spaces.Replay) { runSavesRecovery(ctx, recovery, replay) }
	}
	wg.Go(func() { stream.Run(ctx, root) })
}
