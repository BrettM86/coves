//go:build integration

package users_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	cbor "github.com/ipfs/go-ipld-cbor"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/identity"
	"Coves/internal/atproto/jetstream"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"
)

func endpointProfile() *jetstream.JetstreamEvent {
	return &jetstream.JetstreamEvent{Kind: "commit", Did: ownerDID, Commit: &jetstream.CommitEvent{
		Operation: "update", Collection: jetstream.CovesProfileCollection, RKey: "self", Rev: testkit.TID(), CID: "profile-endpoint",
		Record: map[string]any{"displayName": "Current name"},
	}}
}

type migratedProfileResponse []byte

func (body migratedProfileResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	q := req.URL.Query()
	if req.URL.Scheme+"://"+req.URL.Host != formerEndpoint || req.URL.Path != "/xrpc/com.atproto.repo.getRecord" || q.Get("repo") != ownerDID || q.Get("collection") != users.ProfileCollection || q.Get("rkey") != "self" || q.Has("cid") {
		return nil, fmt.Errorf("expected current self profile at migrated endpoint")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func TestEndpointMigratedOrigin(t *testing.T) {
	for _, handle := range []string{formerHandle, "renamed.bridge.test"} {
		t.Run(handle, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			testkit.MigrateDownTo(t, db, 125)
			_, err := db.ExecContext(ctx, `INSERT INTO users(did,handle,pds_url,origin,origin_username,origin_url,origin_software)
			 VALUES($1,$2,$3,'lemmy.world','Alice_B','https://lemmy.world/u/Alice_B','lemmy')`, ownerDID, formerHandle, formerEndpoint)
			require.NoError(t, err)
			testkit.MigrateUp(t, db)
			before := ownerVersion(t, db, ownerDID, formerHandle, formerEndpoint, false)
			fresh := ownerResolver(ownerDID, handle, formerEndpoint)
			event := endpointProfile()
			event.Commit.Record = map[string]any{"$type": users.ProfileCollection, "displayName": "Current name", "origin": "lemmy.world", "originUsername": "Alice_B", "originUrl": "https://lemmy.world/u/Alice_B", "originSoftware": "lemmy"}
			node, err := cbor.WrapObject(event.Commit.Record, multihash.SHA2_256, -1)
			require.NoError(t, err)
			event.Commit.CID = node.Cid().String()
			uri := "at://" + ownerDID + "/social.coves.actor.profile/self"
			body, err := json.Marshal(map[string]any{"uri": uri, "cid": event.Commit.CID, "value": event.Commit.Record})
			require.NoError(t, err)
			repo := postgres.NewUserRepository(db)
			service := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh), users.WithProfileBackfill(&http.Client{Transport: migratedProfileResponse(body)}))
			consumer := jetstream.NewUserEventConsumer(service, fresh, jetstream.WithUserUncachedIdentityResolver(fresh), jetstream.WithUserBridgeTrust(jetstream.NewBridgeTrust([]string{formerEndpoint})), jetstream.WithUserRevGate(jetstream.NewRevGate(db)))
			require.NoError(t, consumer.HandleEvent(ctx, event))
			require.Positive(t, fresh.resolves)
			var source, rev, completed string
			require.NoError(t, db.QueryRowContext(ctx, `SELECT a.source,coalesce(g.rev,''),coalesce(p.completed_rev,'')
				FROM profile_applications a LEFT JOIN profile_progress p USING(did)
				LEFT JOIN jetstream_record_revs g ON g.record_uri=$2 WHERE a.did=$1`, ownerDID, uri).Scan(&source, &rev, &completed))
			assert.Contains(t, []string{"backfill", "revisionless"}, source)
			assert.Empty(t, rev)
			assert.Empty(t, completed)
			user, err := repo.GetByDID(ctx, ownerDID)
			require.NoError(t, err)
			assert.Equal(t, "Current name", user.DisplayName)
			assert.Equal(t, profileOriginFields{"lemmy.world", "Alice_B", "https://lemmy.world/u/Alice_B", "lemmy"}, profileOriginFields{user.Origin, user.OriginUsername, user.OriginURL, user.OriginSoftware})
			assert.NotEqual(t, before, ownerVersion(t, db, ownerDID, handle, formerEndpoint, true))
		})
	}
}

