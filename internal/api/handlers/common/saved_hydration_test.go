package common

import (
	"bytes"
	"errors"
	"log"
	"testing"

	"github.com/stretchr/testify/assert"

	"Coves/internal/core/comments"
	"Coves/internal/core/posts"
)

func TestSavedHydrationVotePrivacy(t *testing.T) {
	req := signedInVoteRequest()
	const comment = "at://did:plc:author/social.coves.community.comment/secret-comment"
	service := &recordingVoteService{err: errors.New("raw-diagnostic " + upvotedSubjectURI + " " + comment + " private-key private-cid private-version private-token")}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	PopulateViewerVoteState(req.Context(), req, service, []voteFeedPost{{post: &posts.PostView{URI: upvotedSubjectURI}}})
	PopulateCommentViewerVoteState(req, service, []*comments.CommentView{{URI: comment}})
	for _, secret := range []string{"did:plc:viewer", "did:plc:author", "upvoted", "secret-comment", "raw-diagnostic", "private-key", "private-cid", "private-version", "private-token"} {
		assert.NotContains(t, logs.String(), secret)
	}
}
