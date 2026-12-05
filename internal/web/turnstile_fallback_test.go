package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// --- BK1: sentinel messages on the "Turnstile" channel ---------------------

// scriptFunctionBody returns the source of the inline function bound to name,
// either as `window.name = function` or `function name(`, up to its closing
// brace at the same nesting depth. Empty when no such function is defined.
func scriptFunctionBody(body, name string) string {
	re := regexp.MustCompile(`(?:window\.` + regexp.QuoteMeta(name) + `\s*=\s*function[^{]*|function\s+` + regexp.QuoteMeta(name) + `\s*\([^)]*\)\s*)\{`)
	loc := re.FindStringIndex(body)
	if loc == nil {
		return ""
	}
	depth := 0
	for i := loc[1] - 1; i < len(body); i++ {
		switch body[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return body[loc[0] : i+1]
			}
		}
	}
	return ""
}

// postsSentinel reports whether src passes the literal sentinel string, in
// any JS/HTML quoting, to a call.
func postsSentinel(src, sentinel string) bool {
	for _, quoted := range []string{`"` + sentinel + `"`, `'` + sentinel + `'`, `&#34;` + sentinel + `&#34;`, `&#39;` + sentinel + `&#39;`, `&quot;` + sentinel + `&quot;`} {
		if strings.Contains(src, quoted) {
			return true
		}
	}
	return false
}

// handlerPostsSentinel reports whether the handler source posts sentinel,
// either directly or through one named helper it calls that is defined in body.
func handlerPostsSentinel(body, src, sentinel string) bool {
	if postsSentinel(src, sentinel) {
		return true
	}
	for _, m := range regexp.MustCompile(`([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`).FindAllStringSubmatch(src, -1) {
		if fn := scriptFunctionBody(body, m[1]); fn != "" && fn != src && postsSentinel(fn, sentinel) {
			return true
		}
	}
	return false
}

func renderTurnstilePage(t *testing.T) string {
	t.Helper()
	templates, err := NewTemplates()
	if err != nil {
		t.Fatalf("NewTemplates() error = %v", err)
	}
	w := httptest.NewRecorder()
	if err := templates.Render(w, "turnstile.html", TurnstilePageData{SiteKey: "0x4AAAAAAA_TEST_SITE_KEY"}); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	return w.Body.String()
}

// BK1: widget expiry posts "expired" over the Turnstile channel.
func TestTemplatesRender_TurnstileExpiredCallbackPostsExpired(t *testing.T) {
	body := renderTurnstilePage(t)

	m := regexp.MustCompile(`data-expired-callback="([A-Za-z_$][A-Za-z0-9_$]*)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("widget has no data-expired-callback attribute")
	}
	fn := scriptFunctionBody(body, m[1])
	if fn == "" {
		t.Fatalf("data-expired-callback names %q but no such function is defined in the page", m[1])
	}
	if !handlerPostsSentinel(body, fn, "expired") {
		t.Errorf("expired callback %q does not post \"expired\": %s", m[1], fn)
	}
	if !strings.Contains(body, "window.Turnstile.postMessage") {
		t.Error("page no longer posts over window.Turnstile.postMessage")
	}
}

// BK1: widget error posts "error" over the Turnstile channel.
func TestTemplatesRender_TurnstileErrorCallbackPostsError(t *testing.T) {
	body := renderTurnstilePage(t)

	m := regexp.MustCompile(`data-error-callback="([A-Za-z_$][A-Za-z0-9_$]*)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("widget has no data-error-callback attribute")
	}
	fn := scriptFunctionBody(body, m[1])
	if fn == "" {
		t.Fatalf("data-error-callback names %q but no such function is defined in the page", m[1])
	}
	if !handlerPostsSentinel(body, fn, "error") {
		t.Errorf("error callback %q does not post \"error\": %s", m[1], fn)
	}
}

