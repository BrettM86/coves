package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/atproto/oauth"
	"Coves/internal/config"
	"Coves/internal/core/accountdeletion"
	"Coves/internal/core/emailbudget"
	"Coves/internal/core/users"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/go-chi/chi/v5"
	"golang.org/x/net/html"
)

const (
	deletePageDID           = "did:plc:webdeletehosted"
	deletePageSessionID     = "session-web-delete-hosted"
	deletePageOtherDID      = "did:plc:someoneelse"
	deletePageAllowedOrigin = "https://coves.social"
	deletePagePassword      = "correct-horse-battery-staple"
	deletePageCode          = "ABCDE-12345"
	deletePageSealSecret    = "0123456789abcdef0123456789abcdef"
)

// newStoredSessionStore returns a MemStore holding one OAuth session for did.
func newStoredSessionStore(t *testing.T, did, sessionID, hostURL string) *indigooauth.MemStore {
	t.Helper()
	store := indigooauth.NewMemStore()
	if err := store.SaveSession(context.Background(), indigooauth.ClientSessionData{
		AccountDID: syntax.DID(did),
		SessionID:  sessionID,
		HostURL:    hostURL,
	}); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	return store
}

// mismatchedDIDStore answers every GetSession with a session that belongs to
// another account, which MemStore (keyed by AccountDID) cannot produce.
type mismatchedDIDStore struct {
	*indigooauth.MemStore
}

func (s mismatchedDIDStore) GetSession(ctx context.Context, _ syntax.DID, sessionID string) (*indigooauth.ClientSessionData, error) {
	return &indigooauth.ClientSessionData{
		AccountDID: syntax.DID(deletePageOtherDID),
		SessionID:  sessionID,
		HostURL:    "https://pds.coves.me",
	}, nil
}

// deletePageUserService serves the signed-in user and records erasures.
type deletePageUserService struct {
	deletionRecordingUserService
}

func (s *deletePageUserService) GetUserByDID(_ context.Context, did string) (*users.User, error) {
	return &users.User{DID: did, Handle: "deleter.coves.social"}, nil
}

// fakeAccountDeleter records RequestCode and DeleteAccount calls with the DID
// of the session it was handed.
type fakeAccountDeleter struct {
	hosted           bool
	requestCodeErr   error
	deleteAccountErr error
	calls            []string
}

func (d *fakeAccountDeleter) CovesHosted(*indigooauth.ClientSessionData) bool {
	return d.hosted
}

func (d *fakeAccountDeleter) RequestCode(_ context.Context, session *indigooauth.ClientSessionData, password string) error {
	d.calls = append(d.calls, "request-code "+session.AccountDID.String()+" "+password)
	return d.requestCodeErr
}

func (d *fakeAccountDeleter) DeleteAccount(_ context.Context, session *indigooauth.ClientSessionData, password, code string) error {
	d.calls = append(d.calls, "delete-account "+session.AccountDID.String()+" "+password+" "+code)
	return d.deleteAccountErr
}

// okBudget never refuses a spend.
type okBudget struct{}

func (okBudget) Spend(context.Context, string, time.Time) error { return nil }

type storedSessionState int

const (
	sessionStored storedSessionState = iota
	sessionMissing
	sessionMismatched
)

type deletePageOptions struct {
	session         storedSessionState
	hostURL         string
	deleter         AccountDeleter
	noAllowedOrigin bool
}

type deletePageFixture struct {
	handlers *Handlers
	router   chi.Router
	cookie   string
	events   *[]string
}

