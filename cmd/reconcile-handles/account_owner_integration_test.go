//go:build integration

package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/identity"
	"Coves/internal/atproto/jetstream"
	"Coves/internal/core/classification"
	"Coves/internal/core/users"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"
)

func TestAccountOwnerReconcileUnchangedPair(t *testing.T) {
	db := testkit.DB(t)
	ctx := t.Context()
	testkit.MigrateDownTo(t, db, 125)
	const candidate = "did:plc:candidate"
	const native = "did:plc:native"
	const community = "did:plc:federated"
	_, err := db.ExecContext(ctx, `INSERT INTO users(did,handle,pds_url) VALUES ('did:plc:candidate','person.bridge.test','https://bridge.test'),('did:plc:native','native.example.test','https://native.example.test')`)
	require.NoError(t, err)
	testkit.MigrateUp(t, db)
	seedCommunity(t, db, community, "garden.other.test", "https://other.test")
	deps := newSweepDependencies(t, db, newScriptedIdentityResolver(map[string]scriptedAnswer{candidate: {handle: "person.bridge.test"}}))
	userService := users.NewUserService(postgres.NewUserRepository(db), deps.CachingResolver, "", nil, "")
	posts := jetstream.NewPostEventConsumer(postgres.NewPostRepository(db), postgres.NewCommunityRepository(db, credentialciphertest.Fixed()), userService, db,
		jetstream.WithAdmissions(postgres.NewAdmissionRepository(db, fixtures.ModerationOutcomeGates(t))), jetstream.WithPostBridgeTrust(deps.Trust))
	comments := jetstream.NewCommentEventConsumer(postgres.NewCommentRepository(db), db, jetstream.WithCommentBridgeTrust(deps.Trust))
	subjects := postgres.NewClassificationRepository(db, "did:web:local.test").WithScoreAlertBridgeTrust(deps.Trust.TrustsActor)
	check := func(did string, want int, scope classification.ScoreAlertScope) {
		t.Helper()
		now := time.Now().UTC()
		index := func(consumer identityEventHandler, collection string, record map[string]any) string {
			key := testkit.TID()
			record["$type"] = collection
			record["createdAt"] = now.Format(time.RFC3339)
			record["bridgedStats"] = map[string]any{"upvotes": 17, "downvotes": 0, "asOf": now.Format(time.RFC3339)}
			require.NoError(t, consumer.HandleEvent(ctx, &jetstream.JetstreamEvent{Kind: "commit", Did: did, TimeUS: now.UnixMicro(), Commit: &jetstream.CommitEvent{Operation: "create", Collection: collection, RKey: key, Rev: testkit.TID(), CID: "bafrecord", Record: record}}))
			return "at://" + did + "/" + collection + "/" + key
		}
		post := index(posts, jetstream.PostV2Collection, map[string]any{"community": community, "title": "Topic", "content": "Post body"})
		ref := map[string]any{"uri": post, "cid": "bafrecord"}
		comment := index(comments, jetstream.CommentCollection, map[string]any{"content": "Reply", "reply": map[string]any{"root": ref, "parent": ref}})
		var upPost, upComment int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT p.bridged_upvote_count,c.bridged_upvote_count FROM posts p JOIN comments c ON c.root_uri=p.uri WHERE p.uri=$1 AND c.uri=$2`, post, comment).Scan(&upPost, &upComment))
		assert.Equal(t, []int{want, want}, []int{upPost, upComment}, did)
		p, err := subjects.LoadPostSubject(ctx, post)
		require.NoError(t, err)
		c, err := subjects.LoadCommentSubject(ctx, comment)
		require.NoError(t, err)
		assert.Equal(t, scope, p.ScoreAlertScope, did)
		assert.Equal(t, scope, c.ScoreAlertScope, did)
	}
	check(native, 0, classification.ScoreAlertNativeAuthor)
	check(candidate, 0, classification.ScoreAlertGlobal)
	version := func(paired bool) string {
		var v string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT version FROM account_identities WHERE did=$1 AND paired=$2 AND handle='person.bridge.test' AND pds_url='https://bridge.test'`, candidate, paired).Scan(&v))
		return v
	}
	before := version(false)
	_, err = reconcile(ctx, sweepOptions{Concurrency: 1, DryRun: true}, deps, io.Discard)
	require.NoError(t, err)
	require.Equal(t, before, version(false))
	_, err = reconcile(ctx, sweepOptions{Concurrency: 1}, deps, io.Discard)
	require.NoError(t, err)
	require.NotEqual(t, before, version(true))
	check(candidate, 17, classification.ScoreAlertGlobal)
	check(native, 0, classification.ScoreAlertNativeAuthor)

	// A failed verification leaves a native handle on the moved identity.
	// That handle cannot rule out the newly observed bridge host.
	owner := userService.(interface {
		CaptureIdentity(context.Context, string) (context.Context, error)
		RecordEndpoint(context.Context, *identity.DeclaredIdentity, bool) error
	})
	for _, move := range []struct {
		endpoint string
		scope    classification.ScoreAlertScope
	}{
		{bridgeHost, classification.ScoreAlertGlobal},
		{"https://elsewhere.test", classification.ScoreAlertNativeAuthor},
	} {
		lookup, err := owner.CaptureIdentity(ctx, native)
		require.NoError(t, err)
		require.NoError(t, owner.RecordEndpoint(lookup, &identity.DeclaredIdentity{DID: native, PDSURL: move.endpoint}, true))
		var retained string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT handle FROM account_identities WHERE did=$1 AND pds_url=$2 AND NOT paired`, native, move.endpoint).Scan(&retained))
		require.Equal(t, "native.example.test", retained)
		check(native, 0, move.scope)
	}
}
