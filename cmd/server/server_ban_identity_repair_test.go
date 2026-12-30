//go:build integration

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/atproto/jetstream"
	"Coves/internal/config"
	"Coves/internal/core/communities"
	"Coves/internal/core/votes"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/require"
)

// A first local write or an old pending submission may have a verified identity
// but no users row. The local PLC response must supersede stale cache entries.
func TestServerBanIdentityWiring(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	config.ClearEnvForTest(t)
	t.Setenv("IS_DEV_ENV", "true")
	t.Setenv("DATABASE_URL", "postgres://unused.invalid/unused")
	t.Setenv("IMAGE_PROXY_ENABLED", "false")
	t.Setenv("TELEGRAM_ALERTS_ENABLED", "")
	t.Setenv("TELEGRAM_ALERT_REASONS", "")
	cfg, err := config.Load()
	require.NoError(t, err)
	const author = "did:plc:abcdefghijklmnopqrstuvwx"
	const voter = "did:plc:bcdefghijklmnopqrstuvwxy"
	const moderator = "did:plc:cdefghijklmnopqrstuvwxyz"
	var allowed atomic.Bool
	plc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		did := strings.TrimPrefix(r.URL.Path, "/")
		host := "good.example"
		switch did {
		case voter:
			host = "banned.example"
		case moderator:
			if !allowed.Load() {
				http.NotFound(w, r)
				return
			}
		case author:
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + did + `","service":[{"id":"#atproto_pds","type":"AtprotoPersonalDataServer","serviceEndpoint":"https://` + host + `"}]}`))
	}))
	t.Cleanup(plc.Close)
	cfg.Identity.ResolverPLCURL = plc.URL
	cfg.Instance.TrustedBridgePDSHosts = []string{"https://bridge.test"}
	app, err := buildApplication(ctx, cfg, db, db, db, db, credentialciphertest.Fixed())
	require.NoError(t, err)
	t.Cleanup(app.Close)
	cache := identity.NewPostgresCache(db, time.Hour)
	for did, host := range map[string]string{author: "banned.example", voter: "good.example"} {
		require.NoError(t, cache.Set(ctx, &identity.Identity{DID: did, Handle: "writer." + host, PDSURL: "https://" + host, ResolvedAt: time.Now(), Method: identity.MethodHTTPS}))
	}
	community, err := fixtures.Community(ctx, db, "roletest", "owner")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE communities SET pds_refresh_token_encrypted=$1 WHERE did=$2", []byte{1}, community)
	require.NoError(t, err)
	key := testkit.TID()
	uri := "at://" + author + "/social.coves.community.postv2/" + key
	_, err = db.ExecContext(ctx, "INSERT INTO posts (uri,cid,rkey,author_did,community_did,title,created_at) VALUES ($1,'bafytest',$2,$3,$4,'pending',now())", uri, key, author, community)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO community_post_admissions (community_did,post_uri,status,evaluated_cid,created_at,updated_at) VALUES ($1,$2,'pending','bafytest',now(),now())", community, uri)
	require.NoError(t, err)
	liftInitial := fixtures.ServerBan(t, db, cfg.Instance.DID, "banned.example")

	t.Run("pre-existing pending subject", func(t *testing.T) {
		subjects, err := app.admissionRepo.ListPendingSubjects(ctx, 1)
		require.NoError(t, err)
		require.Len(t, subjects, 1)
		require.Equal(t, uri, subjects[0].PostURI)
		var endpoint string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT pds_url FROM account_identities WHERE did=$1", author).Scan(&endpoint))
		require.Equal(t, "https://good.example", endpoint)
	})
	t.Run("first local vote", func(t *testing.T) {
		_, err := app.voteService.CreateVote(ctx, &oauth.ClientSessionData{AccountDID: voter}, votes.CreateVoteRequest{Subject: votes.StrongRef{URI: uri, CID: "bafytest"}, Direction: "up"})
		require.ErrorIs(t, err, votes.ErrAccountBanned)
	})
	t.Run("post consumer uses instance rule", func(t *testing.T) {
		postKey := testkit.TID()
		event := &jetstream.JetstreamEvent{Kind: "commit", Did: voter, TimeUS: time.Now().UnixMicro(), Commit: &jetstream.CommitEvent{
			Operation: "create", Collection: jetstream.PostV2Collection, RKey: postKey, Rev: testkit.TID(), CID: "bafyrefused",
			Record: map[string]any{"$type": jetstream.PostV2Collection, "community": community, "title": "Refused", "content": "Post", "createdAt": time.Now().UTC().Format(time.RFC3339Nano)},
		}}
		require.NoError(t, app.buildPostConsumer().HandleEvent(ctx, event))
		var refused bool
		require.NoError(t, db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM server_refused_post_versions WHERE authority_did=$1 AND post_uri=$2)", cfg.Instance.DID, "at://"+voter+"/"+jetstream.PostV2Collection+"/"+postKey).Scan(&refused))
		require.True(t, refused)
	})
	t.Run("role exercise requires verified server", func(t *testing.T) {
		require.NoError(t, postgres.NewCommunityRoleRepository(db).UpsertCommunityRole(ctx, communities.CommunityRole{
			CommunityDID: community, SubjectDID: moderator, Role: communities.RoleModerator,
			RecordKey: "moderator", RecordCID: "bafymoderator", RecordCreatedAt: time.Now(),
		}))
		_, err := app.communityRoleAuthorizer.Authorize(ctx, community, moderator, communities.RoleModerator)
		require.Error(t, err)
		allowed.Store(true)
		_, err = app.communityRoleAuthorizer.Authorize(ctx, community, moderator, communities.RoleModerator)
		require.NoError(t, err)
		lift := fixtures.ServerBan(t, db, cfg.Instance.DID, "good.example")
		_, err = app.communityRoleAuthorizer.Authorize(ctx, community, moderator, communities.RoleModerator)
		require.ErrorIs(t, err, communities.ErrUnauthorized)
		lift()
		_, err = app.communityRoleAuthorizer.Authorize(ctx, community, moderator, communities.RoleModerator)
		require.NoError(t, err)
	})
	t.Run("unresolved moderator keeps ordinary read access", func(t *testing.T) {
		// Any hostname rule now requires a trusted bridge user's origin.
		liftInitial()
		const waiting = "did:plc:waitingmoderator"
		fixtures.User(t, db, "mod.bridge.test", waiting)
		_, err := db.ExecContext(ctx, `WITH actor AS (UPDATE users SET pds_url='https://bridge.test' WHERE did=$1 RETURNING did,handle,pds_url) INSERT INTO account_identities (did, handle, pds_url, paired) SELECT did,handle,pds_url,true FROM actor`, waiting)
		require.NoError(t, err)
		require.NoError(t, postgres.NewCommunityRoleRepository(db).UpsertCommunityRole(ctx, communities.CommunityRole{
			CommunityDID: community, SubjectDID: waiting, Role: communities.RoleModerator,
			RecordKey: "waiting", RecordCID: "bafymoderator", RecordCreatedAt: time.Now(),
		}))
		require.NoError(t, postgres.ConfigureServerBanBridges(ctx, db, cfg.Instance.DID, app.bridgeTrust.ServerBanDomains()))
		role, err := app.communityRoleAuthorizer.ViewerRole(ctx, community, waiting)
		require.NoError(t, err)
		require.Equal(t, communities.RoleModerator, role)
		fixtures.ServerBan(t, db, cfg.Instance.DID, "lemmy.ml")
		ban, err := app.accountBans.ActiveBan(ctx, waiting)
		require.NoError(t, err)
		require.Nil(t, ban, "lack of evidence should defer participation but leave the profile readable")
		_, err = app.communityRoleAuthorizer.Authorize(ctx, community, waiting, communities.RoleModerator)
		require.Error(t, err)
		role, err = app.communityRoleAuthorizer.ViewerRole(ctx, community, waiting)
		require.NoError(t, err)
		require.Empty(t, role)
		usable, err := app.communityRoleAuthorizer.HasUsableRole(ctx, waiting)
		require.NoError(t, err)
		require.False(t, usable)
	})
}
