package main

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
)

// The access log is chi's Logger, which formats r.RequestURI. Search queries
// carry what a person typed, so the five search endpoints must be logged by
// path alone: their q and cursor parameters never reach the access log, while
// their handlers still receive the full query. Every other endpoint keeps its
// full request URI in the log.
//
// These tests swap chi's package-level DefaultLogger, so none of them may run
// in parallel.

var searchPaths = []string{
	"/xrpc/social.coves.community.search",
	"/xrpc/social.coves.feed.searchPosts",
	"/xrpc/social.coves.feed.searchComments",
	"/xrpc/social.coves.actor.searchActors",
	"/xrpc/social.coves.actor.searchActorsTypeahead",
}

// newAccessLogCapturedRouter points chi's DefaultLogger at a buffer and then
// builds the production router, so the Logger in its chain writes there.
func newAccessLogCapturedRouter(t *testing.T) (chi.Router, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	original := chiMiddleware.DefaultLogger
	chiMiddleware.DefaultLogger = chiMiddleware.RequestLogger(&chiMiddleware.DefaultLogFormatter{
		Logger:  log.New(&buf, "", 0),
		NoColor: true,
	})
	t.Cleanup(func() { chiMiddleware.DefaultLogger = original })
	return newRouter(nil), &buf
}

func serveAccessLogRequest(router chi.Router, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

// accessLogLines returns the non-empty lines of the captured access log that
// mention path.
func accessLogLines(buf *bytes.Buffer, path string) []string {
	var lines []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if line != "" && strings.Contains(line, path) {
			lines = append(lines, line)
		}
	}
	return lines
}

// requireOneAccessLine asserts the log holds exactly one line for path and
// that it records status.
func requireOneAccessLine(t *testing.T, buf *bytes.Buffer, path, status string) string {
	t.Helper()
	lines := accessLogLines(buf, path)
	if len(lines) != 1 {
		t.Fatalf("access log has %d lines for %s, want 1. Log:\n%s", len(lines), path, buf.String())
	}
	if !strings.Contains(lines[0], " - "+status+" ") {
		t.Errorf("access log line does not record status %s: %s", status, lines[0])
	}
	return lines[0]
}

func assertLogOmits(t *testing.T, buf *bytes.Buffer, forbidden ...string) {
	t.Helper()
	for _, text := range forbidden {
		if strings.Contains(buf.String(), text) {
			t.Errorf("access log contains %q. Log:\n%s", text, buf.String())
		}
	}
}

// B1: each search path is logged once, with path and status, and without its
// query string; the handler still receives q.
func TestAccessLog_SearchPathsOmitTheQueryString(t *testing.T) {
	const queryMarker, cursorMarker = "zq7marker1", "zq7marker2"

	for _, path := range searchPaths {
		t.Run(path, func(t *testing.T) {
			router, buf := newAccessLogCapturedRouter(t)
			var handlerSawQuery string
			router.Get(path, func(w http.ResponseWriter, r *http.Request) {
				handlerSawQuery = r.URL.Query().Get("q")
				w.WriteHeader(http.StatusOK)
			})

			rec := serveAccessLogRequest(router, path+"?q="+queryMarker+"&cursor="+cursorMarker)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if handlerSawQuery != queryMarker {
				t.Errorf("handler read q = %q, want %q. Redacting the log must not strip the query from the handler", handlerSawQuery, queryMarker)
			}
			requireOneAccessLine(t, buf, path, "200")
			assertLogOmits(t, buf, queryMarker, cursorMarker, "q=", "cursor=")
		})
	}
}

