//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"

	"Coves/internal/api/handlers/actor"
	"Coves/internal/api/middleware"
	"Coves/internal/core/accountstatus"
	"Coves/internal/core/comments"
	"Coves/internal/core/moderation"
	"Coves/internal/core/saves"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/internal/db/postgres/savesindex"
	"Coves/tests/fixtures"
	"Coves/tests/fixtures/accountstatusfixture"
)

func savedWork(owner string) saves.GrantWork {
	return saves.GrantWork{OwnerDID: syntax.DID(owner), Origin: "https://site.test", Incarnation: "91cdcefc-52ec-43fc-b101-50252d8d80f8", Generation: 1}
}

func readySavedState(context.Context, saves.GrantWork) (bool, saves.Progress, error) {
	return true, saves.Progress{Authorized: true, Backfilled: true, Applied: true}, nil
}

type failedSavedAuthors struct{ users.UserRepository }

func (failedSavedAuthors) GetByDIDs(context.Context, []string) (map[string]*users.User, error) {
	return nil, errors.New("private author lookup")
}

func TestSavedHydrationAuthorFailure(t *testing.T) {
	f := newLikedSubjectsFixture(t)
	root := f.post(t, f.communityDID, f.authorDID, "thread", likedSubjectsBase)
	reply := f.comment(t, f.authorDID, "reply", root, root, likedSubjectsBase)
	repo := postgres.NewPostRepository(f.db, postgres.WithAccountRestrictionAuthority(fixtures.InstanceDID()))
	service := comments.NewCommentService(f.repository, failedSavedAuthors{}, repo, nil, nil, nil, nil)
	ordinary, _, err := service.GetCommentViewsByURIs(t.Context(), []string{reply.URI}, f.voterDID)
	require.NoError(t, err)
	require.NotNil(t, ordinary[reply.URI])
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prior)
	h := actor.SavedHydrator{ReadState: readySavedState, Targets: repo.SavedTargets, Posts: repo.GetViewsByURIs, Comments: service.GetCommentViewsByURIs, Identities: repo.SavedIdentities}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(middleware.SetTestUserDID(req.Context(), f.voterDID))
	_, err = h.Hydrate(req, savedWork(f.voterDID), saves.Page{SyncState: "ready", Items: []saves.PageItem{{Subject: reply.URI}}})
	require.ErrorIs(t, err, saves.ErrScopeRetry)
	require.NotContains(t, logs.String(), "private author lookup")
}