func newDeletePageFixture(t *testing.T, opts deletePageOptions) *deletePageFixture {
	t.Helper()
	templates, err := NewTemplates()
	if err != nil {
		t.Fatalf("NewTemplates: %v", err)
	}
	hostURL := opts.hostURL
	if hostURL == "" {
		hostURL = "https://pds.coves.me"
	}
	var store indigooauth.ClientAuthStore
	switch opts.session {
	case sessionStored:
		store = newStoredSessionStore(t, deletePageDID, deletePageSessionID, hostURL)
	case sessionMissing:
		store = &liveSessionStore{}
	case sessionMismatched:
		store = mismatchedDIDStore{MemStore: indigooauth.NewMemStore()}
	}
	oauthClient := &oauth.OAuthClient{
		SealSecret: []byte(deletePageSealSecret),
		ClientApp:  &indigooauth.ClientApp{Store: store},
	}
	sealed, err := oauthClient.SealSession(deletePageDID, deletePageSessionID, time.Hour)
	if err != nil {
		t.Fatalf("SealSession: %v", err)
	}

	var events []string
	publicURL := deletePageAllowedOrigin
	if opts.noAllowedOrigin {
		publicURL = ""
	}
	handlers := NewHandlers(templates, oauthClient, &deletePageUserService{deletionRecordingUserService{events: &events}}, publicURL, "")
	handlers.SetProfileRecordRemover(func(_ context.Context, did, sessionID string) {
		events = append(events, "remove-profile-record "+did+" "+sessionID)
	})
	if opts.deleter != nil {
		handlers.SetAccountDeleter(opts.deleter)
	}
	// The routes run behind OptionalAuth, as RegisterWebRoutes mounts them.
	router := chi.NewRouter()
	optionalAuth := middleware.NewOAuthAuthMiddleware(oauthClient, store).OptionalAuth
	router.With(optionalAuth).Get("/delete-account", handlers.DeleteAccountPageHandler)
	router.With(optionalAuth).Post("/delete-account", handlers.DeleteAccountSubmitHandler)
	return &deletePageFixture{handlers: handlers, router: router, cookie: sealed, events: &events}
}

func (f *deletePageFixture) get(target string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, target, nil)
	request.AddCookie(&http.Cookie{Name: "coves_session", Value: f.cookie})
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, request)
	return response
}

// post submits form with the CSRF token of the fixture's session unless the
// form already carries a csrf_token.
func (f *deletePageFixture) post(form url.Values, origin string) *httptest.ResponseRecorder {
	if !form.Has("csrf_token") {
		token, ok := f.handlers.deleteAccountCSRFToken(deletePageDID, deletePageSessionID)
		if !ok {
			panic("delete page fixture: no CSRF key")
		}
		form.Set("csrf_token", token)
	}
	request := httptest.NewRequest(http.MethodPost, "/delete-account", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	request.AddCookie(&http.Cookie{Name: "coves_session", Value: f.cookie})
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, request)
	return response
}

func (f *deletePageFixture) success(target string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, target, nil)
	response := httptest.NewRecorder()
	f.handlers.DeleteAccountSuccessHandler(response, request)
	return response
}

func sessionCookieCleared(response *httptest.ResponseRecorder) bool {
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "coves_session" && cookie.MaxAge < 0 {
			return true
		}
	}
	return false
}

type pageInput struct {
	name, inputType, value string
}

type pageForm struct {
	method, action string
	inputs         []pageInput
}

type parsedPage struct {
	forms      []pageForm
	links      []string
	attributes map[string][]string
}

// parsePage collects forms (with their inputs), link targets and every value
// of the data-delete-* attributes.
func parsePage(t *testing.T, body string) parsedPage {
	t.Helper()
	root, err := html.Parse(strings.NewReader(body))
	if err != nil {
		t.Fatalf("parse page: %v", err)
	}
	page := parsedPage{attributes: map[string][]string{}}
	var walk func(node *html.Node, form *pageForm)
	walk = func(node *html.Node, form *pageForm) {
		if node.Type == html.ElementNode {
			for _, attribute := range node.Attr {
				if strings.HasPrefix(attribute.Key, "data-delete-") {
					page.attributes[attribute.Key] = append(page.attributes[attribute.Key], attribute.Val)
				}
			}
			switch node.Data {
			case "form":
				collected := pageForm{method: strings.ToUpper(nodeAttribute(node, "method")), action: nodeAttribute(node, "action")}
				for child := node.FirstChild; child != nil; child = child.NextSibling {
					walk(child, &collected)
				}
				page.forms = append(page.forms, collected)
				return
			case "input":
				if form != nil {
					form.inputs = append(form.inputs, pageInput{
						name:      nodeAttribute(node, "name"),
						inputType: nodeAttribute(node, "type"),
						value:     nodeAttribute(node, "value"),
					})
				}
			case "a":
				page.links = append(page.links, nodeAttribute(node, "href"))
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child, form)
		}
	}
	walk(root, nil)
	return page
}

