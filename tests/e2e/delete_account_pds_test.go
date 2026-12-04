//go:build e2e

package e2e

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// TestE2E_DeleteAccountDeletesTheCovesHostedPDSAccount is the acceptance
// contract for the two-step /delete-account flow on a Coves-hosted account: the
// signed-in user enters their password, receives a deletion code from their
// PDS by email, enters the password and the code, and both the AppView's copy
// of the account and the PDS account itself are gone.
//
// Runs on the hermetic and dev stacks alike: the account is created with
// testkit's CreateAccount, which mints an invite only when the PDS requires one.
//
// The web requests carry Origin set to the origin the AppView itself publishes
// as its OAuth protected resource (APPVIEW_PUBLIC_URL), which is the only Origin
// POST /delete-account accepts. Reading it from the server rather than from the
// test's environment keeps the test right on a dev stack whose public URL
// differs from the address the test dials.
//
// The password, the session cookie and the mailed code never reach a log or a
// failure message: response bodies quoted in failures are scrubbed of all three.
func TestE2E_DeleteAccountDeletesTheCovesHostedPDSAccount(t *testing.T) {
	p := newPipeline(t)

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	email := testkit.UniqueIDWithPrefix(t, "del") + "@delete-account.test"
	account := p.PDS.CreateAccount(t, testkit.WithHandlePrefix("del"), testkit.WithEmail(email))
	cookie := p.AppView.SignIn(t, account)

	// Given the AppView serves the account's profile anonymously by DID.
	p.Await(t, "getProfile to serve the signed-in account "+account.DID, func() (bool, error) {
		profile, err := p.Profile(ctx, account.DID)
		if err != nil {
			return testkit.PendingIfNotFound(err)
		}
		return profile.DID == account.DID, nil
	})

	var resource struct {
		Resource string `json:"resource"`
	}
	require.NoError(t, p.AppView.Get(ctx, "/.well-known/oauth-protected-resource", &resource),
		"reading the AppView's published public URL")
	publicURL, err := url.Parse(resource.Resource)
	require.NoError(t, err, "the AppView's protected resource %q must be a URL", resource.Resource)
	require.NotEmpty(t, publicURL.Host, "the AppView's protected resource %q has no host", resource.Resource)
	origin := publicURL.Scheme + "://" + publicURL.Host

	page := deletePageClient{
		appView: p.AppView,
		cookie:  cookie,
		origin:  origin,
		secrets: []string{account.Password, cookie},
	}

	// When the user opens the delete page, then it asks for their password.
	status, _, body := page.do(t, ctx, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, status, "GET /delete-account: %s", body)
	require.Contains(t, body, `data-delete-step="password"`,
		"GET /delete-account for a Coves-hosted account must render the password step")

	// When they submit the password, then the page asks for the mailed code.
	// Each form posts back the CSRF token its page rendered.
	status, _, body = page.do(t, ctx, http.MethodPost, url.Values{
		"step":       {"request_code"},
		"password":   {account.Password},
		"csrf_token": {renderedCSRFToken(t, body)},
	})
	require.Equal(t, http.StatusOK, status, "POST /delete-account step=request_code: %s", body)
	require.Contains(t, body, `data-delete-step="code"`,
		"POST /delete-account step=request_code must render the code step")

	code := testkit.NewMailbox(testkit.Endpoints().MailCatcher.BaseURL).AwaitCode(t, account.Email)
	require.NotEmpty(t, code, "no account deletion code reached %s", account.Email)
	page.secrets = append(page.secrets, code)

	// When they submit the password and the code, then the account is deleted.
	status, location, body := page.do(t, ctx, http.MethodPost, url.Values{
		"step":       {"delete"},
		"password":   {account.Password},
		"code":       {code},
		"csrf_token": {renderedCSRFToken(t, body)},
	})
	require.Equal(t, http.StatusFound, status, "POST /delete-account step=delete: %s", body)
	require.Equal(t, "/delete-account/success?account=pds", location,
		"POST /delete-account step=delete must redirect to the hosted success page")

	// Then the AppView no longer serves the profile, and keeps not serving it.
	notFound := func() (bool, error) {
		_, err := p.Profile(ctx, account.DID)
		var statusErr *testkit.StatusError
		if !errors.As(err, &statusErr) {
			return false, err
		}
		return statusErr.StatusCode == http.StatusNotFound && statusErr.XRPCError == "ProfileNotFound", nil
	}
	gone, err := notFound()
	require.NoError(t, err, "getProfile for %s after deletion", account.DID)
	require.True(t, gone, "getProfile for %s after deletion must answer 404 ProfileNotFound", account.DID)
	p.Holds(t, "getProfile for the deleted account "+account.DID+" to stay 404 ProfileNotFound", notFound)

	// And the PDS no longer accepts the password: the account is gone, not the
	// PDS unreachable.
	err = p.PDS.Anon.Procedure(ctx, "com.atproto.server.createSession", map[string]string{
		"identifier": account.DID,
		"password":   account.Password,
	}, nil)
	require.Error(t, err, "createSession for %s must fail after the PDS account is deleted", account.DID)
	var statusErr *testkit.StatusError
	require.True(t, errors.As(err, &statusErr), "createSession after deletion: want an XRPC error, got %v", err)
	require.Equal(t, http.StatusUnauthorized, statusErr.StatusCode, "createSession after deletion: %v", err)
	require.Equal(t, "AuthenticationRequired", statusErr.XRPCError, "createSession after deletion: %v", err)
}

// renderedCSRFToken returns the csrf_token a rendered delete page's form
// carries.
func renderedCSRFToken(t *testing.T, body string) string {
	t.Helper()
	match := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(body)
	require.NotNil(t, match, "the delete page must render a csrf_token")
	return match[1]
}

// deletePageClient makes the browser's requests to /delete-account: the session
// cookie, the AppView's public Origin on POSTs, and no redirect following, so a
// 302 is observed rather than followed.
type deletePageClient struct {
	appView *testkit.AppView
	cookie  string
	origin  string
	// secrets are scrubbed out of every body the client returns.
	secrets []string
}

// do sends one request and returns the status, the Location header and the
// body with every secret replaced.
func (c deletePageClient) do(t *testing.T, ctx context.Context, method string, form url.Values) (int, string, string) {
	t.Helper()
	var reader io.Reader
	if form != nil {
		reader = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, c.appView.BaseURL+"/delete-account", reader)
	require.NoError(t, err, "building %s /delete-account", method)
	for name, values := range c.appView.Headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if method == http.MethodPost {
		req.Header.Set("Origin", c.origin)
	}
	req.AddCookie(&http.Cookie{Name: "coves_session", Value: c.cookie})

	client := &http.Client{
		Transport:     c.appView.HTTP.Transport,
		Timeout:       c.appView.HTTP.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	require.NoError(t, err, "%s /delete-account", method)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	require.NoError(t, err, "reading %s /delete-account", method)

	body := string(raw)
	for _, secret := range c.secrets {
		if secret != "" {
			body = strings.ReplaceAll(body, secret, "[redacted]")
		}
	}
	return resp.StatusCode, resp.Header.Get("Location"), body
}
