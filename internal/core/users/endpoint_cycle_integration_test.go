//go:build integration

package users_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/identity"
	"Coves/internal/atproto/jetstream"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"
)

// Stop at the first document request, before a handle lookup can cover up
// late publication of the discovery claim. The answer is already fixed.
type heldDocument struct {
	*scriptedIdentityResolver
	entered, release chan struct{}
	once             sync.Once
}

func (h *heldDocument) ResolveDeclaredIdentity(ctx context.Context, did string) (*identity.DeclaredIdentity, error) {
	doc, err := h.scriptedIdentityResolver.ResolveDeclaredIdentity(ctx, did)
	h.once.Do(func() { close(h.entered) })
	select {
	case <-h.release:
		return doc, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func holdDocument(t *testing.T, fresh *scriptedIdentityResolver, action func(context.Context, identity.UncachedResolver) error) func() error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	h := &heldDocument{scriptedIdentityResolver: fresh, entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	var err error
	go func() { defer close(done); err = action(ctx, h) }()
	release := sync.OnceFunc(func() { close(h.release) })
	t.Cleanup(func() { cancel(); release(); <-done })
	select {
	case <-h.entered:
	case <-done:
		t.Fatalf("returned before reading the authoritative document: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return func() error { release(); <-done; return err }
}

func TestEndpointOverlap(t *testing.T) {
	for _, path := range []string{"author", "profile", "terms"} {
		for _, order := range []string{"event first", "discovery first"} {
			t.Run(path+"/"+order, func(t *testing.T) {
				r := newRefreshRace(t, nil)
				db := r.observer
				r.process(t, "endpoint-event", nil)
				var initial int64
				if path == "terms" {
					initial = seedEndpoint(t, db)
				}
				hosted := startHostedAccountPDS(t, ownerDID, nil)
				finishDiscovery := holdDocument(t, ownerResolver(ownerDID, formerHandle, formerEndpoint), func(ctx context.Context, fresh identity.UncachedResolver) error {
					service := users.NewUserService(postgres.NewUserRepository(db), fresh, hosted.URL, verifiedAccountTickets{}, "integration-admin-password", users.WithInstanceDomain("coves.social"), users.WithUncachedIdentityResolver(fresh))
					switch path {
					case "terms":
						_, err := service.CreateHostedAccount(ctx, users.CreateHostedAccountRequest{Handle: "endpoint.coves.social", Email: "endpoint@example.test", Password: "integration-password-1", AcceptedTermsVersion: users.CurrentTermsVersion, SignupTicket: "integration-signup-ticket"})
						return err
					case "profile":
						consumer := jetstream.NewUserEventConsumer(service, fresh, jetstream.WithUserUncachedIdentityResolver(fresh), jetstream.WithUserBridgeTrust(jetstream.NewBridgeTrust([]string{formerEndpoint})))
						return consumer.HandleEvent(ctx, &jetstream.JetstreamEvent{Kind: "commit", Did: ownerDID, Commit: &jetstream.CommitEvent{Operation: "create", Collection: jetstream.CovesProfileCollection, RKey: "self", Rev: testkit.TID(), CID: "profile-endpoint", Record: map[string]any{"displayName": "Old bridge"}}})
					default:
						return service.IndexHydratedAuthor(ctx, ownerDID, "", "")
					}
				})
				require.Zero(t, db.Stats().InUse, "network lookup cannot hold a SQL connection")
				event := func(ctx context.Context, fresh identity.UncachedResolver) error {
					return endpointConsumer(r.pools[0], fresh).HandleEvent(ctx, identityEvent(ownerDID, ""))
				}
				winner := ownerResolver(ownerDID, movedHandle, movedEndpoint)
				finishEvent := holdDocument(t, winner, event)
				if path == "terms" && order == "event first" {
					busy := endpointConsumer(db, ownerResolver(ownerDID, formerHandle, formerEndpoint), jetstream.WithUserIdentityRefreshLock(jetstream.NewPostgresIdentityRefreshLock(db, 200*time.Millisecond)))
					err := busy.HandleEvent(r.ctx, identityEvent(ownerDID, ""))
					require.ErrorIs(t, err, jetstream.ErrIdentityRefreshBusy)
					require.ErrorIs(t, err, jetstream.ErrUnresolvedReference)
					require.Equal(t, initial, endpointOnly(t, db, formerEndpoint))
				}
				var discoveryErr error
				if order == "event first" {
					require.NoError(t, finishEvent())
					require.False(t, userRowExists(t, db, ownerDID), "an identity event is not account creation")
					if path == "terms" {
						require.NoError(t, endpointConsumer(db, winner).HandleEvent(r.ctx, identityEvent(ownerDID, "")), "busy delivery can retry after release")
					}
					discoveryErr = finishDiscovery()
					if path == "profile" {
						require.ErrorIs(t, discoveryErr, jetstream.ErrUnresolvedReference)
						require.ErrorIs(t, discoveryErr, users.ErrIdentityChanged)
						require.False(t, userRowExists(t, db, ownerDID), "bridge admission cannot follow a move outside trust")
					} else {
						require.NoError(t, discoveryErr)
					}
				} else {
					discoveryErr = finishDiscovery()
					require.NoError(t, discoveryErr)
					ownerVersion(t, db, ownerDID, formerHandle, formerEndpoint, true)
					if err := finishEvent(); err != nil {
						require.ErrorIs(t, err, jetstream.ErrUnresolvedReference)
						require.NoError(t, event(r.ctx, winner))
					}
				}
				var version int64
				var endpoint string
				require.NoError(t, db.QueryRowContext(r.ctx, `SELECT version,pds_url FROM account_identities WHERE did=$1`, ownerDID).Scan(&version, &endpoint))
				require.Equal(t, movedEndpoint, endpoint)
				require.Greater(t, version, initial)
				if path != "profile" || order == "discovery first" {
					ownerVersion(t, db, ownerDID, movedHandle, movedEndpoint, true)
					u, err := postgres.NewUserRepository(db).GetByDID(r.ctx, ownerDID)
					require.NoError(t, err)
					require.Equal(t, movedEndpoint, u.PDSURL)
					if path == "author" {
						require.Equal(t, users.IndexSourceAuthorHydration, u.IndexSource)
					} else {
						require.Equal(t, users.IndexSourceAccount, u.IndexSource)
					}
					if path == "terms" {
						require.Equal(t, users.CurrentTermsVersion, u.TermsVersion)
						require.NotNil(t, u.TermsAcceptedAt)
					}
				}
			})
		}
	}
}

func TestEndpointClaimReclamation(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	fresh := ownerResolver(ownerDID, movedHandle, movedEndpoint)
	consumer := endpointConsumer(db, fresh)
	unknown := func() {
		t.Helper()
		require.NoError(t, consumer.HandleEvent(ctx, identityEvent(ownerDID, "")))
		require.Zero(t, fresh.documentReads+fresh.resolves)
		var count int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM account_identities WHERE did=$1`, ownerDID).Scan(&count))
		require.Zero(t, count)
		require.False(t, userRowExists(t, db, ownerDID))
	}
	unknown()
	_, err := db.ExecContext(ctx, `INSERT INTO jetstream_record_revs(record_uri,rev) VALUES($1,$2)`, "at://"+ownerDID+"/social.coves.actor.profile/self", testkit.TID())
	require.NoError(t, err)
	unknown()
	discover := func(ctx context.Context, resolver identity.UncachedResolver) error {
		return users.NewUserService(postgres.NewUserRepository(db), resolver, "", nil, "", users.WithUncachedIdentityResolver(resolver)).IndexHydratedAuthor(ctx, ownerDID, "", "")
	}
	interrupted, cancel := context.WithCancel(ctx)
	finish := holdDocument(t, ownerResolver(ownerDID, formerHandle, formerEndpoint), func(_ context.Context, resolver identity.UncachedResolver) error {
		return discover(interrupted, resolver)
	})
	cancel()
	require.Error(t, finish())
	unknown()
	const abandoned = "did:plc:abandoned"
	_, err = db.ExecContext(ctx, `INSERT INTO account_discoveries(did,expires_at) VALUES($1,now()-interval '1 minute')`, abandoned)
	require.NoError(t, err)
	old := holdDocument(t, ownerResolver(ownerDID, formerHandle, formerEndpoint), discover)
	var remaining int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM account_discoveries WHERE did=$1`, abandoned).Scan(&remaining))
	require.Zero(t, remaining, "no caller remains to release the abandoned claim")
	var expired string
	require.NoError(t, db.QueryRowContext(ctx, `UPDATE account_discoveries SET expires_at=now()-interval '1 second' WHERE did=$1 AND isfinite(expires_at) AND expires_at>now() RETURNING did`, ownerDID).Scan(&expired))
	unknown()
	replacement := holdDocument(t, ownerResolver(ownerDID, movedHandle, movedEndpoint), discover)
	_ = old() // A discarded result or a retryable error is fine, a write is not.
	require.False(t, userRowExists(t, db, ownerDID))
	var pending int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM account_identities WHERE did=$1`, ownerDID).Scan(&pending))
	require.Zero(t, pending)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM account_discoveries WHERE did=$1 AND expires_at>now()`, ownerDID).Scan(&pending))
	require.Equal(t, 1, pending, "late cleanup must not release another request's claim")
	require.NoError(t, replacement())
	ownerVersion(t, db, ownerDID, movedHandle, movedEndpoint, true)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM account_discoveries WHERE did=$1`, ownerDID).Scan(&pending))
	require.Zero(t, pending)
}