// B2: encoded, decoded and repeated query values stay out of the log too.
func TestAccessLog_SearchPathsOmitEncodedAndRepeatedQueries(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		rawQuery  string
		forbidden []string
	}{
		{
			name:      "percent-encoded bidi override and space",
			path:      "/xrpc/social.coves.feed.searchPosts",
			rawQuery:  "q=%E2%80%AEsecret%20term",
			forbidden: []string{"%E2%80%AEsecret%20term", "secret%20term", "secret term", "secret", "q="},
		},
		{
			name:      "repeated q",
			path:      "/xrpc/social.coves.actor.searchActors",
			rawQuery:  "q=zq7marker3&q=zq7marker4",
			forbidden: []string{"zq7marker3", "zq7marker4", "q="},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router, buf := newAccessLogCapturedRouter(t)
			router.Get(test.path, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})

			rec := serveAccessLogRequest(router, test.path+"?"+test.rawQuery)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			requireOneAccessLine(t, buf, test.path, "200")
			assertLogOmits(t, buf, test.forbidden...)
		})
	}
}

// B3: responses the handler never wrote itself — a global rate-limit refusal
// and a recovered panic — are still logged, and still without the query.
func TestAccessLog_SearchPathsOmitTheQueryOnRefusalAndPanic(t *testing.T) {
	const searchPath = "/xrpc/social.coves.feed.searchPosts"

	t.Run("global rate limit refusal", func(t *testing.T) {
		const marker = "zq7marker5"
		router, buf := newAccessLogCapturedRouter(t)
		router.Get("/probe", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		router.Get(searchPath, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})

		for sent := 1; sent <= globalRateLimit; sent++ {
			if rec := serveAccessLogRequest(router, "/probe"); rec.Code != http.StatusOK {
				t.Fatalf("allowed request %d answered %d, want 200", sent, rec.Code)
			}
		}
		rec := serveAccessLogRequest(router, searchPath+"?q="+marker)

		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rec.Code)
		}
		requireOneAccessLine(t, buf, searchPath, "429")
		assertLogOmits(t, buf, marker)
	})

	t.Run("handler panic", func(t *testing.T) {
		const marker = "zq7marker6"
		router, buf := newAccessLogCapturedRouter(t)
		router.Get(searchPath, func(w http.ResponseWriter, r *http.Request) {
			panic("search handler failed")
		})

		rec := serveAccessLogRequest(router, searchPath+"?q="+marker)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		requireOneAccessLine(t, buf, searchPath, "500")
		assertLogOmits(t, buf, marker)
	})
}

// B3c: a search path no handler is mounted on answers 404 and is still logged
// without its query. The /probe route exists only because an empty chi router
// bypasses its middleware chain.
func TestAccessLog_UnregisteredSearchPathOmitsTheQuery(t *testing.T) {
	const marker = "zq7marker7"
	const path = "/xrpc/social.coves.actor.searchActors"
	router, buf := newAccessLogCapturedRouter(t)
	router.Get("/probe", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	rec := serveAccessLogRequest(router, path+"?q="+marker)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	requireOneAccessLine(t, buf, path, "404")
	assertLogOmits(t, buf, marker)
}

// B4: redaction matches the search paths exactly. Other endpoints, including
// one whose name merely starts with a search path, keep their full URI.
func TestAccessLog_OtherPathsKeepTheFullURI(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		rawQuery  string
		wantInLog string
	}{
		{
			name:      "non-search endpoint",
			path:      "/xrpc/social.coves.actor.getProfile",
			rawQuery:  "actor=zq7marker8",
			wantInLog: "/xrpc/social.coves.actor.getProfile?actor=zq7marker8",
		},
		{
			name:      "path that extends a search path",
			path:      "/xrpc/social.coves.feed.searchPostsX",
			rawQuery:  "q=zq7marker9",
			wantInLog: "/xrpc/social.coves.feed.searchPostsX?q=zq7marker9",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router, buf := newAccessLogCapturedRouter(t)
			router.Get(test.path, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})

			rec := serveAccessLogRequest(router, test.path+"?"+test.rawQuery)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			line := requireOneAccessLine(t, buf, test.path, "200")
			if !strings.Contains(line, test.wantInLog) {
				t.Errorf("access log line does not contain the full URI %q: %s", test.wantInLog, line)
			}
		})
	}
}