func TestSavedHydrationVisibility(t *testing.T) {
	f := newLikedSubjectsFixture(t)
	at := likedSubjectsBase
	blocked := likedSubjectsUser(t, f.db, "blocked")
	f.exec(t, `INSERT INTO user_blocks(blocker_did,blocked_did,record_uri,record_cid) VALUES($1,$2,$3,'blockcid')`, f.voterDID, blocked, "at://"+f.voterDID+"/social.coves.actor.block/block")
	public := f.post(t, f.communityDID, f.authorDID, "public", at)
	parent := f.comment(t, f.authorDID, "parent", public, public, at)
	visible := f.comment(t, f.authorDID, "visible", public, parent, at)
	removed := f.comment(t, f.authorDID, "removed", public, public, at)
	f.removeComment(t, removed)
	blockedComment := f.comment(t, blocked, "blockedcomment", public, public, at)
	privatePlace, _ := moderationPostActors(t, f.db)
	private := f.post(t, privatePlace, f.authorDID, "waspublic", at)
	f.exec(t, `UPDATE communities SET visibility='private' WHERE did=$1`, privatePlace)
	removedPost := f.post(t, f.communityDID, f.authorDID, "removedpost", at)
	removeIndexedModerationPost(t, newPostgresModerationService(t, f.db), removedPost)
	page := saves.Page{SyncState: "ready"}
	add := func(ref moderation.StrongRef) {
		page.Items = append(page.Items, saves.PageItem{Subject: ref.URI, SavedAt: at, SaveVersion: "observed"})
	}
	add(public)
	add(visible)
	add(removed)
	add(blockedComment)
	add(f.comment(t, f.authorDID, "underblocked", public, blockedComment, at))
	deleted := f.comment(t, f.authorDID, "deleted", public, public, at)
	f.exec(t, `UPDATE comments SET deleted_at=NOW() WHERE uri=$1`, deleted.URI)
	add(f.comment(t, f.authorDID, "underdeleted", public, deleted, at))
	restricted := likedSubjectsUser(t, f.db, "restricted")
	restrictedParent := f.comment(t, restricted, "restricted", public, public, at)
	accountstatusfixture.Set(t, f.db, restricted, accountstatus.Takendown)
	add(f.comment(t, f.authorDID, "underrestricted", public, restrictedParent, at))
	add(f.comment(t, f.authorDID, "hiddenparent", public, removed, at))
	add(f.comment(t, f.authorDID, "crosscommunity", public, private, at))
	hidden := f.comment(t, f.authorDID, "hidden", public, public, at)
	f.exec(t, `UPDATE comments SET hide_reason='community_ban' WHERE uri=$1`, hidden.URI)
	add(f.comment(t, f.authorDID, "underhidden", public, hidden, at))
	for i, root := range []moderation.StrongRef{private, removedPost, f.pendingPost(t, f.voterDID, "ownpending", at), f.pendingPost(t, f.authorDID, "pending", at), f.post(t, f.communityDID, blocked, "blocked", at)} {
		add(root)
		add(f.comment(t, f.authorDID, fmt.Sprintf("reply%d", i), root, root, at))
	}

	// No votes exist: eligibility must be resolved from the supplied page.
	repo := postgres.NewPostRepository(f.db, postgres.WithAccountRestrictionAuthority(fixtures.InstanceDID()))
	service := comments.NewCommentService(f.repository, postgres.NewUserRepository(f.db), repo, nil, nil, nil, nil)
	h := actor.SavedHydrator{ReadState: readySavedState, Targets: repo.SavedTargets, Posts: repo.GetViewsByURIs, Comments: service.GetCommentViewsByURIs, Identities: repo.SavedIdentities, Tokens: saves.PageTokens{1}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(middleware.SetTestUserDID(req.Context(), f.voterDID))
	result, err := h.Hydrate(req, savedWork(f.voterDID), page)
	require.NoError(t, err)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	var out struct {
		Items []struct {
			Subject string
			View    json.RawMessage
		}
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Items, len(page.Items))
	var post, reply struct{ Post, Comment, Root struct{ URI string } }
	require.NoError(t, json.Unmarshal(out.Items[0].View, &post))
	require.NoError(t, json.Unmarshal(out.Items[1].View, &reply))
	require.Equal(t, public.URI, post.Post.URI)
	require.Equal(t, visible.URI, reply.Comment.URI)
	require.Equal(t, public.URI, reply.Root.URI)
	for _, item := range out.Items[2:] {
		require.JSONEq(t, `{"$type":"social.coves.actor.getSaved#unavailableItem"}`, string(item.View), item.Subject)
	}
}

func TestSavedHydrationScopedIdentities(t *testing.T) {
	f := newLikedSubjectsFixture(t)
	owner, peer := savedWork(f.voterDID), savedWork(f.authorDID)
	old := owner
	old.Generation++
	for _, w := range []saves.GrantWork{owner, peer, old} {
		f.exec(t, `INSERT INTO saves_enrollment_fences(owner_did,origin,incarnation) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, w.OwnerDID.String(), w.Origin, w.Incarnation)
		f.exec(t, `INSERT INTO saves_catalogue VALUES ($1,$2,$3,$4)`, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation)
	}
	const root = "at://did:plc:writer/social.coves.community.postv2/thread"
	const other = "at://did:plc:writer/social.coves.community.postv2/other"
	tx, err := f.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	for i, row := range []struct {
		work         saves.GrantWork
		key, subject string
	}{
		{owner, "first", root}, {owner, "second", root}, {owner, "unrequested", other}, {peer, "foreign", root}, {old, "obsolete", root},
	} {
		w := row.work
		issue, err := savesindex.Fold(t.Context(), tx, w, saves.Change{Operation: "create", Cursor: uint64(i + 1), Space: saves.SpaceURI(w.OwnerDID), Writer: w.OwnerDID.String(), Collection: "social.coves.feed.bookmark", Key: row.key, CID: "cid-" + row.key, Subject: row.subject, SavedAt: likedSubjectsBase})
		require.NoError(t, err)
		require.Empty(t, issue)
	}
	require.NoError(t, tx.Commit())
	got, err := postgres.NewPostRepository(f.db).SavedIdentities(t.Context(), owner, []string{root})
	require.NoError(t, err)
	require.ElementsMatch(t, []saves.Identity{{Key: "first", CID: "cid-first"}, {Key: "second", CID: "cid-second"}}, got[root])
	require.NotContains(t, got, other)
}
