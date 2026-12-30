//go:build integration

package jetstream

import (
	"context"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/accountbans"
	"Coves/internal/core/moderation"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/fixtures/accountbanfixture"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerBanIdentityMatching(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, host, endpoint, handle string
		matches                      bool
	}{
		{"empty port", "peopleandplanet.id", "https://peopleandplanet.id:/", "writer.example.org", true},
		{"nested public suffix", "lemmy.ml", "https://pds.amazonaws.com", "alice.s3.amazonaws.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			const did = "did:plc:writer"
			authority := fixtures.InstanceDID()
			trust := NewBridgeTrust([]string{tc.endpoint})
			require.NoError(t, postgres.ConfigureServerBanBridges(ctx, db, authority, trust.ServerBanDomains()))
			seedVerifiedActor(t, db, did, tc.handle, tc.endpoint)
			_, err := db.ExecContext(ctx, "UPDATE users SET origin='lemmy.ml', origin_username='alice' WHERE did=$1", did)
			require.NoError(t, err)
			preview, err := postgres.PreviewServerBan(ctx, db, trust, tc.host, "")
			require.NoError(t, err)
			require.Equal(t, tc.matches, preview.KnownAccountCount == 1)
			fixtures.ServerBan(t, db, authority, tc.host)
			banned, err := postgres.ServerBan(ctx, db, authority, did)
			require.NoError(t, err)
			assert.Equal(t, tc.matches, banned)
		})
	}
}

func TestServerBanIdentityTemporaryBan(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), testkit.DB(t)
	const did = "did:plc:writer"
	seedVerifiedActor(t, db, did, "writer.bridge.test", bridgedTestPDS)
	moderator := accountbanfixture.New(db)
	until := time.Now().Add(time.Hour)
	moderator.Ban(t, did, &until)
	trustServerBanBridge(t, db)
	fixtures.ServerBan(t, db, fixtures.InstanceDID(), "lemmy.ml")
	ban, err := moderator.Reader().ActiveBan(ctx, did)
	require.NoError(t, err)
	assert.True(t, ban.InForce(time.Now()))
}

func TestServerBanIdentityHydration(t *testing.T) {
	t.Parallel()
	const endpoint = "https://bridge.test"
	for _, tc := range []struct {
		name, handle, pds, host, origin string
		lookupErr                       error
		blocked                         bool
	}{
		{"first profile older than hydration", "writer.bridge.test", endpoint, "lemmy.world", "lemmy.ml", nil, false},
		{"normalized origin", "writer.bridge.test", endpoint, "lemmy.ml", "Lemmy.ML.", nil, true},
		{"verified native PDS without handle", identity.InvalidHandle, "https://native.test", "other.test", "", nil, false},
		{"potential bridge without handle", identity.InvalidHandle, endpoint, "other.test", "", nil, false},
		{"lookup timeout", "", endpoint, "other.test", "", context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newAccountBanHideFixture(t)
			now := time.Now()
			require.NoError(t, f.posts.consumer.HandleEvent(ctx, pv2Event(accAuthor, "create", "abhroot0", testkit.TID(), abhRootCID(0), now.UnixMicro(), pv2Record(accCommunity, "thread root", "root body"))))
			require.NoError(t, f.posts.consumer.HandleEvent(ctx, acceptanceEvent(accCommunity, abhRootURI(0), abhRootCID(0), testkit.TID(), now.UnixMicro())))
			_, err := f.db.ExecContext(ctx, "DELETE FROM users WHERE did=$1", bhAuthor)
			require.NoError(t, err)
			resolver := &mockIdentityResolverForUser{resolveErr: tc.lookupErr, identities: map[string]*identity.Identity{bhAuthor: {DID: bhAuthor, Handle: tc.handle, PDSURL: tc.pds}}}
			service := users.NewUserService(postgres.NewUserRepository(f.db), resolver, untrustedPDS, nil, "", users.WithUncachedIdentityResolver(resolver))
			WithCommentServerIdentity(service)(f.comments)
			trustServerBanBridge(t, f.db)
			fixtures.ServerBan(t, f.db, fixtures.InstanceDID(), tc.host)
			comment := abhCommentEvent(0, testkit.TID(), now.UnixMicro(), now.UTC().Format(time.RFC3339Nano))
			err = f.comments.HandleEvent(ctx, comment)
			if tc.lookupErr == nil {
				require.Positive(t, resolver.calls)
			}
			if tc.lookupErr != nil || (tc.pds == endpoint && tc.handle == identity.InvalidHandle) {
				require.ErrorIs(t, err, ErrUnresolvedReference)
				assert.NotErrorIs(t, err, errRedriveDeferred, "a network lookup spends its retry")
				return
			}
			if tc.origin != "" {
				require.ErrorIs(t, err, ErrUnresolvedReference)
				profile := NewUserEventConsumer(service, resolver, WithUserRevGate(NewRevGate(f.db)), WithUserBridgeTrust(NewBridgeTrust([]string{endpoint})), WithUserUncachedIdentityResolver(resolver))
				profileTime := now.Add(-time.Minute)
				if tc.blocked {
					profileTime = now.Add(time.Minute)
				}
				require.NoError(t, profile.HandleEvent(ctx, revCommitEvent(bhAuthor, CovesProfileCollection, "create", "self", revA, "bafyprofile", profileTime.UnixMicro(), map[string]interface{}{"$type": CovesProfileCollection, "origin": tc.origin, "originUsername": "writer"})))
				var stored string
				require.NoError(t, f.db.QueryRowContext(ctx, "SELECT coalesce(origin,'') FROM users WHERE did=$1", bhAuthor).Scan(&stored))
				assert.Equal(t, "lemmy.ml", stored)
				err = f.comments.HandleEvent(ctx, comment)
			}
			require.NoError(t, err)
			reason := bhNotHidden
			if tc.blocked {
				reason = abhHidden
			}
			assert.Equal(t, reason, readStoredHideReason(t, f.db, "comments", abhCommentURI(0)))
		})
	}
}