func TestEndpointProfileLostComparison(t *testing.T) {
	ctx := t.Context()
	c := newProfileOriginCase(t, ownerDID, formerHandle, formerEndpoint, false)
	c.seed(t, formerHandle, formerEndpoint, "Prior name", true)
	event := endpointProfile()
	event.Commit.Record["origin"] = "lemmy.ml"
	finish := holdDocument(t, c.uncached, func(ctx context.Context, fresh identity.UncachedResolver) error {
		consumer := endpointConsumer(c.db, fresh, jetstream.WithUserBridgeTrust(jetstream.NewBridgeTrust([]string{formerEndpoint})), jetstream.WithUserRevGate(jetstream.NewRevGate(c.db)))
		return consumer.HandleEvent(ctx, event)
	})
	winner := ownerResolver(ownerDID, "winner.bridge.test", formerEndpoint)
	require.NoError(t, endpointConsumer(c.db, winner).HandleEvent(ctx, identityEvent(ownerDID, "")))
	version := ownerVersion(t, c.db, ownerDID, winner.answer.Handle, formerEndpoint, true)
	assert.ErrorIs(t, finish(), jetstream.ErrUnresolvedReference)
	assert.Equal(t, version, ownerVersion(t, c.db, ownerDID, winner.answer.Handle, formerEndpoint, true))
	c.assertOrigin(t, profileOriginFields{"lemmy.world", "Alice_B", "https://lemmy.world/u/Alice_B", "lemmy"})
	var count int
	require.NoError(t, c.db.QueryRowContext(ctx, `SELECT count(*) FROM jetstream_record_revs WHERE record_uri=$1`, "at://"+ownerDID+"/social.coves.actor.profile/self").Scan(&count))
	assert.Zero(t, count, "a stale verification cannot consume the delivery")
}

