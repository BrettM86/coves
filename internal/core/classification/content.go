package classification

import (
	"encoding/json"
	"regexp"
	"strings"

	"Coves/internal/atproto/embedblobs"
)

// PostFields are the classified fields of a post record.
type PostFields struct {
	CommunityName string
	Title         string
	Body          string
	ExternalURI   string
	ExternalTitle string
}

// externalLink is the link part of an external embed.
type externalLink struct {
	Type     string `json:"$type"`
	External struct {
		URI   string `json:"uri"`
		Title string `json:"title"`
	} `json:"external"`
}

// PostFieldsFromRecord extracts the classified fields from a post record:
// title, body and the link URI and title of an external embed, or of the
// external attachment of an imagesWithAttachment embed. Other embeds, and an
// embed that does not decode, give no link.
func PostFieldsFromRecord(title, body *string, embedJSON string) PostFields {
	var fields PostFields
	if title != nil {
		fields.Title = *title
	}
	if body != nil {
		fields.Body = *body
	}
	if embedJSON == "" {
		return fields
	}
	var embed struct {
		externalLink
		Attachment externalLink `json:"attachment"`
	}
	if err := json.Unmarshal([]byte(embedJSON), &embed); err != nil {
		return fields
	}
	link := embed.externalLink
	if embed.Type == embedblobs.TypeImagesWithAttachment {
		link = embed.Attachment
	}
	if link.Type != embedblobs.TypeExternal {
		return fields
	}
	fields.ExternalURI = link.External.URI
	fields.ExternalTitle = link.External.Title
	return fields
}

// Content is what a classifier is asked about.
type Content struct {
	Text          string
	TextTruncated bool
	Images        []Image
}

// NewPostContent builds the classifier content for a post: an optional
// community context line (cleaned by contextLine) followed by the non-empty
// parts title, body (without a leading Lemmy cross-post line, see
// withoutCrossPostLine), external title and external URI joined by blank
// lines, cut to charLimit runes. TextTruncated reports that runes were dropped
// by that final cut.
func NewPostContent(fields PostFields, charLimit int) Content {
	parts := make([]string, 0, 5)
	if community := contextLine(fields.CommunityName); community != "" {
		parts = append(parts, "Community: "+community)
	}
	parts = append(parts, fields.Title, withoutCrossPostLine(fields.Body), fields.ExternalTitle, fields.ExternalURI)
	return joinedContent(parts, charLimit)
}

// crossPostLine matches, case-insensitively, a Lemmy "cross-posted from:
// <link>" line at the very start of a body, after optional whitespace,
// together with the whitespace that follows it. The line must hold exactly one
// Lemmy post link after the colon (http or https, an ASCII host with an
// optional port, then /post/ and a number); any other line is kept.
var crossPostLine = regexp.MustCompile(`(?i)\A\s*cross-posted from:[ \t]*https?://[a-z0-9.-]+(?::[0-9]+)?/post/[0-9]+[ \t]*(?:\r?\n|\z)\s*`)

// withoutCrossPostLine drops a leading Lemmy cross-post line from body,
// leaving the rest of the body unchanged.
func withoutCrossPostLine(body string) string {
	if location := crossPostLine.FindStringIndex(body); location != nil {
		return body[location[1]:]
	}
	return body
}

// CommentFields are the classified fields of a comment.
type CommentFields struct {
	CommunityName string
	PostTitle     string
	Body          string
}

// NewCommentContent builds the classifier content for a comment: optional
// community and root post title context lines (each cleaned by contextLine)
// followed by its body, joined by blank lines and cut to charLimit runes.
// TextTruncated reports that runes were dropped by that final cut.
func NewCommentContent(fields CommentFields, charLimit int) Content {
	parts := make([]string, 0, 3)
	if community := contextLine(fields.CommunityName); community != "" {
		parts = append(parts, "Community: "+community)
	}
	if postTitle := contextLine(fields.PostTitle); postTitle != "" {
		parts = append(parts, "Post title: "+postTitle)
	}
	parts = append(parts, fields.Body)
	return joinedContent(parts, charLimit)
}

// contextLineRuneLimit caps a context line's value in runes, so that a long
// community name or post title cannot crowd the body out of the charLimit cut.
const contextLineRuneLimit = 300

// contextLine cleans a context value: every run of whitespace becomes one
// space, so a newline in the value cannot fake another context line, and the
// trimmed result is cut to contextLineRuneLimit runes. Cutting here does not
// set TextTruncated.
func contextLine(value string) string {
	runes := []rune(strings.Join(strings.Fields(value), " "))
	if len(runes) > contextLineRuneLimit {
		runes = runes[:contextLineRuneLimit]
	}
	return string(runes)
}

// CommunityFields are the classified fields of a community profile.
type CommunityFields struct{ Name, DisplayName, Description string }

// NewCommunityContent builds the classifier content for a community: the
// non-empty name, display name and description joined by blank lines, cut to
// charLimit runes.
func NewCommunityContent(fields CommunityFields, charLimit int) Content {
	return joinedContent([]string{fields.Name, fields.DisplayName, fields.Description}, charLimit)
}

// joinedContent joins the non-empty parts with blank lines and cuts the text
// to charLimit runes, setting TextTruncated when runes were dropped.
func joinedContent(parts []string, charLimit int) Content {
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			kept = append(kept, part)
		}
	}
	text := strings.Join(kept, "\n\n")
	runes := []rune(text)
	if len(runes) <= charLimit {
		return Content{Text: text}
	}
	return Content{Text: string(runes[:charLimit]), TextTruncated: true}
}