// Saved and private-transport endpoints carry cursors, callback tokens and
// OAuth codes in the query. Their access line keeps path and status only,
// while the handler still receives the original query, body and Referer.
var privateTransportPaths = []struct{ method, path string }{
	{http.MethodGet, "/xrpc/social.coves.actor.getSaved"},
	{http.MethodPost, "/xrpc/social.coves.feed.bookmark.create"},
	{http.MethodPost, "/xrpc/social.coves.feed.bookmark.delete"},
	{http.MethodPost, "/xrpc/com.atproto.space.confirmRegistration"},
	{http.MethodPost, "/xrpc/com.atproto.space.notifySpaceUpdate"},
	{http.MethodGet, "/xrpc/com.atproto.space.getSpace"},
	{http.MethodGet, "/xrpc/com.atproto.space.getDelegationToken"},
	{http.MethodGet, "/xrpc/com.atproto.space.getRecord"},
	{http.MethodGet, "/xrpc/com.atproto.space.listRecords"},
	{http.MethodGet, "/oauth/callback"},
	{http.MethodGet, "/oauth/authorize"},
	{http.MethodPost, "/oauth/authorize"},
	{http.MethodGet, "/oauth/authorize/retention"},
	{http.MethodPost, "/oauth/authorize/redeem"},
	{http.MethodPost, "/oauth/authorize/cancel"},
	{http.MethodPost, "/oauth/authorize/disconnect"},
}

// unregisteredPrivateTransportPaths reach no handler and answer 404: the
// frontend proxy form and normalized spellings of a private path. Each is
// matched in the log by its own raw spelling.
var unregisteredPrivateTransportPaths = []string{
	"/xrpc/social.coves.actor.getSaved",
	"/xrpc/com.atproto.space.notifySpaceUpdate",
	"/oauth/callback",
	"/api/proxy/xrpc/social.coves.actor.getSaved",
	"/api/proxy/xrpc/social.coves.feed.bookmark.create",
	"/api/proxy/xrpc/social.coves.feed.bookmark.delete",
	"/api/proxy/xrpc/com.atproto.space.confirmRegistration",
	"/api/proxy/xrpc/com.atproto.space.notifySpaceUpdate",
	"/xrpc/social.coves.actor.get%53aved",
	"/api/proxy/xrpc/social.coves.feed.bookmark%2Ecreate",
	"/XRPC/social.coves.actor.getsaved",
	"/API/PROXY/xrpc/social.coves.actor.getSaved",
	"//xrpc//social.coves.actor.getSaved",
	"/api//proxy/xrpc/social.coves.actor.getSaved/",
	"/xrpc/./social.coves.actor.getSaved",
	"/api/proxy/xrpc/../xrpc/social.coves.actor.getSaved",
	"/xrpc/social.coves.actor.getSaved;x=1",
	"/api/proxy/xrpc/social.coves.actor.getSaved;jsessionid=1",
	"/oauth/callback;x=1",
	"/OAuth/Callback",
	"/oauth/authorize/unknown",
	"/OAuth/Authorize/%72edeem/",
	"/api/proxy/oauth/authorize/cancel",
}

// B5: success and handler failure, with each path's representative method,
// logged once without the query, body or Referer secrets; the handler sees
// all three intact.
func TestAccessLog_PrivateTransportPathsOmitSecrets(t *testing.T) {
	const (
		querySecret   = "zq7private1"
		bodySecret    = "zq7private2"
		refererSecret = "zq7private3"
	)
	rawQuery := "cursor=" + querySecret + "&token=" + querySecret + "&code=" + querySecret + "&state=st&space=" + querySecret + "&rkey=" + querySecret
	body := `{"token":"` + bodySecret + `"}`
	referer := "https://coves.social/oauth/callback?code=" + refererSecret

	for _, endpoint := range privateTransportPaths {
		method, path := endpoint.method, endpoint.path
		for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
			t.Run(method+" "+path+" "+http.StatusText(status), func(t *testing.T) {
				router, buf := newAccessLogCapturedRouter(t)
				var sawQuery, sawBody, sawReferer string
				router.MethodFunc(method, path, func(w http.ResponseWriter, r *http.Request) {
					sawQuery, sawReferer = r.URL.RawQuery, r.Header.Get("Referer")
					read, _ := io.ReadAll(r.Body)
					sawBody = string(read)
					w.WriteHeader(status)
				})

				request := httptest.NewRequest(method, path+"?"+rawQuery, strings.NewReader(body))
				request.Header.Set("Referer", referer)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, request)

				if rec.Code != status {
					t.Fatalf("status = %d, want %d", rec.Code, status)
				}
				if sawQuery != rawQuery || sawBody != body || sawReferer != referer {
					t.Errorf("handler saw query %q body %q Referer %q, want the originals", sawQuery, sawBody, sawReferer)
				}
				requireOneAccessLine(t, buf, path, strconv.Itoa(status))
				assertLogOmits(t, buf, path+"?", querySecret, bodySecret, refererSecret, "cursor=", "token=", "code=")
			})
		}
	}
}

