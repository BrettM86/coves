package comments

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSavedHydrationUnindexedCommentAuthor(t *testing.T) {
	const uri = "at://did:plc:unindexed/social.coves.community.comment/privatekey"
	const root = "at://did:plc:author/social.coves.community.postv2/root"
	repo := newMockCommentRepo()
	comment := createTestComment(uri, "did:plc:unindexed", "", root, root, 0)
	repo.comments[uri] = comment
	service := NewCommentService(repo, newMockUserRepo(), newMockPostRepo(), nil, nil, nil, nil)
	ordinary, _, err := service.GetCommentViewsByURIs(t.Context(), []string{uri}, "viewer")
	require.NoError(t, err)
	require.Empty(t, ordinary[uri].Author.Handle)

	labels, embed, facets := `{"values":"wrong"}`, `[]`, `{}`
	comment.ContentLabels, comment.Embed, comment.ContentFacets = &labels, &embed, &facets
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prior)
	views, _, err := service.GetCommentViewsByURIs(WithPrivateHydration(t.Context()), []string{uri}, "viewer")
	require.NoError(t, err)
	require.NotNil(t, views[uri])
	assert.Equal(t, "handle.invalid", views[uri].Author.Handle)
	record, ok := views[uri].Record.(*CommentRecord)
	require.True(t, ok)
	assert.Nil(t, record.Labels)
	assert.NotContains(t, logs.String(), "privatekey")
	assert.NotContains(t, logs.String(), "json: cannot unmarshal")
}

func TestSavedHydrationCommentEmptiness(t *testing.T) {
	for _, raw := range []string{`{"saved":false}`, `{"saved":true,"saveVersion":"comment-version"}`} {
		var viewer CommentViewerState
		require.NoError(t, json.Unmarshal([]byte(raw), &viewer))
		require.False(t, viewer.IsEmpty(), raw)
		encoded, err := json.Marshal(viewer)
		require.NoError(t, err)
		require.JSONEq(t, raw, string(encoded))
	}
}

func TestSavedHydrationUnknownThreadRoot(t *testing.T) {
	users, communities := newMockUserRepo(), newMockCommunityRepo()
	author, community, viewer := "did:plc:author", "did:plc:community", "did:plc:viewer"
	_, err := users.Create(t.Context(), createTestUser(author, "author.test"))
	require.NoError(t, err)
	_, err = communities.Create(t.Context(), createTestCommunity(community, "c-test.coves.social"))
	require.NoError(t, err)
	service := NewCommentService(newMockCommentRepo(), users, newMockPostRepo(), communities, nil, nil, nil).(*commentService)
	post := createTestPost("at://did:plc:author/social.coves.community.postv2/root", author, community)
	raw, err := json.Marshal(service.buildPostView(t.Context(), post, &viewer).Viewer)
	require.NoError(t, err)
	require.NotContains(t, string(raw), `"saved"`)
	require.NotContains(t, string(raw), `"saveVersion"`)
}