func nodeAttribute(node *html.Node, key string) string {
	for _, attribute := range node.Attr {
		if attribute.Key == key {
			return attribute.Val
		}
	}
	return ""
}

func (p parsedPage) postForms() []pageForm {
	var forms []pageForm
	for _, form := range p.forms {
		if form.method == "POST" {
			forms = append(forms, form)
		}
	}
	return forms
}

// stepForm returns the POST /delete-account form carrying a hidden step input
// with the given value.
func (p parsedPage) stepForm(step string) (pageForm, bool) {
	for _, form := range p.postForms() {
		if form.action != "/delete-account" {
			continue
		}
		for _, input := range form.inputs {
			if input.name == "step" && input.inputType == "hidden" && input.value == step {
				return form, true
			}
		}
	}
	return pageForm{}, false
}

func (f pageForm) input(name string) (pageInput, bool) {
	for _, input := range f.inputs {
		if input.name == name {
			return input, true
		}
	}
	return pageInput{}, false
}

func (p parsedPage) hasInput(name string) bool {
	for _, form := range p.forms {
		if _, ok := form.input(name); ok {
			return true
		}
	}
	return false
}

func (p parsedPage) hasLink(href string) bool {
	for _, link := range p.links {
		if link == href {
			return true
		}
	}
	return false
}

func sameStrings(got, want []string) bool {
	return strings.Join(got, "\n") == strings.Join(want, "\n")
}

func hostedDeleter() *fakeAccountDeleter {
	return &fakeAccountDeleter{hosted: true}
}

func requestCodeForm() url.Values {
	return url.Values{"step": {"request_code"}, "password": {deletePagePassword}}
}

func deleteStepForm() url.Values {
	return url.Values{"step": {"delete"}, "password": {deletePagePassword}, "code": {deletePageCode}}
}

func confirmForm() url.Values {
	return url.Values{"confirm": {"true"}}
}

// W1: a sealed cookie whose stored session is missing or belongs to another
// account renders the signed-out page.
func TestDeleteAccountPage_UnverifiedStoredSessionIsSignedOut(t *testing.T) {
	for _, row := range []struct {
		name    string
		session storedSessionState
	}{
		{name: "no stored session", session: sessionMissing},
		{name: "stored session for another DID", session: sessionMismatched},
	} {
		t.Run(row.name, func(t *testing.T) {
			fixture := newDeletePageFixture(t, deletePageOptions{session: row.session, deleter: hostedDeleter()})
			response := fixture.get("/delete-account")
			if response.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", response.Code)
			}
			page := parsePage(t, response.Body.String())
			if forms := page.postForms(); len(forms) != 0 {
				t.Fatalf("expected the signed-out page with no POST form, got %d POST form(s): %+v", len(forms), forms)
			}
			if steps := page.attributes["data-delete-step"]; len(steps) != 0 {
				t.Fatalf("expected no data-delete-step on the signed-out page, got %q", steps)
			}
		})
	}
}

type cookieExpectation int

const (
	cookieUnchecked cookieExpectation = iota
	cookieCleared
)

// withCSRFToken returns form with its csrf_token set to token ("" sends an
// empty one).
func withCSRFToken(form url.Values, token string) url.Values {
	form.Set("csrf_token", token)
	return form
}

