//go:build integration

package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"Coves/internal/config"
	"Coves/internal/core/saves"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"
)

func TestCreateBookmarkViewerBlock(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	const viewer, author = "did:plc:bookmarkviewer", "did:plc:bookmarkauthor"
	fixtures.User(t, db, "viewer.test", viewer)
	community, err := fixtures.Community(ctx, db, testkit.UniqueIDWithPrefix(t, "bookmark"), "bookmarkowner")
	require.NoError(t, err)
	subject := fixtures.Post(t, db, community, author, "test", 1, time.Now())
	a, handler := savesWiredHandler(t, config.SavesConfig{
		AuthorizationEnabled: true, ConsentVersion: "saves-consent-draft-1",
		CredentialKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	})
	a.oauthHandler = handler
	a.postRepo = postgres.NewPostRepository(db)
	service, ok := a.createBookmarkHandler().Service.(*saves.SaveService)
	require.True(t, ok)
	visible, err := service.Provisioner.Visible(ctx, subject, viewer)
	require.NoError(t, err)
	require.True(t, visible)
	_, err = db.ExecContext(ctx, `INSERT INTO user_blocks(blocker_did,blocked_did,record_uri,record_cid) VALUES ($1,$2,$3,'blockcid')`, viewer, author, "at://"+viewer+"/social.coves.actor.block/block")
	require.NoError(t, err)
	visible, err = service.Provisioner.Visible(ctx, subject, viewer)
	require.NoError(t, err)
	require.False(t, visible)
}