func TestEndpointSkippedVerification(t *testing.T) {
	for _, scenario := range []string{"unknown", "unchanged", "moved"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			if scenario != "unknown" {
				seedEndpoint(t, db)
				require.NoError(t, endpointConsumer(db, ownerResolver(ownerDID, movedHandle, formerEndpoint)).HandleEvent(ctx, identityEvent(ownerDID, "")))
			}
			endpoint := formerEndpoint
			if scenario == "moved" {
				endpoint = movedEndpoint
			}
			fresh := ownerResolver(ownerDID, movedHandle, endpoint)
			consumer := endpointConsumer(db, fresh, jetstream.WithUserBridgeTrust(jetstream.NewBridgeTrust([]string{formerEndpoint})))
			require.NoError(t, consumer.HandleEvent(ctx, endpointProfile()))
			require.Positive(t, fresh.documentReads)
			require.Zero(t, fresh.resolves)
			require.False(t, userRowExists(t, db, ownerDID))
			if scenario == "unknown" {
				var count int
				require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM account_identities WHERE did=$1`, ownerDID).Scan(&count))
				assert.Zero(t, count)
				reads := fresh.documentReads
				require.NoError(t, consumer.HandleEvent(ctx, identityEvent(ownerDID, "")))
				assert.Equal(t, reads, fresh.documentReads)
				assert.Zero(t, fresh.resolves)
				return
			}
			var stored, handle string
			var paired bool
			require.NoError(t, db.QueryRowContext(ctx, `SELECT pds_url,handle,paired FROM account_identities WHERE did=$1`, ownerDID).Scan(&stored, &handle, &paired))
			assert.Equal(t, endpoint, stored)
			assert.Equal(t, movedHandle, handle)
			assert.Equal(t, scenario == "unchanged", paired)
		})
	}
}

type deadlineVerification struct{ *scriptedIdentityResolver }

func (r deadlineVerification) Resolve(ctx context.Context, did string) (*identity.Identity, error) {
	if r.resolves == 0 {
		<-ctx.Done()
	}
	return r.scriptedIdentityResolver.Resolve(ctx, did)
}

func TestEndpointPromotionDeadline(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	fresh := ownerResolver(ownerDID, formerHandle, formerEndpoint)
	repo := postgres.NewUserRepository(db)
	service := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
	require.NoError(t, service.IndexHydratedAuthor(ctx, ownerDID, "", ""))
	stalled := deadlineVerification{ownerResolver(ownerDID, identity.InvalidHandle, movedEndpoint)}
	stalled.declaredHandle = movedHandle
	consumer := endpointConsumer(db, stalled, jetstream.WithUserIdentityRefreshFailureTTL(time.Minute), jetstream.WithUserRevGate(jetstream.NewRevGate(db)))
	event := endpointProfile()
	err := consumer.HandleEvent(ctx, event)
	assert.ErrorIs(t, err, jetstream.ErrUnresolvedReference)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	ownerVersion(t, db, ownerDID, formerHandle, movedEndpoint, false)
	u, err := repo.GetByDID(ctx, ownerDID)
	require.NoError(t, err)
	assert.Equal(t, users.IndexSourceAuthorHydration, u.IndexSource)
	assert.Empty(t, u.DisplayName)
	assert.ErrorIs(t, consumer.HandleEvent(ctx, event), jetstream.ErrUnresolvedReference)
	assert.Equal(t, 1, stalled.resolves, "redrive during debounce must not repeat verification")
	stalled.answer.Handle = movedHandle
	require.NoError(t, endpointConsumer(db, stalled, jetstream.WithUserRevGate(jetstream.NewRevGate(db))).HandleEvent(ctx, event))
	u, err = repo.GetByDID(ctx, ownerDID)
	require.NoError(t, err)
	assert.Equal(t, users.IndexSourceAccount, u.IndexSource)
	assert.Equal(t, "Current name", u.DisplayName)
	ownerVersion(t, db, ownerDID, movedHandle, movedEndpoint, true)
}

func TestEndpointRetryClass(t *testing.T) {
	for _, path := range []string{"missing endpoint", "event database failure", "profile database failure"} {
		t.Run(path, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			before := seedEndpoint(t, db)
			fresh := ownerResolver(ownerDID, identity.InvalidHandle, formerEndpoint)
			fresh.declaredHandle = formerHandle
			consumer := endpointConsumer(db, fresh, jetstream.WithUserBridgeTrust(jetstream.NewBridgeTrust([]string{formerEndpoint})))
			event := identityEvent(ownerDID, "")
			if path == "missing endpoint" {
				fresh.answer.Handle, fresh.answer.PDSURL = formerHandle, ""
				require.ErrorIs(t, consumer.HandleEvent(ctx, event), jetstream.ErrUnresolvedReference)
			} else {
				_, err := db.ExecContext(ctx, `CREATE FUNCTION reject_endpoint() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'endpoint unavailable'; END $$;
				 CREATE TRIGGER reject_endpoint BEFORE UPDATE ON account_identities FOR EACH ROW EXECUTE FUNCTION reject_endpoint()`)
				require.NoError(t, err)
				if path == "profile database failure" {
					event = endpointProfile()
				}
				err = consumer.HandleEvent(ctx, event)
				require.ErrorContains(t, err, "endpoint unavailable")
				assert.NotErrorIs(t, err, jetstream.ErrUnresolvedReference)
				assert.NotErrorIs(t, err, jetstream.ErrPermanentEvent)
			}
			require.Equal(t, before, endpointOnly(t, db, formerEndpoint))
		})
	}
}