// W1 and W2: POSTs without a verified stored session, without the allowed
// Origin or without the session's CSRF token delete nothing.
func TestDeleteAccountSubmit_RefusesUnverifiedRequests(t *testing.T) {
	for _, row := range []struct {
		name            string
		session         storedSessionState
		hosted          bool
		noAllowedOrigin bool
		form            url.Values
		origin          string
		wantStatus      int
		wantLocation    string
		wantCookie      cookieExpectation
	}{
		{name: "other PDS, no stored session", session: sessionMissing, form: confirmForm(), origin: deletePageAllowedOrigin, wantStatus: http.StatusFound, wantLocation: "/delete-account", wantCookie: cookieCleared},
		{name: "other PDS, stored session for another DID", session: sessionMismatched, form: confirmForm(), origin: deletePageAllowedOrigin, wantStatus: http.StatusFound, wantLocation: "/delete-account", wantCookie: cookieCleared},
		{name: "Coves-hosted, no stored session", session: sessionMissing, hosted: true, form: deleteStepForm(), origin: deletePageAllowedOrigin, wantStatus: http.StatusFound, wantLocation: "/delete-account", wantCookie: cookieCleared},
		{name: "Coves-hosted, stored session for another DID", session: sessionMismatched, hosted: true, form: deleteStepForm(), origin: deletePageAllowedOrigin, wantStatus: http.StatusFound, wantLocation: "/delete-account", wantCookie: cookieCleared},
		{name: "other PDS, no Origin", form: confirmForm(), wantStatus: http.StatusForbidden},
		{name: "other PDS, foreign Origin", form: confirmForm(), origin: "https://evil.example", wantStatus: http.StatusForbidden},
		{name: "Coves-hosted request_code, no Origin", hosted: true, form: requestCodeForm(), wantStatus: http.StatusForbidden},
		{name: "Coves-hosted delete, foreign Origin", hosted: true, form: deleteStepForm(), origin: "https://evil.example", wantStatus: http.StatusForbidden},
		{name: "allowed origin unset, no Origin", noAllowedOrigin: true, form: confirmForm(), wantStatus: http.StatusForbidden},
		{name: "Coves-hosted request_code, wrong CSRF token", hosted: true, form: withCSRFToken(requestCodeForm(), "not-the-session-token"), origin: deletePageAllowedOrigin, wantStatus: http.StatusForbidden},
		{name: "Coves-hosted delete, no CSRF token", hosted: true, form: withCSRFToken(deleteStepForm(), ""), origin: deletePageAllowedOrigin, wantStatus: http.StatusForbidden},
	} {
		t.Run(row.name, func(t *testing.T) {
			deleter := &fakeAccountDeleter{hosted: row.hosted}
			fixture := newDeletePageFixture(t, deletePageOptions{session: row.session, deleter: deleter, noAllowedOrigin: row.noAllowedOrigin})
			response := fixture.post(row.form, row.origin)

			if response.Code != row.wantStatus {
				t.Fatalf("expected status %d, got %d (Location %q)", row.wantStatus, response.Code, response.Header().Get("Location"))
			}
			if row.wantLocation != "" && response.Header().Get("Location") != row.wantLocation {
				t.Fatalf("expected Location %q, got %q", row.wantLocation, response.Header().Get("Location"))
			}
			if row.wantCookie == cookieCleared && !sessionCookieCleared(response) {
				t.Fatalf("expected the coves_session cookie to be cleared")
			}
			if len(*fixture.events) != 0 {
				t.Fatalf("expected nothing deleted, got %q", *fixture.events)
			}
			if len(deleter.calls) != 0 {
				t.Fatalf("expected no deleter calls, got %q", deleter.calls)
			}
		})
	}
}

