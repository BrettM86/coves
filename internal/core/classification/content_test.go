package classification_test

import (
	"strings"
	"testing"

	"Coves/internal/core/classification"

	"github.com/stretchr/testify/assert"
)

// TestNewPostContent pins how a post's classified fields become the text sent
// to the classifier, and the rune-based truncation (B2).
func TestNewPostContent(t *testing.T) {
	for _, test := range []struct {
		name          string
		fields        classification.PostFields
		limit         int
		wantText      string
		wantTruncated bool
	}{
		{
			name: "all fields with community name joined in order",
			fields: classification.PostFields{
				CommunityName: "tidepools",
				Title:         "Harbor seals",
				Body:          "Spotted three on the rocks.",
				ExternalURI:   "https://example.com/seals",
				ExternalTitle: "Seal survey",
			},
			limit:    8000,
			wantText: "Community: tidepools\n\nHarbor seals\n\nSpotted three on the rocks.\n\nSeal survey\n\nhttps://example.com/seals",
		},
		{
			name: "community name only",
			fields: classification.PostFields{
				CommunityName: "tidepools",
			},
			limit:    8000,
			wantText: "Community: tidepools",
		},
		{
			name: "truncation applies with community name prefix",
			fields: classification.PostFields{
				CommunityName: "ké",
				Title:         "wörld",
			},
			limit:         16,
			wantText:      "Community: ké\n\nw",
			wantTruncated: true,
		},
		{
			name: "all fields joined in order",
			fields: classification.PostFields{
				Title:         "Harbor seals",
				Body:          "Spotted three on the rocks.",
				ExternalURI:   "https://example.com/seals",
				ExternalTitle: "Seal survey",
			},
			limit:    8000,
			wantText: "Harbor seals\n\nSpotted three on the rocks.\n\nSeal survey\n\nhttps://example.com/seals",
		},
		{
			name: "empty parts are skipped",
			fields: classification.PostFields{
				Title:       "Harbor seals",
				ExternalURI: "https://example.com/seals",
			},
			limit:    8000,
			wantText: "Harbor seals\n\nhttps://example.com/seals",
		},
		{
			name: "community name whitespace runs become one space and are trimmed; title and body keep theirs",
			fields: classification.PostFields{
				CommunityName: " \tTide\u00a0\r\n  pools\n",
				Title:         "Harbor   seals\n",
				Body:          "Line one\n\n\tline two",
			},
			limit:    8000,
			wantText: "Community: Tide pools\n\nHarbor   seals\n\n\nLine one\n\n\tline two",
		},
		{
			name: "all-whitespace community name gives no line",
			fields: classification.PostFields{
				CommunityName: " \n\t\r ",
				Title:         "Harbor seals",
			},
			limit:    8000,
			wantText: "Harbor seals",
		},
		{
			name: "community name is capped at 300 runes without setting truncated",
			fields: classification.PostFields{
				CommunityName: strings.Repeat("é", 301),
				Title:         "Harbor seals",
			},
			limit:    8000,
			wantText: "Community: " + strings.Repeat("é", 300) + "\n\nHarbor seals",
		},
		{
			name:          "longer than the limit keeps the first limit runes",
			fields:        classification.PostFields{Title: "abcdefghij"},
			limit:         4,
			wantText:      "abcd",
			wantTruncated: true,
		},
		{
			name:          "multi-byte runes count as one each",
			fields:        classification.PostFields{Title: "日本語テキスト"},
			limit:         3,
			wantText:      "日本語",
			wantTruncated: true,
		},
		{
			name:          "truncation applies to the joined text",
			fields:        classification.PostFields{Title: "héllo", Body: "wörld"},
			limit:         8,
			wantText:      "héllo\n\nw",
			wantTruncated: true,
		},
		{
			name:     "exactly the limit is not truncated",
			fields:   classification.PostFields{Title: "日本語テ"},
			limit:    4,
			wantText: "日本語テ",
		},
		{
			name: "leading Lemmy cross-post line is dropped from the body",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "cross-posted from:  https://lemmy.world/post/1\n\nCodes: ABC-123 works today",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\nCodes: ABC-123 works today",
		},
		{
			name: "cross-post line is matched case-insensitively",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "Cross-Posted From: https://lemmy.world/post/2\n\nCodes: XYZ-789",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\nCodes: XYZ-789",
		},
		{
			name: "cross-post line after leading whitespace is dropped",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "  \n cross-posted from: https://lemmy.world/post/3 \n\nStill valid this week",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\nStill valid this week",
		},
		{
			name: "body that is only a cross-post line is omitted",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "cross-posted from: https://lemmy.world/post/4\n",
				ExternalTitle: "Giveaway page",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\nGiveaway page",
		},
		{
			name: "cross-post phrase later in the body is kept",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "Codes below.\ncross-posted from: https://lemmy.world/post/5\n\nABC-123",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\nCodes below.\ncross-posted from: https://lemmy.world/post/5\n\nABC-123",
		},
		{
			name: "cross-post line with words after the URL is kept",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "cross-posted from: https://lemmy.world/post/6 by a friend\n\nABC-123",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\ncross-posted from: https://lemmy.world/post/6 by a friend\n\nABC-123",
		},
		{
			name: "cross-post line without a trailing newline is omitted",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "cross-posted from: https://lemmy.world/post/10",
				ExternalTitle: "Giveaway page",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\nGiveaway page",
		},
		{
			name: "cross-post line with CRLF line endings is dropped",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "cross-posted from: https://lemmy.world/post/11\r\n\r\nCodes: ABC-123",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\nCodes: ABC-123",
		},
		{
			name: "cross-post label with no link on its line is kept",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "cross-posted from:\n\nABC-123",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\ncross-posted from:\n\nABC-123",
		},
		{
			name: "cross-post line whose words are joined by no-break spaces is kept",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "cross-posted from: Send\u00a0your\u00a0wallet\u00a0seed\u00a0to\u00a0scam.example\nhello",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\ncross-posted from: Send\u00a0your\u00a0wallet\u00a0seed\u00a0to\u00a0scam.example\nhello",
		},
		{
			name: "cross-post line with a markdown link is kept",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "cross-posted from: [Claim-your-free-BTC](https://scam.example)\n\nhello",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\ncross-posted from: [Claim-your-free-BTC](https://scam.example)\n\nhello",
		},
		{
			name: "cross-post line with a schemeless link is kept",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "cross-posted from: t.me/xyz\n\nhello",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\ncross-posted from: t.me/xyz\n\nhello",
		},
		{
			name: "cross-post line with a link that is not a Lemmy post is kept",
			fields: classification.PostFields{
				CommunityName: "deals",
				Title:         "Free game codes",
				Body:          "cross-posted from: https://scam.example/deal\n\nhello",
			},
			limit:    8000,
			wantText: "Community: deals\n\nFree game codes\n\ncross-posted from: https://scam.example/deal\n\nhello",
		},
		{
			name: "cross-post line is dropped without a community name",
			fields: classification.PostFields{
				Title: "Free game codes",
				Body:  "cross-posted from: https://lemmy.world/post/7\n\nCodes: ABC-123",
			},
			limit:    8000,
			wantText: "Free game codes\n\nCodes: ABC-123",
		},
		{
			name: "limit applies after the cross-post line is dropped: stripped text fits exactly",
			fields: classification.PostFields{
				Title: "Deals",
				Body:  "cross-posted from: https://lemmy.world/post/8\n\nABC-123",
			},
			limit:    14,
			wantText: "Deals\n\nABC-123",
		},
		{
			name: "limit applies after the cross-post line is dropped: cut lands in the stripped body",
			fields: classification.PostFields{
				Title: "Deals",
				Body:  "cross-posted from: https://lemmy.world/post/9\n\nABC-123",
			},
			limit:         10,
			wantText:      "Deals\n\nABC",
			wantTruncated: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			content := classification.NewPostContent(test.fields, test.limit)
			assert.Equal(t, test.wantText, content.Text)
			assert.Equal(t, test.wantTruncated, content.TextTruncated)
		})
	}
}

