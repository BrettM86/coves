package main

import "net/http"

// querylessAccessLogPaths are the endpoints whose query string never reaches
// the access log. Search text is what a person typed, which is personal data,
// so these requests are logged by path alone.
var querylessAccessLogPaths = map[string]bool{
	"/xrpc/social.coves.community.search":            true,
	"/xrpc/social.coves.feed.searchPosts":            true,
	"/xrpc/social.coves.feed.searchComments":         true,
	"/xrpc/social.coves.actor.searchActors":          true,
	"/xrpc/social.coves.actor.searchActorsTypeahead": true,
}

// omitQueryFromAccessLog sits immediately before chi's Logger, which formats
// r.RequestURI. For an exact match on a queryless path it passes on a shallow
// copy whose RequestURI is the path alone; r.URL keeps its query, so handlers
// still read their parameters.
func omitQueryFromAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if querylessAccessLogPaths[r.URL.Path] {
			redacted := *r
			redacted.RequestURI = r.URL.EscapedPath()
			r = &redacted
		}
		next.ServeHTTP(w, r)
	})
}