// W3: a did form field never chooses the account; the stored session does.
func TestDeleteAccountSubmit_IgnoresTheFormDID(t *testing.T) {
	t.Run("other PDS erases the session DID", func(t *testing.T) {
		fixture := newDeletePageFixture(t, deletePageOptions{deleter: &fakeAccountDeleter{hosted: false}})
		form := confirmForm()
		form.Set("did", deletePageOtherDID)
		response := fixture.post(form, deletePageAllowedOrigin)
		if response.Code != http.StatusFound || response.Header().Get("Location") != "/delete-account/success" {
			t.Fatalf("expected a redirect to /delete-account/success, got %d %q", response.Code, response.Header().Get("Location"))
		}
		want := []string{
			"remove-profile-record did:plc:webdeletehosted session-web-delete-hosted",
			"delete-account did:plc:webdeletehosted",
		}
		if !sameStrings(*fixture.events, want) {
			t.Fatalf("expected the session DID erased:\nwant %q\ngot  %q", want, *fixture.events)
		}
	})
	t.Run("Coves-hosted passes the stored session to the deleter", func(t *testing.T) {
		deleter := hostedDeleter()
		fixture := newDeletePageFixture(t, deletePageOptions{deleter: deleter})
		form := deleteStepForm()
		form.Set("did", deletePageOtherDID)
		fixture.post(form, deletePageAllowedOrigin)
		want := []string{"delete-account did:plc:webdeletehosted correct-horse-battery-staple ABCDE-12345"}
		if !sameStrings(deleter.calls, want) {
			t.Fatalf("expected the deleter to get the stored session:\nwant %q\ngot  %q", want, deleter.calls)
		}
	})
}

// W4: GET picks the hosted two-step flow only when the deleter says the
// session is Coves-hosted.
func TestDeleteAccountPage_FlowChoice(t *testing.T) {
	for _, row := range []struct {
		name        string
		deleter     AccountDeleter
		target      string
		wantStep    []string
		wantConfirm bool
	}{
		{name: "Coves-hosted step 1", deleter: hostedDeleter(), target: "/delete-account", wantStep: []string{"password"}},
		{name: "Coves-hosted step 2", deleter: hostedDeleter(), target: "/delete-account?step=code", wantStep: []string{"code"}},
		{name: "other PDS", deleter: &fakeAccountDeleter{hosted: false}, target: "/delete-account", wantConfirm: true},
		{name: "other PDS ignores step=code", deleter: &fakeAccountDeleter{hosted: false}, target: "/delete-account?step=code", wantConfirm: true},
		{name: "no deleter configured", target: "/delete-account", wantConfirm: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			fixture := newDeletePageFixture(t, deletePageOptions{deleter: row.deleter})
			response := fixture.get(row.target)
			if response.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", response.Code)
			}
			page := parsePage(t, response.Body.String())
			if !sameStrings(page.attributes["data-delete-step"], row.wantStep) {
				t.Fatalf("expected data-delete-step %q, got %q", row.wantStep, page.attributes["data-delete-step"])
			}
			if page.hasInput("confirm") != row.wantConfirm {
				t.Fatalf("expected confirm checkbox present=%v, got %v", row.wantConfirm, page.hasInput("confirm"))
			}
		})
	}
}

// W4: POST confirm=true runs today's erasure only for other PDSes; a
// Coves-hosted session cannot use the old form.
func TestDeleteAccountSubmit_FlowChoice(t *testing.T) {
	for _, row := range []struct {
		name         string
		hosted       bool
		wantStatus   int
		wantLocation string
		wantEvents   []string
	}{
		{
			name: "other PDS confirm runs the AppView erasure", hosted: false,
			wantStatus: http.StatusFound, wantLocation: "/delete-account/success",
			wantEvents: []string{
				"remove-profile-record did:plc:webdeletehosted session-web-delete-hosted",
				"delete-account did:plc:webdeletehosted",
			},
		},
		{name: "Coves-hosted confirm is refused", hosted: true, wantStatus: http.StatusBadRequest},
	} {
		t.Run(row.name, func(t *testing.T) {
			deleter := &fakeAccountDeleter{hosted: row.hosted}
			fixture := newDeletePageFixture(t, deletePageOptions{deleter: deleter})
			response := fixture.post(confirmForm(), deletePageAllowedOrigin)
			if response.Code != row.wantStatus {
				t.Fatalf("expected status %d, got %d (Location %q)", row.wantStatus, response.Code, response.Header().Get("Location"))
			}
			if row.wantLocation != "" && response.Header().Get("Location") != row.wantLocation {
				t.Fatalf("expected Location %q, got %q", row.wantLocation, response.Header().Get("Location"))
			}
			if !sameStrings(*fixture.events, row.wantEvents) {
				t.Fatalf("expected events %q, got %q", row.wantEvents, *fixture.events)
			}
			if len(deleter.calls) != 0 {
				t.Fatalf("expected no deleter calls, got %q", deleter.calls)
			}
		})
	}
}