// A long handle can share the endpoint's registrable domain or sit under
// a separate public suffix. Both startup and later writes must use the
// same boundary as the profile consumer.
func TestServerBanIdentityNestedBridge(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), testkit.DB(t)
	const (
		endpoint = "https://pds.amazonaws.com"
		existing = "did:plc:existingbridge"
		outsider = "did:plc:otherdomain"
		added    = "did:plc:laterbridge"
	)
	authority := fixtures.InstanceDID()
	trust := NewBridgeTrust([]string{endpoint})
	require.True(t, trust.TrustsActor("bob.users.eu.amazonaws.com", endpoint))
	require.False(t, trust.TrustsActor("carol.s3.amazonaws.com", endpoint))
	seedVerifiedActor(t, db, outsider, "carol.s3.amazonaws.com", endpoint)
	seedVerifiedActor(t, db, existing, "bob.users.eu.amazonaws.com", endpoint)
	_, err := db.ExecContext(ctx, "UPDATE users SET origin='lemmy.ml', origin_username=handle WHERE did IN ($1,$2)", existing, outsider)
	require.NoError(t, err)
	fixtures.ServerBan(t, db, authority, "lemmy.ml")
	require.NoError(t, postgres.ConfigureServerBanBridges(ctx, db, authority, trust.ServerBanDomains()))
	check := func(did string, want bool) {
		t.Helper()
		blocked, err := postgres.ServerBan(ctx, db, authority, did)
		require.NoError(t, err)
		assert.Equal(t, want, blocked, did)
	}
	check(existing, true)
	check(outsider, false)

	resolved := &identity.Identity{DID: added, Handle: "alice.users.eu.amazonaws.com", PDSURL: endpoint}
	resolver := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{added: resolved}}
	service := users.NewUserService(postgres.NewUserRepository(db), resolver, untrustedPDS, nil, "", users.WithUncachedIdentityResolver(resolver))
	consumer := NewUserEventConsumer(service, resolver, WithUserBridgeTrust(trust), WithUserRevGate(NewRevGate(db)),
		WithUserUncachedIdentityResolver(resolver),
		WithUserIdentityRefreshLock(NewPostgresIdentityRefreshLock(db, 5*time.Second)))
	require.NoError(t, consumer.HandleEvent(ctx, revCommitEvent(added, CovesProfileCollection, "create", "self", revA, "bafyprofile", time.Now().UnixMicro(),
		map[string]interface{}{"$type": CovesProfileCollection, "origin": "lemmy.ml", "originUsername": "alice"})))
	check(added, true)
	for _, handle := range []string{"alice.s3.amazonaws.com", "alice.users.us.amazonaws.com"} {
		resolved.Handle = handle
		_, err := consumer.RefreshUserHandle(ctx, added)
		require.NoError(t, err)
		check(added, handle == "alice.users.us.amazonaws.com")
	}
}