// BK1: the api.js script tag failing to load posts "error".
func TestTemplatesRender_TurnstileScriptLoadFailurePostsError(t *testing.T) {
	body := renderTurnstilePage(t)

	tag := regexp.MustCompile(`<script[^>]*src="https://challenges\.cloudflare\.com/turnstile/v0/api\.js"[^>]*>`).FindString(body)
	if tag == "" {
		t.Fatal("page has no api.js script tag")
	}
	m := regexp.MustCompile(`onerror="([^"]+)"`).FindStringSubmatch(tag)
	if m == nil {
		t.Fatalf("api.js script tag has no onerror handler: %s", tag)
	}
	if !handlerPostsSentinel(body, m[1], "error") {
		t.Errorf("api.js onerror does not post \"error\": %s", m[1])
	}
}

// BK1: success still posts the token through onTurnstileSuccess.
func TestTemplatesRender_TurnstileSuccessStillPostsToken(t *testing.T) {
	body := renderTurnstilePage(t)

	if !strings.Contains(body, `data-callback="onTurnstileSuccess"`) {
		t.Fatal("widget no longer binds data-callback=\"onTurnstileSuccess\"")
	}
	fn := scriptFunctionBody(body, "onTurnstileSuccess")
	if fn == "" {
		t.Fatal("onTurnstileSuccess is not defined")
	}
	if postsSentinel(fn, "expired") || postsSentinel(fn, "error") {
		t.Errorf("success callback posts a sentinel instead of the token: %s", fn)
	}
}

// --- BK2: GET /m/turnstile-redirect browser fallback page ------------------

const (
	turnstileRedirectSiteKey = "0x4AAAAAAA_REDIRECT_TEST_KEY"
	turnstileRedirectURI     = "social.coves:/callback"
	turnstileRedirectState   = "Ab3_-xYz98765432_10-QW_e"
)

func turnstileRedirectRequest(params url.Values) *http.Request {
	target := "/m/turnstile-redirect"
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	return httptest.NewRequest(http.MethodGet, target, nil)
}

func newTurnstileRedirectHandlers(t *testing.T, siteKey string) *Handlers {
	t.Helper()
	templates, err := NewTemplates()
	if err != nil {
		t.Fatalf("NewTemplates() error = %v", err)
	}
	return NewHandlers(templates, nil, nil, "", siteKey)
}

func TestTurnstileRedirectHandler_MissingSiteKeyReturns503(t *testing.T) {
	h := newTurnstileRedirectHandlers(t, "")

	w := httptest.NewRecorder()
	h.TurnstileRedirectHandler(w, turnstileRedirectRequest(url.Values{
		"redirect_uri": {turnstileRedirectURI},
		"state":        {turnstileRedirectState},
	}))

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503 when TURNSTILE_SITE_KEY is empty, got %d", w.Code)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("expected Cache-Control: no-store on 503, got %q", cc)
	}
}

func TestTurnstileRedirectHandler_RejectsBadRedirectURI(t *testing.T) {
	tests := []struct {
		name        string
		redirectURI *string
	}{
		{name: "missing", redirectURI: nil},
		{name: "foreign https origin", redirectURI: stringPointer("https://evil.example/cb")},
		{name: "allowlisted prefix with extra path", redirectURI: stringPointer("social.coves:/callback/extra")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTurnstileRedirectHandlers(t, turnstileRedirectSiteKey)
			params := url.Values{"state": {turnstileRedirectState}}
			if tt.redirectURI != nil {
				params.Set("redirect_uri", *tt.redirectURI)
			}

			w := httptest.NewRecorder()
			h.TurnstileRedirectHandler(w, turnstileRedirectRequest(params))

			if w.Code != http.StatusBadRequest {
				t.Errorf("expected 400, got %d", w.Code)
			}
			if strings.Contains(w.Body.String(), turnstileRedirectSiteKey) {
				t.Error("rejected request still rendered the widget page")
			}
		})
	}
}

