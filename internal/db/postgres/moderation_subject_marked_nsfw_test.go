//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"

	"Coves/internal/core/moderation"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestModerationTransactionSubjectMarkedNSFW: inside a moderation
// transaction, an indexed post or comment is already marked nsfw when its own
// self-labels carry an un-negated "nsfw" value or its community (a comment's
// is its root post's) carries the "nsfw" content warning. Spoiler and
// violence are not adult, and a root post's self-label does not mark its
// comments.
func TestModerationTransactionSubjectMarkedNSFW(t *testing.T) {
	for _, row := range []struct {
		name string
		// communityWarnings are the root post's community content warnings.
		communityWarnings []string
		// postLabels is the post's content_labels JSON; "" leaves it NULL.
		postLabels string
		// comment makes the subject a comment on the post.
		comment bool
		// commentLabels is the comment's content_labels JSON; "" leaves it NULL.
		commentLabels string
		// rootNotIndexed points the comment at a root post that is not indexed.
		rootNotIndexed bool
		// nestedReply makes the comment a reply to another comment on the post.
		nestedReply bool
		want        bool
	}{
		{name: "post self-labelled nsfw", postLabels: `{"values":[{"val":"nsfw"}]}`, want: true},
		{name: "post self-labelled nsfw with neg false", postLabels: `{"values":[{"val":"nsfw","neg":false}]}`, want: true},
		{name: "post self-labelled spoiler and nsfw", postLabels: `{"values":[{"val":"spoiler"},{"val":"nsfw"}]}`, want: true},
		{name: "post with a negated nsfw self-label", postLabels: `{"values":[{"val":"nsfw","neg":true}]}`, want: false},
		{name: "post with an nsfw self-label whose neg is the string true", postLabels: `{"values":[{"val":"nsfw","neg":"true"}]}`, want: false},
		{name: "post with an nsfw self-label whose neg is null", postLabels: `{"values":[{"val":"nsfw","neg":null}]}`, want: false},
		{name: "post self-labelled spoiler only", postLabels: `{"values":[{"val":"spoiler"}]}`, want: false},
		{name: "unlabelled post in an nsfw community", communityWarnings: []string{"nsfw"}, want: true},
		{name: "unlabelled post in a violence and spoilers community", communityWarnings: []string{"violence", "spoilers"}, want: false},
		{name: "post whose self-label values are not an array", postLabels: `{"values":"nsfw"}`, want: false},
		{name: "post whose self-labels are an array of numbers", postLabels: `[1,2]`, want: false},
		{name: "post whose self-label values are a single object", postLabels: `{"values":{"val":"nsfw"}}`, want: false},
		{name: "post whose self-labels are wrapped in an array", postLabels: `[{"values":[{"val":"nsfw"}]}]`, want: false},
		{name: "post whose self-label values are nested arrays", postLabels: `{"values":[[{"val":"nsfw"}]]}`, want: false},
		{name: "post whose self-label val is an array", postLabels: `{"values":[{"val":["nsfw"]}]}`, want: false},
		{name: "post with a malformed self-label beside an nsfw one", postLabels: `{"values":[{"val":123},{"val":"nsfw"}]}`, want: true},
		{name: "comment self-labelled nsfw", comment: true, commentLabels: `{"values":[{"val":"nsfw"}]}`, want: true},
		{
			name: "comment whose self-label values are a single object", comment: true,
			communityWarnings: []string{"violence"}, commentLabels: `{"values":{"val":"nsfw"}}`, want: false,
		},
		{
			name: "comment with a negated nsfw self-label", comment: true,
			communityWarnings: []string{"violence"}, commentLabels: `{"values":[{"val":"nsfw","neg":true}]}`, want: false,
		},
		{
			name: "unlabelled nested reply whose root post is in an nsfw community", comment: true,
			nestedReply: true, communityWarnings: []string{"nsfw"}, want: true,
		},
		{name: "unlabelled comment whose root post is in an nsfw community", comment: true, communityWarnings: []string{"nsfw"}, want: true},
		{
			name: "unlabelled comment under a self-labelled nsfw root post", comment: true,
			communityWarnings: []string{"violence"}, postLabels: `{"values":[{"val":"nsfw"}]}`, want: false,
		},
		{
			name: "self-labelled nsfw comment whose root post is not indexed", comment: true,
			commentLabels: `{"values":[{"val":"nsfw"}]}`, rootNotIndexed: true, want: true,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			db := testkit.DB(t)
			ctx := context.Background()
			community := visibilityCommunity(t, db, "nsfwmark")
			if row.communityWarnings != nil {
				_, err := db.ExecContext(ctx, `UPDATE communities SET content_warnings = $2 WHERE did = $1`,
					community, pq.Array(row.communityWarnings))
				require.NoError(t, err)
			}
			authorDID := "did:plc:nsfwmarkauthor"
			createTestUser(t, db, "nsfwmarkauthor.test", authorDID)
			postURI := seedVisibilityPost(t, db, community, authorDID, "3lnsfwmarkpost", "Tide pools",
				time.Date(2026, time.November, 20, 12, 0, 0, 0, time.UTC))
			if row.postLabels != "" {
				_, err := db.ExecContext(ctx, `UPDATE posts SET content_labels = $2::jsonb WHERE uri = $1`, postURI, row.postLabels)
				require.NoError(t, err)
			}
			subjectURI := postURI
			if row.comment {
				commenterDID := "did:plc:nsfwmarkcommenter"
				createTestUser(t, db, "nsfwmarkcommenter.test", commenterDID)
				rootURI := postURI
				if row.rootNotIndexed {
					rootURI = postV2URI(authorDID, "3lnsfwmarkmissing")
				}
				parentURI := rootURI
				if row.nestedReply {
					parentURI = seedClassificationComment(t, db, commenterDID, "3lnsfwmarkparent", rootURI, rootURI, "Parent reply")
				}
				subjectURI = seedClassificationComment(t, db, commenterDID, "3lnsfwmarkcmt", rootURI, parentURI, "Anemone reply")
				if row.commentLabels != "" {
					_, err := db.ExecContext(ctx, `UPDATE comments SET content_labels = $2::jsonb WHERE uri = $1`,
						subjectURI, row.commentLabels)
					require.NoError(t, err)
				}
			}

			var marked bool
			require.NoError(t, NewModerationRepository(db, fixtures.ModerationOutcomeGates(t)).InTransaction(ctx, func(ctx context.Context, tx moderation.Transaction) error {
				var err error
				marked, err = tx.SubjectMarkedNSFW(ctx, subjectURI)
				return err
			}))
			assert.Equal(t, row.want, marked)
		})
	}
}
