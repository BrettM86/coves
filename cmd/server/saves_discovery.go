package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/saves"
)

type discoverySource interface {
	saves.Catalogue
	SavesDiscoveryWake() <-chan struct{}
	WithSavesGrant(context.Context, oauth.SavesGrantWork, func(context.Context, string, oauth.SavesResourceRequest) error) error
}

func newSavesDiscovery(source discoverySource) *saves.Discovery {
	return savesDiscoveryWithGrant(source, source.WithSavesGrant)
}

func savesDiscoveryWithGrant(source saves.Catalogue, grant func(context.Context, saves.GrantWork, func(context.Context, string, oauth.SavesResourceRequest) error) error) *saves.Discovery {
	return &saves.Discovery{Catalogue: source, Lookup: func(ctx context.Context, w saves.GrantWork) (string, error) {
		var space string
		var unsupported bool
		err := grant(ctx, w, func(ctx context.Context, host string, send oauth.SavesResourceRequest) error {
			result, err := pds.DiscoverSavesSpace(ctx, host, w.OwnerDID, send)
			unsupported = result.Outcome == pds.SavesSpacesUnsupported
			if err == nil && result.Outcome == pds.SavesSpaceFound {
				space = result.Space.URI
			}
			return err
		})
		if err == nil && unsupported {
			return "", saves.ErrSpacesUnsupported
		}
		return space, err
	}}
}

func startSavesDiscoveryJob(ctx context.Context, wg *sync.WaitGroup, source discoverySource) {
	wake := source.SavesDiscoveryWake()
	if wake == nil {
		return
	}
	job := newSavesDiscovery(source)
	wg.Go(func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for ctx.Err() == nil {
			runGuarded(ctx, "saves-discovery", time.Minute, func(ctx context.Context) {
				if err := job.Run(ctx); err != nil && ctx.Err() == nil {
					slog.Warn("private Space discovery incomplete")
				}
			})
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-wake:
			}
		}
	})
}