func TestTurnstileRedirectHandler_RejectsBadState(t *testing.T) {
	tests := []struct {
		name  string
		state *string
	}{
		{name: "missing", state: nil},
		{name: "too short (15 chars)", state: stringPointer("abcdefghijklmno")},
		{name: "too long (129 chars)", state: stringPointer(strings.Repeat("a", 129))},
		{name: "illegal characters", state: stringPointer("abcdefghijklmnop<script>")},
		{name: "padding character", state: stringPointer("abcdefghijklmnop=")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTurnstileRedirectHandlers(t, turnstileRedirectSiteKey)
			params := url.Values{"redirect_uri": {turnstileRedirectURI}}
			if tt.state != nil {
				params.Set("state", *tt.state)
			}

			w := httptest.NewRecorder()
			h.TurnstileRedirectHandler(w, turnstileRedirectRequest(params))

			if w.Code != http.StatusBadRequest {
				t.Errorf("expected 400, got %d", w.Code)
			}
			if strings.Contains(w.Body.String(), turnstileRedirectSiteKey) {
				t.Error("rejected request still rendered the widget page")
			}
		})
	}
}

func TestTurnstileRedirectHandler_AcceptsStateLengthBounds(t *testing.T) {
	for _, state := range []string{strings.Repeat("a", 16), strings.Repeat("Z", 128)} {
		h := newTurnstileRedirectHandlers(t, turnstileRedirectSiteKey)
		w := httptest.NewRecorder()
		h.TurnstileRedirectHandler(w, turnstileRedirectRequest(url.Values{
			"redirect_uri": {turnstileRedirectURI},
			"state":        {state},
		}))
		if w.Code != http.StatusOK {
			t.Errorf("state of length %d: expected 200, got %d", len(state), w.Code)
		}
	}
}

func TestTurnstileRedirectHandler_RendersFallbackPage(t *testing.T) {
	h := newTurnstileRedirectHandlers(t, turnstileRedirectSiteKey)

	w := httptest.NewRecorder()
	h.TurnstileRedirectHandler(w, turnstileRedirectRequest(url.Values{
		"redirect_uri": {turnstileRedirectURI},
		"state":        {turnstileRedirectState},
	}))

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (body: %s)", w.Code, w.Body.String())
	}

	wantHeaders := map[string]string{
		"Cache-Control": "no-store",
		"Content-Security-Policy": "default-src 'none'; " +
			"script-src 'unsafe-inline' https://challenges.cloudflare.com; " +
			"style-src 'unsafe-inline'; " +
			"frame-src https://challenges.cloudflare.com; " +
			"connect-src https://challenges.cloudflare.com",
		"X-Frame-Options":        "DENY",
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
	}
	for name, want := range wantHeaders {
		if got := w.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	body := w.Body.String()
	if !strings.Contains(body, `data-sitekey="`+turnstileRedirectSiteKey+`"`) {
		t.Error("page does not embed the site key in data-sitekey")
	}
	if !strings.Contains(body, "https://challenges.cloudflare.com/turnstile/v0/api.js") {
		t.Error("page does not load the Cloudflare Turnstile script")
	}
	if strings.Contains(body, "ZgotmplZ") {
		t.Error("html/template sanitised an embedded value to #ZgotmplZ")
	}
	if !strings.Contains(body, turnstileRedirectURI) {
		t.Errorf("page does not contain the exact redirect target %q", turnstileRedirectURI)
	}
	if !strings.Contains(body, turnstileRedirectState) {
		t.Errorf("page does not contain the state %q unmangled", turnstileRedirectState)
	}
	if !strings.Contains(body, "turnstileToken") {
		t.Error("page does not build the turnstileToken query parameter")
	}
	if !strings.Contains(body, `&state=`) && !strings.Contains(body, `"state"`) && !strings.Contains(body, `'state'`) {
		t.Error("page does not build the state query parameter")
	}
	if !strings.Contains(body, "location.replace") {
		t.Error("page does not navigate with location.replace on success")
	}
}

func TestTurnstileRedirectHandler_EscapesSiteKey(t *testing.T) {
	h := newTurnstileRedirectHandlers(t, `"><script>alert(1)</script>`)

	w := httptest.NewRecorder()
	h.TurnstileRedirectHandler(w, turnstileRedirectRequest(url.Values{
		"redirect_uri": {turnstileRedirectURI},
		"state":        {turnstileRedirectState},
	}))

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "<script>alert(1)</script>") {
		t.Error("site key was not escaped")
	}
}

func stringPointer(s string) *string { return &s }