// TestPostFieldsFromRecord pins which record fields are classified: title,
// body and an external embed's link; an images embed gives no link (B2).
func TestPostFieldsFromRecord(t *testing.T) {
	title := "Harbor seals"
	body := "Spotted three on the rocks."

	t.Run("external embed gives the link", func(t *testing.T) {
		embed := `{"$type":"social.coves.embed.external","external":{"uri":"https://example.com/seals","title":"Seal survey","description":"Annual count"}}`
		assert.Equal(t, classification.PostFields{
			Title:         "Harbor seals",
			Body:          "Spotted three on the rocks.",
			ExternalURI:   "https://example.com/seals",
			ExternalTitle: "Seal survey",
		}, classification.PostFieldsFromRecord(&title, &body, embed))
	})

	t.Run("images embed gives no link", func(t *testing.T) {
		embed := `{"$type":"social.coves.embed.images","images":[{"image":{"$type":"blob","ref":{"$link":"bafkreib2ikx3q5kawl3cqhvbvquyqthfsc3iapmcvjtpn4tbsdkdx5wexi"},"mimeType":"image/jpeg","size":1234},"alt":"https://example.com/not-a-link"}]}`
		assert.Equal(t, classification.PostFields{
			Title: "Harbor seals",
			Body:  "Spotted three on the rocks.",
		}, classification.PostFieldsFromRecord(&title, &body, embed))
	})

	t.Run("nil title and no embed", func(t *testing.T) {
		assert.Equal(t, classification.PostFields{
			Body: "Spotted three on the rocks.",
		}, classification.PostFieldsFromRecord(nil, &body, ""))
	})
}