func TestServerBanInvalidHandleBeforeBan(t *testing.T) {
	t.Parallel()
	for _, did := range []string{pv2Other, pv2Author} {
		t.Run(did, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			f := newPostV2HydrationFixture(t, db, &identity.Identity{
				DID: did, Handle: identity.InvalidHandle, PDSURL: "https://peopleandplanet.id",
			})
			authority := fixtures.InstanceDID()
			WithPostServerBanAuthority(authority)(f.consumer)
			const key, cid = "preban", "bafyverifiedpds"
			uri, now := pv2URI(pv2Other, key), time.Now().UnixMicro()
			require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(pv2Other, "create", key, revA, cid, now, pv2Record(pv2Community, "existing post", "before ban"))))
			require.NoError(t, f.consumer.HandleEvent(ctx, acceptanceEvent(pv2Community, uri, cid, revA, now+1)))
			reader := postgres.NewPostRepository(db, postgres.WithAccountRestrictionAuthority(authority))
			visible := func() bool {
				t.Helper()
				views, err := reader.GetViewsByURIs(ctx, []string{uri}, "")
				require.NoError(t, err)
				return views[uri] != nil
			}
			require.True(t, visible())
			require.Zero(t, countRows(t, db, "SELECT count(*) FROM users WHERE did=$1", pv2Other))
			preview, err := postgres.PreviewServerBan(ctx, db, NewBridgeTrust(nil), "peopleandplanet.id", "")
			require.NoError(t, err)
			assert.Equal(t, did == pv2Other, preview.KnownAccountCount == 1)
			fixtures.ServerBan(t, db, authority, "peopleandplanet.id")
			assert.Equal(t, did != pv2Other, visible())
		})
	}
}

// Identity refresh and opportunistic discovery already share an ordering
// contract. Verify which evidence actually controls the moderation reads.
func TestServerBanIdentityMove(t *testing.T) {
	for _, initial := range []string{"verified", "endpoint only"} {
		t.Run(initial, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			handle := identity.InvalidHandle
			if initial == "verified" {
				handle = "writer.example.org"
			}
			const old = "https://original.test"
			const banned = "https://peopleandplanet.id"
			f := newPostV2HydrationFixture(t, db, &identity.Identity{DID: pv2Other, Handle: handle, PDSURL: old})
			const key, cid = "movecheck", "bafymove"
			uri, now := pv2URI(pv2Other, key), time.Now().UnixMicro()
			require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(pv2Other, "create", key, revA, cid, now, pv2Record(pv2Community, "old content", "body"))))
			require.NoError(t, f.consumer.HandleEvent(ctx, acceptanceEvent(pv2Community, uri, cid, revA, now+1)))
			authority := fixtures.InstanceDID()
			fixtures.ServerBan(t, db, authority, "peopleandplanet.id")
			reader := postgres.NewPostRepository(db, postgres.WithAccountRestrictionAuthority(authority))
			trust := NewBridgeTrust(nil)
			check := func(expected bool) {
				t.Helper()
				count := 0
				if expected {
					count = 1
				}
				preview, err := postgres.PreviewServerBan(ctx, db, trust, "peopleandplanet.id", "")
				require.NoError(t, err)
				assert.Equal(t, count, preview.KnownAccountCount)
				views, err := reader.GetViewsByURIs(ctx, []string{uri}, "")
				require.NoError(t, err)
				assert.Equal(t, !expected, views[uri] != nil)
				decision, err := postgres.NewAccountBanReader(db, authority).ActiveBan(ctx, pv2Other)
				require.NoError(t, err)
				assert.Equal(t, expected, decision.InForce(time.Now()))
			}
			check(false)
			answer := &identity.Identity{DID: pv2Other, Handle: identity.InvalidHandle, PDSURL: banned}
			fresh := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{pv2Other: answer}}
			stale := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{pv2Other: {DID: pv2Other, Handle: "writer.example.org", PDSURL: old}}}
			service := users.NewUserService(postgres.NewUserRepository(db), stale, untrustedPDS, nil, "", users.WithUncachedIdentityResolver(fresh))
			consumer := NewUserEventConsumer(service, stale, WithUserUncachedIdentityResolver(fresh), WithUserIdentityRefreshLock(NewPostgresIdentityRefreshLock(db, 5*time.Second)))
			refresh := func() error {
				return consumer.HandleEvent(ctx, &JetstreamEvent{Kind: "identity", Did: pv2Other, Identity: &IdentityEvent{Did: pv2Other, Handle: answer.Handle}})
			}
			require.ErrorIs(t, refresh(), identity.ErrHandleUnverified)
			check(true)
			fresh.resolveErr = context.DeadlineExceeded
			require.Error(t, refresh())
			check(true)
			fresh.resolveErr = nil
			answer.Handle = "writer.example.org"
			require.NoError(t, service.IndexHydratedAuthor(ctx, pv2Other, "writer.example.org", old))
			check(true)
			answer.PDSURL = old
			require.NoError(t, refresh())
			check(false)
		})
	}
}