// W4b: the production PDS alias reaches the hosted flow through the real
// service.
func TestDeleteAccountPage_ProductionPDSAliasServesHostedFlow(t *testing.T) {
	pdsConfig := config.PDSConfig{URL: "https://coves.me", AdditionalURLs: []string{"https://pds.coves.me"}}
	var events []string
	service := accountdeletion.NewService(pdsConfig.IsCovesPDS, okBudget{}, &deletePageUserService{deletionRecordingUserService{events: &events}})
	fixture := newDeletePageFixture(t, deletePageOptions{hostURL: "https://pds.coves.me", deleter: service})

	response := fixture.get("/delete-account")
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", response.Code)
	}
	page := parsePage(t, response.Body.String())
	if want := []string{"password"}; !sameStrings(page.attributes["data-delete-step"], want) {
		t.Fatalf("expected data-delete-step %q for a pds.coves.me session, got %q", want, page.attributes["data-delete-step"])
	}
}

// W4c: each hosted step serves a form that can actually be submitted.
func TestDeleteAccountPage_HostedStepFormsAreUsable(t *testing.T) {
	for _, row := range []struct {
		name     string
		target   string
		step     string
		wantCode bool
		wantLink bool
	}{
		{name: "step 1", target: "/delete-account", step: "request_code", wantLink: true},
		{name: "step 2", target: "/delete-account?step=code", step: "delete", wantCode: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			fixture := newDeletePageFixture(t, deletePageOptions{deleter: hostedDeleter()})
			response := fixture.get(row.target)
			page := parsePage(t, response.Body.String())
			form, ok := page.stepForm(row.step)
			if !ok {
				t.Fatalf("expected a POST /delete-account form with hidden step=%q, got forms %+v", row.step, page.forms)
			}
			password, ok := form.input("password")
			if !ok || password.inputType != "password" {
				t.Fatalf("expected a password input named password, got %+v", form.inputs)
			}
			csrfToken, ok := form.input("csrf_token")
			if !ok || csrfToken.inputType != "hidden" || csrfToken.value == "" {
				t.Fatalf("expected a hidden csrf_token input with a value, got %+v", form.inputs)
			}
			if _, ok := form.input("code"); ok != row.wantCode {
				t.Fatalf("expected code input present=%v, got inputs %+v", row.wantCode, form.inputs)
			}
			if page.hasLink("/delete-account?step=code") != row.wantLink {
				t.Fatalf("expected link to /delete-account?step=code present=%v, got links %q", row.wantLink, page.links)
			}
		})
	}
}

