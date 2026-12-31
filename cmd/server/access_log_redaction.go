package main

import (
	"net/http"
	"path"
	"strings"
)

// querylessAccessLogPaths are the endpoints whose query string never reaches
// the access log, in lower case. Search text is what a person typed, which is
// personal data; Saved cursors, bookmark requests, Space callback tokens and
// OAuth callback codes are secrets. These requests are logged by path alone.
// The set mirrors the Caddyfile's (search_query_log_redaction) regexp.
var querylessAccessLogPaths = map[string]bool{
	"/xrpc/social.coves.community.search":            true,
	"/xrpc/social.coves.feed.searchposts":            true,
	"/xrpc/social.coves.feed.searchcomments":         true,
	"/xrpc/social.coves.actor.searchactors":          true,
	"/xrpc/social.coves.actor.searchactorstypeahead": true,
	"/xrpc/social.coves.actor.getsaved":              true,
	"/xrpc/social.coves.feed.bookmark.create":        true,
	"/xrpc/social.coves.feed.bookmark.delete":        true,
	"/xrpc/com.atproto.space.confirmregistration":    true,
	"/xrpc/com.atproto.space.notifyspaceupdate":      true,
	"/xrpc/com.atproto.space.getspace":               true,
	"/xrpc/com.atproto.space.getdelegationtoken":     true,
	"/xrpc/com.atproto.space.getrecord":              true,
	"/xrpc/com.atproto.space.listrecords":            true,
	"/oauth/callback":                                true,
	"/oauth/authorize":                               true,
}

// isQuerylessAccessLogPath matches the way the edge does: case-insensitively,
// after merging slashes and resolving dot segments, ignoring a trailing slash
// and a ;param suffix, with or without the frontend's /api/proxy prefix.
func isQuerylessAccessLogPath(requestPath string) bool {
	normalized := path.Clean("/" + strings.ToLower(requestPath))
	normalized, _, _ = strings.Cut(normalized, ";")
	normalized = strings.TrimRight(normalized, "/")
	if proxied, ok := strings.CutPrefix(normalized, "/api/proxy/"); ok {
		normalized = "/" + proxied
	}
	// Protect the entire authorization subrouter, including its own 404s.
	return querylessAccessLogPaths[normalized] || strings.HasPrefix(normalized, "/oauth/authorize/")
}

// omitQueryFromAccessLog sits immediately before chi's Logger, which formats
// r.RequestURI. For a queryless path it passes on a shallow copy whose
// RequestURI is the raw path alone; r.URL, the body and headers are
// untouched, so handlers still read their parameters. chi's Logger never
// records the body or Referer.
func omitQueryFromAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isQuerylessAccessLogPath(r.URL.Path) {
			redacted := *r
			if r.URL.IsAbs() {
				// Absolute-form targets may include credentials in the authority.
				redacted.RequestURI = r.URL.EscapedPath()
			} else {
				redacted.RequestURI, _, _ = strings.Cut(r.RequestURI, "?")
			}
			r = &redacted
		}
		next.ServeHTTP(w, r)
	})
}
