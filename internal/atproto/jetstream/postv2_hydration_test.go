//go:build integration

package jetstream

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newPostV2HydrationFixture(
	t *testing.T,
	db *sql.DB,
	resolved *identity.Identity,
) pv2Fixture {
	t.Helper()
	resolver := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{
		pv2Other: resolved,
	}}
	return postHydrationWithResolver(t, db, resolver)
}

func postHydrationWithResolver(t *testing.T, db *sql.DB, resolver identity.UncachedResolver) pv2Fixture {
	t.Helper()
	f := newPV2Fixture(t, db)
	userService := users.NewUserService(
		postgres.NewUserRepository(db), resolver, bridgedTestNativePDS, nil, "",
		users.WithUncachedIdentityResolver(resolver),
	)
	f.consumer = NewPostEventConsumer(
		postgres.NewPostRepository(db),
		postgres.NewCommunityRepository(db, credentialciphertest.Fixed()),
		userService,
		db,
		WithAdmissions(f.admissions),
		WithDeletedAccounts(postgres.NewDeletedAccountRepository(db)),
		WithPostIdentityResolver(resolver),
	)
	return f
}

func TestPostV2Hydration_ReverseTimeoutDebouncedPerAuthor(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	const other = "did:plc:anotherauthor"
	_, err := db.ExecContext(ctx, `INSERT INTO account_identities(did,handle,pds_url) VALUES($1,'','https://old.example.com')`, pv2Other)
	require.NoError(t, err)
	fresh := &independentDocument{
		mockIdentityResolverForUser: &mockIdentityResolverForUser{
			resolveErr: context.DeadlineExceeded,
			identities: map[string]*identity.Identity{other: {DID: other, Handle: "another.example.com", PDSURL: bridgedTestNativePDS}},
		},
		document: identity.DeclaredIdentity{DID: pv2Other, DeclaredHandle: "slow.example.com", PDSURL: "https://old.example.com"},
	}
	f := postHydrationWithResolver(t, db, fresh)
	post := func(did, key string) {
		t.Helper()
		require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(did, "create", key, testkit.TID(), "bafyrei"+key, time.Now().UnixMicro(),
			pv2Record(pv2Community, "author hydration", "the post still indexes"))))
		require.Equal(t, 1, countRows(t, db, `SELECT count(*) FROM posts WHERE uri=$1`, pv2URI(did, key)))
	}
	post(pv2Other, "slowfirst")
	require.Equal(t, 1, fresh.calls)
	fresh.document.PDSURL = "https://moved.example.com"
	post(pv2Other, "slowsecond")
	assert.Equal(t, 1, fresh.calls, "the second post must not repeat reverse verification")
	assert.Zero(t, countRows(t, db, `SELECT count(*) FROM users WHERE did=$1`, pv2Other))
	assert.Equal(t, 1, countRows(t, db, `SELECT count(*) FROM account_identities WHERE did=$1 AND pds_url='https://moved.example.com' AND handle='' AND NOT paired`, pv2Other))

	fresh.resolveErr = nil
	fresh.document = identity.DeclaredIdentity{DID: other, DeclaredHandle: "another.example.com", PDSURL: bridgedTestNativePDS}
	post(other, "anotherfirst")
	assert.Equal(t, 1, countRows(t, db, `SELECT count(*) FROM users WHERE did=$1 AND handle='another.example.com'`, other))
}

func TestPostV2Hydration_UnknownAuthor_IndexesResolvedIdentity(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	f := newPostV2HydrationFixture(t, db, &identity.Identity{
		DID: pv2Other, Handle: "resolved-author.test", PDSURL: bridgedTestNativePDS,
	})
	ctx := context.Background()
	const rkey = "pv2hydrateauthor"
	uri := pv2URI(pv2Other, rkey)

	require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(
		pv2Other, "create", rkey, testkit.TID(), "bafyreipv2hydrateauthor", time.Now().UnixMicro(),
		pv2Record(pv2Community, "resolved author", "profile arrived through hydration"),
	)))

	var handle string
	require.NoError(t, db.QueryRow(`SELECT handle FROM users WHERE did = $1`, pv2Other).Scan(&handle))
	assert.Equal(t, "resolved-author.test", handle)

	views, err := postgres.NewPostRepository(db).GetViewsByURIs(ctx, []string{uri}, pv2Other)
	require.NoError(t, err)
	view := views[uri]
	require.NotNil(t, view)
	require.NotNil(t, view.Author)
	assert.Equal(t, pv2Other, view.Author.DID)
	assert.Equal(t, "resolved-author.test", view.Author.Handle)
}

func TestPostV2Hydration_MismatchedResolvedDID_DoesNotHydrate(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	f := newPostV2HydrationFixture(t, db, &identity.Identity{
		DID: pv2Author, Handle: invalidHandle, PDSURL: bridgedTestNativePDS,
	})
	ctx := context.Background()
	const rkey = "pv2hydratemismatch"
	uri := pv2URI(pv2Other, rkey)

	require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(
		pv2Other, "create", rkey, testkit.TID(), "bafyreipv2hydratemismatch", time.Now().UnixMicro(),
		pv2Record(pv2Community, "unverified author", "the post still indexes"),
	)))

	assert.Zero(t, countRows(t, db, `SELECT count(*) FROM users WHERE did = $1`, pv2Other))
	assert.Equal(t, 1, countRows(t, db, `SELECT count(*) FROM posts WHERE uri = $1`, uri))

	views, err := postgres.NewPostRepository(db).GetViewsByURIs(ctx, []string{uri}, pv2Other)
	require.NoError(t, err)
	view := views[uri]
	require.NotNil(t, view)
	require.NotNil(t, view.Author)
	assert.Equal(t, pv2Other, view.Author.DID)
	assert.Equal(t, pv2Other, view.Author.Handle,
		"an unhydrated author falls back to its DID; handle.invalid must not be persisted")
}
