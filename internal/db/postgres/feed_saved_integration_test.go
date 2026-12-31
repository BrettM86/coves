//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	oauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"

	"Coves/internal/api/handlers/common"
	"Coves/internal/api/middleware"
	"Coves/internal/core/comments"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/internal/core/saves"
	"Coves/internal/db/postgres"
	"Coves/internal/db/postgres/savesindex"
	"Coves/tests/fixtures"
)

type feedSavedGrant struct{}

func (feedSavedGrant) SavesReadGrant(_ context.Context, did syntax.DID, _ string) (saves.GrantWork, error) {
	w := savedWork(did.String())
	w.GrantSessionID = "grant"
	return w, nil
}

func (feedSavedGrant) SavesReadState(ctx context.Context, w saves.GrantWork) (bool, saves.Progress, error) {
	return readySavedState(ctx, w)
}

func TestFeedSavedBatch(t *testing.T) {
	f := newLikedSubjectsFixture(t)
	db, total := postgres.CountingDatabase(t, f.db)
	repo := postgres.NewPostRepository(db, postgres.WithAccountRestrictionAuthority(fixtures.InstanceDID()))
	lookup := common.SavedLookup{Access: feedSavedGrant{}, Tokens: saves.PageTokens{4}, Targets: repo.SavedTargets, Identities: repo.SavedIdentities}
	var roots, replies []moderation.StrongRef
	for i := range 12 {
		root := f.post(t, f.communityDID, f.authorDID, fmt.Sprintf("root%d", i), likedSubjectsBase)
		roots = append(roots, root)
		replies = append(replies, f.comment(t, f.authorDID, fmt.Sprintf("reply%d", i), root, root, likedSubjectsBase))
	}
	seed := func(did string, offset int, subjects []moderation.StrongRef) {
		t.Helper()
		w := savedWork(did)
		tx, err := f.db.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		for j, subject := range subjects {
			issue, err := savesindex.Fold(t.Context(), tx, w, saves.Change{
				Operation: "create", Cursor: uint64(offset + j + 1), Space: saves.SpaceURI(w.OwnerDID), Writer: did,
				Collection: "social.coves.feed.bookmark", Key: fmt.Sprintf("key%d", offset+j), CID: "saved-cid", Subject: subject.URI, SavedAt: likedSubjectsBase,
			})
			require.NoError(t, err)
			require.Empty(t, issue)
		}
		require.NoError(t, tx.Commit())
	}
	owners := []string{f.voterDID, f.authorDID}
	for _, did := range owners {
		w := savedWork(did)
		f.exec(t, `INSERT INTO saves_enrollment_fences(owner_did,origin,incarnation) VALUES ($1,$2,$3)`, did, w.Origin, w.Incarnation)
		f.exec(t, `INSERT INTO saves_catalogue VALUES ($1,$2,$3,$4)`, did, w.Origin, w.Incarnation, w.Generation)
	}
	seed(f.voterDID, 0, roots)
	seed(f.authorDID, 0, replies)
	for _, size := range []struct {
		distinct, repeats int
		grow              bool
	}{{1, 1, false}, {1, 1, true}, {12, 1, false}, {12, 3, false}} {
		for i, did := range owners {
			if size.grow {
				extra := make([]moderation.StrongRef, 100)
				for j := range extra {
					extra[j].URI = fmt.Sprintf("at://did:plc:writer/social.coves.community.postv2/extra%d", j)
				}
				seed(did, len(roots), extra)
			}
			t.Run(fmt.Sprintf("owner%d/%+v", i, size), func(t *testing.T) {
				var page []*posts.PostView
				var answers []*comments.CommentView
				for range size.repeats {
					for j := range size.distinct {
						page = append(page, &posts.PostView{URI: roots[j].URI, CID: roots[j].CID})
						answers = append(answers, &comments.CommentView{URI: replies[j].URI, CID: replies[j].CID, Post: &comments.CommentRef{URI: roots[j].URI, CID: roots[j].CID}})
					}
				}
				ctx := middleware.SetTestUserDID(t.Context(), did)
				ctx = middleware.SetTestOAuthSession(ctx, &oauth.ClientSessionData{AccountDID: syntax.DID(did), SessionID: "browser"})
				before := total()
				lookup.Populate(httptest.NewRequestWithContext(ctx, "GET", "/", nil), page, answers)
				for j := range page {
					require.NotNil(t, page[j].Viewer)
					require.NotNil(t, answers[j].Viewer)
					require.Equal(t, new(i == 0), page[j].Viewer.Saved)
					require.Equal(t, new(i == 1), answers[j].Viewer.Saved)
				}
				require.LessOrEqual(t, total()-before, 2, "one visibility and one identity batch for %+v", size)
			})
		}
	}
}
