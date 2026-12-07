//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const contentLabelCollection = "social.coves.community.contentLabel"

// contentLabelView is one served moderation content label
// (social.coves.moderation.defs#contentLabelView).
type contentLabelView struct {
	Value   string `json:"value"`
	Sources []struct {
		AuthorityDID string `json:"authorityDid"`
		Scope        struct {
			Kind         string `json:"kind"`
			CommunityDID string `json:"communityDid"`
		} `json:"scope"`
	} `json:"sources"`
}

// contentLabelRecordKey derives a contentLabel record key independently of
// the AppView: unpadded lowercase base32 of SHA-256 over "<subjectURI>#<value>".
func contentLabelRecordKey(subjectURI, value string) string {
	digest := sha256.Sum256([]byte(subjectURI + "#" + value))
	return strings.ToLower(subjectRkeyEncoding.EncodeToString(digest[:]))
}

// contentLabelRecord builds a community's nsfw mark on a post or comment.
func contentLabelRecord(subject strongRef) map[string]any {
	return map[string]any{
		"$type":     contentLabelCollection,
		"subject":   map[string]any{"uri": subject.URI, "cid": subject.CID},
		"val":       "nsfw",
		"createdAt": time.Now().UTC().Format(time.RFC3339),
	}
}

// communityMarked reports whether labels serve nsfw with exactly one source:
// the community's own mark.
func communityMarked(labels []contentLabelView, communityDID string) bool {
	for _, label := range labels {
		if label.Value != "nsfw" || len(label.Sources) != 1 {
			continue
		}
		source := label.Sources[0]
		if source.AuthorityDID == communityDID && source.Scope.Kind == "community" && source.Scope.CommunityDID == communityDID {
			return true
		}
	}
	return false
}

// TestCommunityContentLabelIngestion proves a community marks a post and a
// comment in its own thread NSFW by writing contentLabel records to its own
// repo. Every write goes to the PDS; every observation is a public read:
//
//	post mark    → post.get serves the post's nsfw label from the community
//	comment mark → getComments serves the comment's nsfw label from the community
//
// coves:ingestion-contract social.coves.community.contentLabel
func TestCommunityContentLabelIngestion(t *testing.T) {
	p := newPipeline(t)

	author := p.IndexedAccount(t, "ccl")
	commenter := p.IndexedAccount(t, "cclc")
	community := indexedCommunity(t, p, "ccl", author.DID)
	post := indexedPost(t, p, community, author, "a post its community marks nsfw")

	commentRKey := testkit.TID()
	commentAt := commentURI(commenter.DID, commentRKey)
	commentRec := commenter.PutRecord(t, commentCollection, commentRKey, commentRecord(post, post, "a comment its community marks nsfw"))
	comment := strongRef{URI: commentAt, CID: commentRec.CID}

	community.PutRecord(t, contentLabelCollection, contentLabelRecordKey(post.URI, "nsfw"), contentLabelRecord(post))
	community.PutRecord(t, contentLabelCollection, contentLabelRecordKey(comment.URI, "nsfw"), contentLabelRecord(comment))

	p.FreshReadQuota(t, "community-content-label-post")
	var served postView
	p.Await(t, "post.get to serve the community's nsfw mark on the post", func() (bool, error) {
		view, err := p.Post(context.Background(), post.URI)
		if err != nil {
			return false, err
		}
		served = view
		return view.Moderation != nil && communityMarked(view.Moderation.ContentLabels, community.DID), nil
	}, withReadCadence())
	require.NotNil(t, served.Moderation)
	assert.Equal(t, "clear", served.Moderation.State)
	assert.NotNil(t, served.Record, "a marked post still serves its content")

	p.FreshReadQuota(t, "community-content-label-comment")
	var markedComment commentView
	p.Await(t, "getComments to serve the community's nsfw mark on the comment", func() (bool, error) {
		thread, err := p.Thread(context.Background(), post.URI, nil)
		if done, err := testkit.PendingIfNotFound(err); !done || err != nil {
			return done, err
		}
		node, ok := thread.find(commentAt)
		if !ok {
			return false, nil
		}
		markedComment = node.Comment
		return node.Comment.Moderation != nil && communityMarked(node.Comment.Moderation.ContentLabels, community.DID), nil
	}, withReadCadence())
	require.NotNil(t, markedComment.Moderation)
	assert.Equal(t, "clear", markedComment.Moderation.State)
	assert.False(t, markedComment.IsDeleted, "a marked comment is not removed")
}