// B6: refusal, panic and unregistered private paths, including the proxy
// form and normalized spellings, stay query-free; paths that extend a private
// path keep their full URI.
func TestAccessLog_PrivateTransportPathsOmitTheQueryOnRefusalPanicAndNotFound(t *testing.T) {
	const marker = "zq7private4"
	const savedPath = "/xrpc/social.coves.actor.getSaved"

	t.Run("wrong authorization method", func(t *testing.T) {
		router, buf := newAccessLogCapturedRouter(t)
		const path = "/oauth/authorize/redeem"
		router.Post(path, http.NotFound)
		serveAccessLogRequest(router, path+"?code="+marker)
		requireOneAccessLine(t, buf, path, "405")
		assertLogOmits(t, buf, marker)
	})

	t.Run("absolute target with userinfo", func(t *testing.T) {
		router, buf := newAccessLogCapturedRouter(t)
		router.Get("/probe", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
		serveAccessLogRequest(router, "https://user:privatePassword@coves.social"+savedPath+"?cursor="+marker)
		requireOneAccessLine(t, buf, savedPath, "404")
		assertLogOmits(t, buf, "privatePassword", marker)
	})

	t.Run("global rate limit refusal", func(t *testing.T) {
		router, buf := newAccessLogCapturedRouter(t)
		router.Get("/probe", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
		for sent := 1; sent <= globalRateLimit; sent++ {
			serveAccessLogRequest(router, "/probe")
		}
		if rec := serveAccessLogRequest(router, savedPath+"?cursor="+marker); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rec.Code)
		}
		requireOneAccessLine(t, buf, savedPath, "429")
		assertLogOmits(t, buf, marker)
	})

	t.Run("handler panic", func(t *testing.T) {
		router, buf := newAccessLogCapturedRouter(t)
		router.Get(savedPath, func(w http.ResponseWriter, r *http.Request) { panic("saved handler failed") })
		if rec := serveAccessLogRequest(router, savedPath+"?cursor="+marker); rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		requireOneAccessLine(t, buf, savedPath, "500")
		assertLogOmits(t, buf, marker)
	})

	for _, path := range unregisteredPrivateTransportPaths {
		t.Run("unregistered "+path, func(t *testing.T) {
			router, buf := newAccessLogCapturedRouter(t)
			router.Get("/probe", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
			if rec := serveAccessLogRequest(router, path+"?cursor="+marker+"&code="+marker); rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", rec.Code)
			}
			requireOneAccessLine(t, buf, path, "404")
			assertLogOmits(t, buf, marker)
		})
	}

	for _, path := range []string{
		"/xrpc/social.coves.actor.getSavedX",
		"/api/proxy/xrpc/social.coves.actor.getSavedX",
		"/oauth/authorizeX",
	} {
		t.Run("path extending a private path "+path, func(t *testing.T) {
			router, buf := newAccessLogCapturedRouter(t)
			router.Get("/probe", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
			serveAccessLogRequest(router, path+"?cursor="+marker)
			if line := requireOneAccessLine(t, buf, path, "404"); !strings.Contains(line, path+"?cursor="+marker) {
				t.Errorf("access log line does not keep the full URI: %s", line)
			}
		})
	}
}
