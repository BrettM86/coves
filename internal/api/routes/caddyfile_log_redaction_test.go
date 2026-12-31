package routes

import (
	"net/url"
	"path"
	"regexp"
	"strings"
	"testing"
)

// The (search_query_log_redaction) snippet picks one logger per request with
// path_regexp matchers and log_name. A request whose query or Referer may
// carry a Saved cursor, bookmark version, Space callback token or OAuth code
// must select exactly one logger, and that logger must drop the query from
// request.uri; every other request must select exactly one ordinary logger.

// caddyLogSelection is the snippet's matchers and the logger each selects.
type caddyLogSelection struct {
	matchers  map[string]func(string) bool // @name -> match on Caddy's cleaned path
	loggerFor map[string]string            // @name -> logger name
	redacting map[string]bool              // logger name -> drops the query from request.uri
}

func readCaddyLogSelection(t *testing.T) caddyLogSelection {
	t.Helper()
	lines := subBlock(t, readCaddyfileLines(t), "(search_query_log_redaction) {")
	selection := caddyLogSelection{map[string]func(string) bool{}, map[string]string{}, map[string]bool{}}
	for _, line := range lines {
		fields := strings.Fields(line.code)
		switch {
		case len(fields) >= 3 && strings.HasPrefix(fields[0], "@"):
			negate := fields[1] == "not"
			if negate {
				fields = append(fields[:1], fields[2:]...)
			}
			if fields[1] != "path_regexp" {
				t.Fatalf("log selection matcher %s is not path_regexp: %q", fields[0], line.code)
			}
			re := regexp.MustCompile(fields[len(fields)-1])
			selection.matchers[fields[0]] = func(p string) bool { return re.MatchString(p) != negate }
		case len(fields) == 3 && fields[0] == "log_name":
			selection.loggerFor[fields[1]] = fields[2]
		case len(fields) == 3 && fields[0] == "log" && fields[2] == "{":
			for _, inner := range subBlock(t, lines, line.code) {
				if strings.HasPrefix(inner.code, `request>uri regexp \?.*$`) {
					selection.redacting[fields[1]] = true
				}
			}
		}
	}
	if len(selection.loggerFor) == 0 {
		t.Fatal("(search_query_log_redaction) has no log_name lines")
	}
	return selection
}

// cleanCaddyPath approximates the path Caddy's path_regexp sees: percent
// decoded, repeated slashes merged and dot segments resolved, keeping a
// trailing slash.
func cleanCaddyPath(t *testing.T, raw string) string {
	t.Helper()
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		t.Fatalf("decoding %q: %v", raw, err)
	}
	cleaned := path.Clean(decoded)
	if strings.HasSuffix(decoded, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned
}

func (s caddyLogSelection) selectedLoggers(p string) []string {
	var loggers []string
	for name, logger := range s.loggerFor {
		if match, ok := s.matchers[name]; ok && match(p) {
			loggers = append(loggers, logger)
		}
	}
	return loggers
}

func TestCaddyfile_PrivateTransportPathsSelectOnlyTheQueryFreeLogger(t *testing.T) {
	selection := readCaddyLogSelection(t)
	var sensitive []string
	for _, xrpc := range []string{
		"social.coves.actor.getSaved",
		"social.coves.feed.bookmark.create",
		"social.coves.feed.bookmark.delete",
		"com.atproto.space.confirmRegistration",
		"com.atproto.space.notifySpaceUpdate",
		"com.atproto.space.getSpace",
		"com.atproto.space.getDelegationToken",
		"com.atproto.space.getRecord",
		"com.atproto.space.listRecords",
		"social.coves.feed.searchPosts",
	} {
		sensitive = append(sensitive, "/xrpc/"+xrpc, "/api/proxy/xrpc/"+xrpc)
	}
	sensitive = append(sensitive,
		"/oauth/callback",
		"/oauth/authorize/redirect",
		"/xrpc/social.coves.actor.getSaved/",
		"/xrpc/social.coves.actor.getSaved%2F",
		"/xrpc/social.coves.actor.getSaved;x",
		"/xrpc/social.coves.feed.bookmark.delete;x/y",
		"/XRPC/SOCIAL.COVES.ACTOR.GETSAVED",
		"/xrpc/social.coves.actor.get%53aved",
		"//xrpc//com.atproto.space.notifySpaceUpdate",
		"/x/../xrpc/com.atproto.space.confirmRegistration",
		"/api/proxy/xrpc/social.coves.feed.bookmark.create/",
		"/api/proxy/x/../xrpc/social.coves.actor.getSaved;x",
		"/OAUTH/CALLBACK/",
		"/oauth/callback;x",
		"/%6Fauth//callback",
		"/x/../oauth/callback",
	)
	for _, raw := range sensitive {
		loggers := selection.selectedLoggers(cleanCaddyPath(t, raw))
		if len(loggers) != 1 || !selection.redacting[loggers[0]] {
			t.Errorf("%s selects loggers %v, want exactly one query-free logger", raw, loggers)
		}
	}

	for _, raw := range []string{
		"/xrpc/social.coves.actor.getSavedX",
		"/xrpc/social.coves.actor.getSavedPosts",
		"/xrpc/social.coves.feed.bookmark.createX",
		"/xrpc/social.coves.feed.bookmark.deleted",
		"/xrpc/com.atproto.space.notifySpaceUpdates",
		"/xrpc/com.atproto.space.getSpaceX",
		"/api/proxy/xrpc/social.coves.actor.getProfile",
		"/xrpc/social.coves.actor.getProfile",
		"/oauth/callbackX",
		"/oauth/callback/x",
		"/oauth/client-metadata.json",
		"/_app/immutable/entry/start.js",
	} {
		loggers := selection.selectedLoggers(cleanCaddyPath(t, raw))
		if len(loggers) != 1 || selection.redacting[loggers[0]] {
			t.Errorf("%s selects loggers %v, want exactly one ordinary logger", raw, loggers)
		}
	}
}