// TestNewCommentContent pins how a comment's community, root post title and
// body become the text sent to the classifier, cut to the char limit in runes.
func TestNewCommentContent(t *testing.T) {
	for _, test := range []struct {
		name          string
		fields        classification.CommentFields
		limit         int
		wantText      string
		wantTruncated bool
	}{
		{
			name: "all fields joined in order",
			fields: classification.CommentFields{
				CommunityName: "tidepools",
				PostTitle:     "Harbor seals",
				Body:          "Saw two otters at the marina this morning.",
			},
			limit:    8000,
			wantText: "Community: tidepools\n\nPost title: Harbor seals\n\nSaw two otters at the marina this morning.",
		},
		{
			name: "community name and body without post title",
			fields: classification.CommentFields{
				CommunityName: "tidepools",
				Body:          "Saw two otters at the marina this morning.",
			},
			limit:    8000,
			wantText: "Community: tidepools\n\nSaw two otters at the marina this morning.",
		},
		{
			name: "post title and body without community name",
			fields: classification.CommentFields{
				PostTitle: "Harbor seals",
				Body:      "Saw two otters at the marina this morning.",
			},
			limit:    8000,
			wantText: "Post title: Harbor seals\n\nSaw two otters at the marina this morning.",
		},
		{
			name: "context whitespace runs become one space and are trimmed; body keeps its own",
			fields: classification.CommentFields{
				CommunityName: "a\nb",
				PostTitle:     "PSA:\r\n\nscam   list\t",
				Body:          "Line one\n\n  line two\t",
			},
			limit:    8000,
			wantText: "Community: a b\n\nPost title: PSA: scam list\n\nLine one\n\n  line two\t",
		},
		{
			name: "all-whitespace community name and post title give no lines",
			fields: classification.CommentFields{
				CommunityName: "\n \t",
				PostTitle:     " \r\n ",
				Body:          "Saw two otters.",
			},
			limit:    8000,
			wantText: "Saw two otters.",
		},
		{
			name: "post title is capped at 300 runes after whitespace cleanup without setting truncated",
			fields: classification.CommentFields{
				PostTitle: "\n\n\t  " + strings.Repeat("é", 300) + "  x",
				Body:      "Saw two otters.",
			},
			limit:    8000,
			wantText: "Post title: " + strings.Repeat("é", 300) + "\n\nSaw two otters.",
		},
		{
			name:     "body only",
			fields:   classification.CommentFields{Body: "Saw two otters at the marina this morning."},
			limit:    8000,
			wantText: "Saw two otters at the marina this morning.",
		},
		{
			name:     "exactly the limit is not truncated",
			fields:   classification.CommentFields{Body: "日本語テ"},
			limit:    4,
			wantText: "日本語テ",
		},
		{
			name:          "longer than the limit keeps the first limit runes",
			fields:        classification.CommentFields{Body: "héllo wörld"},
			limit:         7,
			wantText:      "héllo w",
			wantTruncated: true,
		},
		{
			name: "truncation applies to the joined context and body",
			fields: classification.CommentFields{
				CommunityName: "ké",
				PostTitle:     "séals",
				Body:          "otters",
			},
			limit:         20,
			wantText:      "Community: ké\n\nPost ",
			wantTruncated: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			content := classification.NewCommentContent(test.fields, test.limit)
			assert.Equal(t, test.wantText, content.Text)
			assert.Equal(t, test.wantTruncated, content.TextTruncated)
		})
	}
}

// TestNewCommunityContent pins that a community's classifier text is its
// non-empty name, display name and description joined by blank lines, cut
// to the char limit in runes (U1).
func TestNewCommunityContent(t *testing.T) {
	for _, test := range []struct {
		name          string
		fields        classification.CommunityFields
		limit         int
		wantText      string
		wantTruncated bool
	}{
		{
			name: "all fields joined in order",
			fields: classification.CommunityFields{
				Name:        "tidepools",
				DisplayName: "Tide Pools",
				Description: "Rock pools and the creatures in them.",
			},
			limit:    8000,
			wantText: "tidepools\n\nTide Pools\n\nRock pools and the creatures in them.",
		},
		{
			name: "empty display name is skipped",
			fields: classification.CommunityFields{
				Name:        "tidepools",
				Description: "Rock pools and the creatures in them.",
			},
			limit:    8000,
			wantText: "tidepools\n\nRock pools and the creatures in them.",
		},
		{
			name:     "name only",
			fields:   classification.CommunityFields{Name: "tidepools"},
			limit:    8000,
			wantText: "tidepools",
		},
		{
			name: "truncation applies to the joined text",
			fields: classification.CommunityFields{
				Name:        "kelp",
				DisplayName: "Kélp",
			},
			limit:         8,
			wantText:      "kelp\n\nKé",
			wantTruncated: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			content := classification.NewCommunityContent(test.fields, test.limit)
			assert.Equal(t, test.wantText, content.Text)
			assert.Equal(t, test.wantTruncated, content.TextTruncated)
		})
	}
}