// W5: hosted POST outcomes map to page state, status and cookie handling.
func TestDeleteAccountSubmit_HostedOutcomes(t *testing.T) {
	for _, row := range []struct {
		name           string
		form           url.Values
		requestCodeErr error
		deleteErr      error
		wantStatus     int
		wantLocation   string
		wantStep       []string
		wantError      []string
		wantCopy       string
		wantCleared    bool
		wantCalls      []string
	}{
		{
			name: "request_code ok shows step 2", form: requestCodeForm(),
			wantStatus: http.StatusOK, wantStep: []string{"code"},
			wantCalls: []string{"request-code did:plc:webdeletehosted correct-horse-battery-staple"},
		},
		{
			name: "delete ok redirects to the hosted success page", form: deleteStepForm(),
			wantStatus: http.StatusFound, wantLocation: "/delete-account/success?account=pds", wantCleared: true,
			wantCalls: []string{"delete-account did:plc:webdeletehosted correct-horse-battery-staple ABCDE-12345"},
		},
		{name: "request_code wrong password", form: requestCodeForm(), requestCodeErr: accountdeletion.ErrWrongPassword, wantStatus: http.StatusBadRequest, wantStep: []string{"password"}, wantError: []string{"wrong_password"}},
		{name: "request_code app password", form: requestCodeForm(), requestCodeErr: accountdeletion.ErrAppPassword, wantStatus: http.StatusBadRequest, wantStep: []string{"password"}, wantError: []string{"app_password"}},
		{name: "request_code taken down", form: requestCodeForm(), requestCodeErr: accountdeletion.ErrAccountTakenDown, wantStatus: http.StatusForbidden, wantStep: []string{"password"}, wantError: []string{"account_takedown"}},
		{name: "request_code attempt limit", form: requestCodeForm(), requestCodeErr: accountdeletion.ErrAttemptLimit, wantStatus: http.StatusTooManyRequests, wantStep: []string{"password"}, wantError: []string{"attempt_limit"}},
		{name: "request_code PDS email rate limit", form: requestCodeForm(), requestCodeErr: accountdeletion.ErrEmailRateLimited, wantStatus: http.StatusTooManyRequests, wantStep: []string{"password"}, wantError: []string{"email_rate_limited"}},
		{name: "request_code account email limit", form: requestCodeForm(), requestCodeErr: fmt.Errorf("spend: %w", emailbudget.ErrAccountLimitReached), wantStatus: http.StatusTooManyRequests, wantStep: []string{"password"}, wantError: []string{"email_rate_limited"}},
		{name: "request_code daily email budget", form: requestCodeForm(), requestCodeErr: fmt.Errorf("spend: %w", emailbudget.ErrDailyBudgetExhausted), wantStatus: http.StatusTooManyRequests, wantStep: []string{"password"}, wantError: []string{"email_budget_exhausted"}},
		{name: "request_code PDS outage", form: requestCodeForm(), requestCodeErr: errors.New("pds returned 500"), wantStatus: http.StatusBadGateway, wantStep: []string{"password"}, wantError: []string{"unavailable"}, wantCopy: "Nothing was deleted."},
		{name: "delete invalid code", form: deleteStepForm(), deleteErr: accountdeletion.ErrInvalidCode, wantStatus: http.StatusBadRequest, wantStep: []string{"code"}, wantError: []string{"invalid_code"}},
		{name: "delete wrong password", form: deleteStepForm(), deleteErr: accountdeletion.ErrWrongPassword, wantStatus: http.StatusBadRequest, wantStep: []string{"code"}, wantError: []string{"wrong_password"}},
		{name: "delete attempt limit", form: deleteStepForm(), deleteErr: accountdeletion.ErrAttemptLimit, wantStatus: http.StatusTooManyRequests, wantStep: []string{"code"}, wantError: []string{"attempt_limit"}},
		{name: "delete taken down", form: deleteStepForm(), deleteErr: accountdeletion.ErrAccountTakenDown, wantStatus: http.StatusForbidden, wantStep: []string{"code"}, wantError: []string{"account_takedown"}},
		// Step 2 failures other than a refusal may follow a committed PDS
		// deletion, so the page never says nothing was deleted.
		{name: "delete PDS outage", form: deleteStepForm(), deleteErr: errors.New("pds returned 503"), wantStatus: http.StatusBadGateway, wantStep: []string{"code"}, wantError: []string{"delete_unconfirmed"}, wantCopy: "We could not confirm the deletion. Submit again to finish."},
		{name: "delete PDS response lost", form: deleteStepForm(), deleteErr: fmt.Errorf("deleteAccount: %w", context.DeadlineExceeded), wantStatus: http.StatusBadGateway, wantStep: []string{"code"}, wantError: []string{"delete_unconfirmed"}, wantCopy: "We could not confirm the deletion. Submit again to finish."},
		{name: "delete erasure incomplete", form: deleteStepForm(), deleteErr: fmt.Errorf("%w: %w", accountdeletion.ErrErasureIncomplete, errors.New("database unavailable")), wantStatus: http.StatusInternalServerError, wantStep: []string{"code"}, wantError: []string{"erasure_incomplete"}, wantCopy: "Your account server deleted your account, but Coves could not finish removing its copy. Submit again to finish."},
	} {
		t.Run(row.name, func(t *testing.T) {
			deleter := &fakeAccountDeleter{hosted: true, requestCodeErr: row.requestCodeErr, deleteAccountErr: row.deleteErr}
			fixture := newDeletePageFixture(t, deletePageOptions{deleter: deleter})
			response := fixture.post(row.form, deletePageAllowedOrigin)

			if response.Code != row.wantStatus {
				t.Fatalf("expected status %d, got %d (Location %q)", row.wantStatus, response.Code, response.Header().Get("Location"))
			}
			if response.Header().Get("Location") != row.wantLocation {
				t.Fatalf("expected Location %q, got %q", row.wantLocation, response.Header().Get("Location"))
			}
			body := response.Body.String()
			if row.wantLocation == "" {
				page := parsePage(t, body)
				if !sameStrings(page.attributes["data-delete-step"], row.wantStep) {
					t.Fatalf("expected data-delete-step %q, got %q", row.wantStep, page.attributes["data-delete-step"])
				}
				if !sameStrings(page.attributes["data-delete-error"], row.wantError) {
					t.Fatalf("expected data-delete-error %q, got %q", row.wantError, page.attributes["data-delete-error"])
				}
				if row.wantCopy != "" && !strings.Contains(body, row.wantCopy) {
					t.Fatalf("expected the page to say %q", row.wantCopy)
				}
				if row.form.Get("step") == "delete" && strings.Contains(body, "Nothing was deleted") {
					t.Fatalf("expected a step 2 failure never to claim nothing was deleted")
				}
			}
			if sessionCookieCleared(response) != row.wantCleared {
				t.Fatalf("expected session cookie cleared=%v, got %v", row.wantCleared, sessionCookieCleared(response))
			}
			if strings.Contains(body, deletePagePassword) {
				t.Fatalf("expected the submitted password never echoed into the response body")
			}
			if row.wantCalls != nil && !sameStrings(deleter.calls, row.wantCalls) {
				t.Fatalf("expected deleter calls %q, got %q", row.wantCalls, deleter.calls)
			}
			if len(*fixture.events) != 0 {
				t.Fatalf("expected the web layer to run no profile-record removal or AppView erasure, got %q", *fixture.events)
			}
		})
	}
}

