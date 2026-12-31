// Package notify builds web links for operator alerts.
package notify

import (
	"net/url"
	"strings"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

// PostLink returns the public post URL when the indexed community is known.
func PostLink(webBaseURL, communityDID, uri string) (string, bool) {
	base := strings.TrimSuffix(webBaseURL, "/")
	if base == "" || communityDID == "" {
		return "", false
	}
	path, ok := RecordPath(uri)
	if !ok {
		return "", false
	}
	return base + "/c/" + url.PathEscape(communityDID) + "/post/" + path, true
}

// RecordPath returns the escaped owner and record key for a post or comment.
func RecordPath(uri string) (string, bool) {
	parsed, err := syntax.ParseATURI(uri)
	if err != nil || parsed.RecordKey() == "" {
		return "", false
	}
	return url.PathEscape(parsed.Authority().String()) + "/" + url.PathEscape(parsed.RecordKey().String()), true
}
