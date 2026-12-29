package jetstream

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/accountbans"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
)

// WithPostServerBanAuthority checks authors on both post and acceptance delivery.
func WithPostServerBanAuthority(authority string) PostEventConsumerOption {
	return func(c *PostEventConsumer) { c.serverBanAuthority = authority }
}

func WithCommentServerIdentity(service users.UserService) CommentEventConsumerOption {
	return func(c *CommentEventConsumer) { c.serverIdentity = service }
}

func WithVoteIdentityRefreshFailureTTL(ttl time.Duration) VoteEventConsumerOption {
	return func(c *VoteEventConsumer) { c.identityRefreshFailures.ttl = ttl }
}

func WithCommentIdentityRefreshFailureTTL(ttl time.Duration) CommentEventConsumerOption {
	return func(c *CommentEventConsumer) { c.identityRefreshFailures.ttl = ttl }
}

// HydrateServerIdentity delegates discovery and moves to the configured account owner.
func HydrateServerIdentity(ctx context.Context, service users.UserService, did string) error {
	if err := requireDIDShaped("account", did); err != nil {
		return err
	}
	if service == nil {
		return accountbans.ErrServerUnresolved
	}
	lookupCtx, cancel := context.WithTimeout(ctx, authorHydrationTimeout)
	defer cancel()
	err := service.IndexHydratedAuthor(lookupCtx, did, "", "")
	if errors.Is(err, users.ErrAccountIdentity) && lookupCtx.Err() != nil {
		return errors.Join(err, lookupCtx.Err())
	}
	return err
}

// A failed lookup spends a redrive attempt. Waiting for the first bridge
// profile uses the existing deferred retry path.
func serverBanEventError(err error) error {
	if errors.Is(err, accountbans.ErrServerLookupRequired) {
		return fmt.Errorf("%w: %w", ErrUnresolvedReference, err)
	}
	if errors.Is(err, accountbans.ErrServerUnresolved) {
		return deferRedrive(fmt.Errorf("%w: %w", ErrUnresolvedReference, err))
	}
	return err
}

// DebounceServerLookup bounds repeated subscription verification on the
// consumer lane. The repository checks committed evidence before this call.
func DebounceServerLookup(ttl time.Duration, lookup postgres.ServerIdentityLookup) postgres.ServerIdentityLookup {
	return newIdentityRefreshFailureDebounce(ttl).serverLookup(lookup)
}

func (d *identityRefreshFailureDebounce) serverLookup(lookup postgres.ServerIdentityLookup) postgres.ServerIdentityLookup {
	return func(ctx context.Context, actor string) error {
		if d.recentlyFailed(actor) {
			return deferRedrive(accountbans.ErrServerUnresolved)
		}
		err := lookup(ctx, actor)
		if ctx.Err() == nil && errors.Is(err, users.ErrAccountIdentity) && errors.Is(err, context.DeadlineExceeded) {
			d.recordFailure(actor)
		}
		return err
	}
}

func (d *identityRefreshFailureDebounce) checkServerBan(ctx context.Context, db *sql.DB, service users.UserService, authority, did string) (bool, error) {
	var lookup postgres.ServerIdentityLookup
	if service != nil {
		lookup = d.serverLookup(func(c context.Context, actor string) error { return HydrateServerIdentity(c, service, actor) })
	}
	banned, err := postgres.ServerBanWithIdentity(ctx, db, authority, did, lookup)
	return banned, serverBanEventError(err)
}

func (c *PostEventConsumer) authorServerBanned(ctx context.Context, did string) (bool, error) {
	return c.identityRefreshFailures.checkServerBan(ctx, c.db, c.userService, c.serverBanAuthority, did)
}
