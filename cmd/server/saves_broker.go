package main

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/atproto/spaces"
	"Coves/internal/atproto/spaces/worker"
)

type brokerSource interface {
	CanSignSavesDelegation() bool
	SavesDiscoveryWake() <-chan struct{}
	SavesBrokerCatalogue(context.Context) ([]string, error)
	AuthorizeSavesSpace(context.Context, string, []string, oauth.SavesDelegationFetch, func(spaces.Proof) error) error
}

func startSavesBroker(ctx context.Context, wg *sync.WaitGroup, source brokerSource, root, tokenFile string, poolCapacity int) {
	if source.SavesDiscoveryWake() == nil || (root == "" && tokenFile == "") {
		return
	}
	if !source.CanSignSavesDelegation() {
		slog.Error("private broker disabled: OAuth signing key required")
		return
	}
	if poolCapacity < 2 {
		slog.Error("private broker disabled: insufficient database pool capacity")
		return
	}
	secret, err := worker.ReadBrokerSecret(tokenFile)
	if err != nil {
		slog.Error("private broker disabled: token file unreadable or invalid")
		return
	}
	var failures atomic.Uint64
	b := spaces.Broker{
		// Leave room in both pools for ordinary OAuth and background checks.
		AuthorizationLimit: min(2, poolCapacity/2),
		List:               source.SavesBrokerCatalogue,
		Authorize: func(ctx context.Context, space string, excluded []string, send func(spaces.Proof) error) error {
			return source.AuthorizeSavesSpace(ctx, space, excluded, pds.FetchSavesDelegation, send)
		},
		Failure: func() { slog.Warn("private broker request failed", "failures_total", failures.Add(1)) },
	}
	wg.Go(func() {
		if err := b.Run(ctx, root, secret); err != nil && ctx.Err() == nil {
			slog.Error("private broker unavailable: check local configuration")
		}
	})
}