func TestServerBanOrderedOrigin(t *testing.T) {
	for _, noRevision := range []bool{false, true} {
		s := orderedStore(t)
		authority := fixtures.InstanceDID()
		trust := NewBridgeTrust([]string{trustedBridgePDS})
		require.NoError(t, postgres.ConfigureServerBanBridges(s.ctx, s.db, authority, trust.ServerBanDomains()))
		rev := increasingTIDs(t, 3)
		older, newer := orderedEvent(t, rev[0], "A"), orderedEvent(t, rev[1], "B")
		finish := s.hold(t, older)
		require.NoError(t, s.feed(nil).HandleEvent(s.ctx, newer))
		if err := finish(); err != nil {
			require.ErrorIs(t, err, ErrUnresolvedReference)
			require.NoError(t, s.feed(nil).HandleEvent(s.ctx, older))
		}
		require.Equal(t, "B", s.row(t).DisplayName)
		require.Equal(t, "example.org", s.row(t).Origin)
		lift := fixtures.ServerBan(t, s.db, authority, "example.org")
		match, err := postgres.PreviewServerBan(s.ctx, s.db, trust, "", debouncedUserDID)
		require.NoError(t, err)
		require.Equal(t, "example.org", match.Hostname)
		require.Equal(t, 1, match.KnownAccountCount)
		updated := orderedEvent(t, rev[2], "A")
		// The API has newer text but has not yet applied the origin. A previous
		// match remains in force. A nonmatch cannot authorize activity yet.
		s.save(t, updated, noRevision, currentProfile(updated, nil), nil)
		blocked, err := postgres.ServerBan(s.ctx, s.db, authority, debouncedUserDID)
		require.NoError(t, err)
		require.True(t, blocked)
		_, err = postgres.PreviewServerBan(s.ctx, s.db, trust, "", debouncedUserDID)
		assert.ErrorIs(t, err, moderation.ErrInvalidSubject, "pending origin cannot supply a preview target (noRevision=%t)", noRevision)
		lift()
		liftCurrent := fixtures.ServerBan(t, s.db, authority, "lemmy.world")
		_, err = postgres.ServerBan(s.ctx, s.db, authority, debouncedUserDID)
		require.ErrorIs(t, err, accountbans.ErrServerUnresolved)
		s.deliverCurrent(t, updated, updated)
		match, err = postgres.PreviewServerBan(s.ctx, s.db, trust, "", debouncedUserDID)
		require.NoError(t, err)
		require.Equal(t, "lemmy.world", match.Hostname)
		blocked, err = postgres.ServerBan(s.ctx, s.db, authority, debouncedUserDID)
		require.NoError(t, err)
		require.True(t, blocked)

		// A confirmed nonmatch permits participation even when a revisionless
		// save still guards the profile text against out-of-order delivery.
		liftCurrent()
		fixtures.ServerBan(t, s.db, authority, "example.org")
		blocked, err = postgres.ServerBan(s.ctx, s.db, authority, debouncedUserDID)
		require.NoError(t, err)
		require.False(t, blocked)
	}
}

func TestServerBanUnpairedCandidate(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), testkit.DB(t)
	const did = "did:plc:unpaired"
	authority := fixtures.InstanceDID()
	seedVerifiedActor(t, db, did, "writer.bridge.test", bridgedTestPDS)
	_, err := db.ExecContext(ctx, "UPDATE users SET origin='lemmy.ml',origin_username='writer' WHERE did=$1", did)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE account_identities SET paired=false,version=DEFAULT WHERE did=$1", did)
	require.NoError(t, err)
	trustServerBanBridge(t, db)
	fixtures.ServerBan(t, db, authority, "lemmy.ml")
	_, err = postgres.ServerBan(ctx, db, authority, did)
	require.ErrorIs(t, err, accountbans.ErrServerUnresolved)
	lift := fixtures.ServerBan(t, db, authority, "bridge.test")
	blocked, err := postgres.ServerBan(ctx, db, authority, did)
	require.NoError(t, err)
	require.True(t, blocked)
	lift()
	_, err = postgres.NewUserRepository(db).UpdateVerifiedIdentity(ctx, did, "writer.bridge.test", bridgedTestPDS)
	require.NoError(t, err)
	blocked, err = postgres.ServerBan(ctx, db, authority, did)
	require.NoError(t, err)
	require.True(t, blocked)
}
