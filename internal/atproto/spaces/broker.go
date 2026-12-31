package spaces

import (
	"context"
	"errors"

	"Coves/internal/atproto/spaces/worker"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/jetstream-spaces/appclient"
)

var (
	ErrUnmanaged   = appclient.ErrSpaceNotManaged
	ErrNoGrant     = appclient.ErrNoEligibleGrant
	ErrUnavailable = appclient.ErrUnavailable
)

type Proof struct {
	GrantID, DelegationToken, ClientAttestation string
}

type Broker struct {
	AuthorizationLimit int
	List               func(context.Context) ([]string, error)
	Authorize          func(context.Context, string, []string, func(Proof) error) error
	Failure            func()
}

// Run uses only the daemon's private control connection. The SDK owns
// reconnects, request deadlines and pagination of immutable snapshots.
func (b Broker) Run(ctx context.Context, root, secret string) error {
	// The pinned SDK checks URL shape but does not enforce locality. Never
	// send the control secret through DNS or off this network namespace.
	u, err := worker.Loopback.Root(root)
	if err != nil {
		return ErrUnavailable
	}
	client, err := appclient.New(appclient.Config{SyncURL: u.String(), BrokerSecret: secret, Backend: b.backend()})
	if err != nil {
		return ErrUnavailable
	}
	return client.Run(ctx)
}

type backend struct {
	Broker
	slots chan struct{}
}

func (b Broker) backend() backend {
	return backend{Broker: b, slots: make(chan struct{}, max(1, b.AuthorizationLimit))}
}

func (b backend) ListManagedSpaces(ctx context.Context) ([]syntax.SpaceRef, error) {
	list, err := b.List(ctx)
	if err != nil {
		b.Failure()
		return nil, ErrUnavailable
	}
	refs := make([]syntax.SpaceRef, len(list))
	for i, uri := range list {
		refs[i], err = syntax.ParseSpaceRef(uri)
		if err != nil {
			b.Failure()
			return nil, ErrUnavailable
		}
	}
	return refs, nil
}

func (b backend) Authorize(ctx context.Context, req appclient.AuthorizationRequest, respond func(appclient.Authorization) error) error {
	// The same admission covers coordinated fetches and the synchronous
	// writer, which holds a separate database connection until it drains.
	select {
	case b.slots <- struct{}{}:
		defer func() { <-b.slots }()
	case <-ctx.Done():
	}
	// Both cases can be ready when a slot opens at the deadline.
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			b.Failure()
		}
		return ErrUnavailable
	}
	err := b.Broker.Authorize(ctx, req.Space.String(), req.ExcludeGrantIDs, func(p Proof) error {
		return respond(appclient.Authorization{GrantID: p.GrantID, DelegationToken: p.DelegationToken, ClientAttestation: p.ClientAttestation})
	})
	if err != nil && !errors.Is(err, ErrUnmanaged) && !errors.Is(err, ErrNoGrant) {
		b.Failure()
		return ErrUnavailable
	}
	return err
}