// W5: the success page says what was deleted.
func TestDeleteAccountSuccess_NamesWhatWasDeleted(t *testing.T) {
	for _, row := range []struct {
		target string
		want   []string
	}{
		{target: "/delete-account/success?account=pds", want: []string{"pds"}},
		{target: "/delete-account/success", want: []string{"appview"}},
		{target: "/delete-account/success?account=other", want: []string{"appview"}},
	} {
		t.Run(row.target, func(t *testing.T) {
			fixture := newDeletePageFixture(t, deletePageOptions{})
			response := fixture.success(row.target)
			if response.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", response.Code)
			}
			page := parsePage(t, response.Body.String())
			if !sameStrings(page.attributes["data-delete-success"], row.want) {
				t.Fatalf("expected data-delete-success %q, got %q", row.want, page.attributes["data-delete-success"])
			}
		})
	}
}

// W6: the privacy policy names the email relay that processes account email.
func TestPrivacyPage_NamesTheEmailRelay(t *testing.T) {
	templates, err := NewTemplates()
	if err != nil {
		t.Fatalf("NewTemplates: %v", err)
	}
	handlers := NewHandlers(templates, nil, nil, "", "")
	response := httptest.NewRecorder()
	handlers.PrivacyHandler(response, httptest.NewRequest(http.MethodGet, "/privacy", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", response.Code)
	}
	body := response.Body.String()
	for _, name := range []string{"Comail", "atmos.email"} {
		if !strings.Contains(body, name) {
			t.Errorf("expected the privacy policy to name %q", name)
		}
	}
}
