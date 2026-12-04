package pds

import (
	"context"
	"fmt"
	"net/http"
	"time"

	covesoauth "Coves/internal/atproto/oauth"

	atprotoapi "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// NewFromOAuthSession creates a commit-capable PDS client with DPoP auth.
// Each operation reloads the persisted session and retains the ClientApp's
// configured HTTP transport, including its SSRF guard and local development policy.
func NewFromOAuthSession(ctx context.Context, oauthClient *oauth.ClientApp, sessionData *oauth.ClientSessionData) (CommitClient, error) {
	apiClient, err := NewOAuthAPIClient(ctx, oauthClient, sessionData)
	if err != nil {
		return nil, err
	}
	return &client{
		apiClient: apiClient,
		did:       sessionData.AccountDID.String(),
		host:      sessionData.HostURL,
	}, nil
}

// NewOAuthAPIClient returns an XRPC client for the session's PDS with the same
// coordinated, persisted DPoP auth as NewFromOAuthSession: each request
// reloads the stored session under its coordination lock. A session that is
// gone fails with ErrSessionExpired.
func NewOAuthAPIClient(ctx context.Context, oauthClient *oauth.ClientApp, sessionData *oauth.ClientSessionData) (*atclient.APIClient, error) {
	if oauthClient == nil {
		return nil, fmt.Errorf("oauthClient is required")
	}
	if sessionData == nil {
		return nil, fmt.Errorf("sessionData is required")
	}

	sess, err := covesoauth.ResumeSession(ctx, oauthClient, sessionData.AccountDID, sessionData.SessionID)
	if err != nil {
		return nil, classifyResumeFailure(err,
			sessionData.AccountDID.String(), sessionData.SessionID)
	}
	apiClient := sess.APIClient()
	apiClient.Auth = &sessionAuth{app: oauthClient, did: sessionData.AccountDID, sessionID: sessionData.SessionID}
	return apiClient, nil
}

// classifyResumeFailure decides whether a failed session resume means the user
// must sign in again.
//
// Tag ONLY a session that is genuinely gone. ResumeSession is a session-store
// read plus a key parse, so its failures split two ways: the row is absent,
// past its expiry, or holds an unusable key that has just been deleted
// (terminal — signing in again is the fix), or the store itself failed (a
// database outage, an exhausted pool, a cancelled request).
//
// The distinction has to be made here because the API boundary checks
// re-authentication ahead of every other rule, so anything tagged expired
// answers 401. Tagging the whole class would turn a few seconds of database
// trouble into a sign-out for every user with a request in flight, and would
// hide the outage from 5xx alerting at the same time.
//
// Either way the cause stays wrapped, so it reaches the logs and — for a
// cancelled or timed-out request — still matches the boundary's lifecycle rules.
func classifyResumeFailure(err error, did, sessionID string) error {
	if isDeadSession(err) {
		return fmt.Errorf("failed to resume OAuth session for DID=%s, sessionID=%s: %w: %w",
			did, sessionID, ErrSessionExpired, err)
	}
	return fmt.Errorf("failed to resume OAuth session for DID=%s, sessionID=%s: %w",
		did, sessionID, err)
}

// NewFromPasswordAuth creates a PDS client using password authentication.
// This uses Bearer token authentication from com.atproto.server.createSession.
//
// Primarily used for:
// - E2E tests with local PDS
// - Development/debugging tools
// - Non-OAuth clients
//
// Note: This establishes a new session with the PDS. For repeated calls,
// consider using NewFromAccessToken if you already have a valid access token.
func NewFromPasswordAuth(ctx context.Context, host, handle, password string, opts ...ClientOption) (Client, error) {
	if host == "" {
		return nil, fmt.Errorf("host is required")
	}
	if handle == "" {
		return nil, fmt.Errorf("handle is required")
	}
	if password == "" {
		return nil, fmt.Errorf("password is required")
	}

	// Build the API client before createSession so the password-bearing login
	// request uses the same guarded transport as every request after it. Indigo's
	// LoginWithPasswordHost cannot be used here because it creates and uses an
	// http.DefaultClient internally before returning the APIClient to its caller.
	// coves:allow-bare-client: NewAPIClient installs http.DefaultClient (indigo atclient/apiclient.go:43); the next line replaces it before any request is made
	apiClient := atclient.NewAPIClient(host)
	apiClient.Client = newBearerHTTPClient(opts...)

	session, err := atprotoapi.ServerCreateSession(ctx, apiClient, &atprotoapi.ServerCreateSession_Input{
		Identifier: handle,
		Password:   password,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to login with password: %w", err)
	}

	did, err := syntax.ParseDID(session.Did)
	if err != nil {
		return nil, fmt.Errorf("parsing DID returned by password login: %w", err)
	}
	apiClient.Auth = &atclient.PasswordAuth{Session: atclient.PasswordSessionData{
		AccessToken:  session.AccessJwt,
		RefreshToken: session.RefreshJwt,
		AccountDID:   did,
		Host:         host,
	}}
	apiClient.AccountDID = &did

	return &client{
		apiClient: apiClient,
		did:       did.String(),
		host:      host,
	}, nil
}

// NewFromAccessToken creates a PDS client from an existing access token.
// This is useful when you already have a valid Bearer token (e.g., from createSession)
// and don't want to re-authenticate.
//
// WARNING: This creates a client with Bearer auth only. Do NOT use this with
// OAuth access tokens - those require DPoP proofs. Use NewFromOAuthSession instead.
func NewFromAccessToken(host, did, accessToken string, opts ...ClientOption) (Client, error) {
	if host == "" {
		return nil, fmt.Errorf("host is required")
	}
	if did == "" {
		return nil, fmt.Errorf("did is required")
	}
	if accessToken == "" {
		return nil, fmt.Errorf("accessToken is required")
	}

	// Create APIClient with Bearer auth
	// coves:allow-bare-client: NewAPIClient installs http.DefaultClient (indigo atclient/apiclient.go:43); the next line replaces it before any request is made
	apiClient := atclient.NewAPIClient(host)
	apiClient.Client = newBearerHTTPClient(opts...)
	apiClient.Auth = &bearerAuth{token: accessToken}

	return &client{
		apiClient: apiClient,
		did:       did,
		host:      host,
	}, nil
}

// bearerRequestTimeout bounds a single PDS request made through a Bearer-authed
// client.
//
// The value it replaces is http.DefaultClient's, which is ZERO — and zero in
// net/http means "wait forever". posts/service.go reaches this constructor on a
// request path, so a PDS that accepts a connection and then stops answering used
// to hold that goroutine for the life of the process. 30s matches the longest
// deadline anything else in this tree allows a PDS (blobs' upload POST), because
// this client carries record writes whose size is not bounded as tightly as a
// getRecord's.
const bearerRequestTimeout = 30 * time.Second

// bearerClientConfig is what the ClientOptions accumulate into.
type bearerClientConfig struct {
	// allowPrivateHosts opens the SSRF hatch. NEVER set in production.
	allowPrivateHosts bool

	// transportOptions is the TEST SEAM, and it is unexported deliberately: the
	// resolver seam these tests need must not be reachable from any non-test
	// package, which is the rule the new audit category enforces.
	transportOptions []covesoauth.Option
}

// ClientOption configures a Bearer-authed PDS client.
type ClientOption func(*bearerClientConfig)

// WithPrivateHostsAllowed disables the SSRF address guard on a Bearer-authed
// PDS client.
//
// THE NAME IS THE CONTRACT: production must not call this. The hosts these
// constructors dial are `community.PDSURL` — a per-community database field — and
// the AppView shares a network with its Postgres, its PDS, its Jetstream and a
// cloud metadata endpoint. Tests that drive a PDS on loopback pass it because
// loopback is exactly what the guard refuses, and a local dev stack runs its PDS
// on the developer's own machine.
func WithPrivateHostsAllowed() ClientOption { // coves:allow-ssrf-hatch: this IS the hatch itself; the name is the contract
	return func(c *bearerClientConfig) { c.allowPrivateHosts = true }
}

// withTransportOptions is the test seam, unexported so production cannot reach
// it. See bearerClientConfig.transportOptions.
func withTransportOptions(opts ...covesoauth.Option) ClientOption {
	return func(c *bearerClientConfig) { c.transportOptions = append(c.transportOptions, opts...) }
}

// PrivateHostOptions returns the options a caller holding an allow-private
// boolean should pass to these constructors: the hatch when it is set, and
// NOTHING when it is not.
//
// It mirrors oauth.PrivateAddressOptions and the same helper in imageproxy,
// blobs, unfurl and jetstream, and it is a function rather than an `if` at the
// call site for the reason documented there: `.env.ci:140` sets IS_DEV_ENV=true,
// so `make ci` takes the PERMISSIVE branch at every call site holding such a
// boolean. A unit test against this function is the only place in the repository
// where the branch production actually runs is ever evaluated.
//
// FALSE RETURNS ZERO OPTIONS, AND THAT IS THE CONTRACT — not "options that are
// safe", but none, so that what production gets is exactly the constructor's own
// defaults.
func PrivateHostOptions(allowPrivate bool) []ClientOption {
	if !allowPrivate {
		return nil
	}
	return []ClientOption{WithPrivateHostsAllowed()} // coves:allow-ssrf-hatch: the gate helper allow-branch; its false branch returns nothing
}

// newBearerHTTPClient builds the HTTP client the Bearer-authed PDS constructors
// install on their APIClient.
//
// # WHAT IT FIXES
//
// atclient.NewAPIClient leaves APIClient.Client as http.DefaultClient, and
// atclient's apiclient.go substitutes http.DefaultClient again when the field is
// nil — so the unguarded, un-timed default was reached two ways. The field is
// public and documented as customisable, so this is an assignment and not a
// wrapper.
//
// # WHAT THE ADDRESS GUARD IS FOR HERE
//
// The host these constructors dial is `community.PDSURL` — a per-community
// database column, written when a community is created or federated in, and read
// by posts.(*postService).deleteCommunityPost, posts.NewCommunityRepoFactory and
// cmd/rematerialize-posts's communityRepoOpener. deleteCommunityPost reaches this
// constructor on a REQUEST path, so the trigger is an ordinary API call.
//
// This client is Bearer-authed, which makes it the worse half of the two. The
// Authorization header is on the wire before any response exists, so "the
// address was dialled" and "a live PDS credential left the process" are the same
// event. A refused DNS answer costs an attacker a retry; a leaked bearer token
// is not recoverable.
//
// # THE PREVIOUS COMMENT ARGUED THIS COULD NOT BE DONE, AND WAS WRONG
//
// It claimed NewFromAccessToken's shape was pinned by a named function type at
// tests/testkit/pds.go's PasswordAuthFactory, so a variadic option parameter
// would break ~15 integration files. The type is GENERIC over the constructor,
// so widening it carries the option through and every direct call site compiles
// unchanged. What was true in that comment is that the guard cannot be switched
// on without a hatch — every integration and E2E test in this tree drives a PDS
// on loopback through these constructors, which is the address class the guard
// refuses. That is what PrivateHostOptions is for.
//
// # THE TIMEOUT IS THIS SITE'S OWN
//
// bearerRequestTimeout is re-applied over the shared client's 15s ceiling.
// Inheriting the shared value would halve the allowance for every PDS write in
// the AppView as a silent side effect of an SSRF fix.
func newBearerHTTPClient(opts ...ClientOption) *http.Client {
	cfg := &bearerClientConfig{}
	for _, opt := range opts {
		opt(cfg)
	}

	client := covesoauth.NewSSRFSafeHTTPClient(
		append(covesoauth.PrivateAddressOptions(cfg.allowPrivateHosts), cfg.transportOptions...)...,
	)
	client.Timeout = bearerRequestTimeout
	return client
}

// bearerAuth implements atclient.AuthMethod for simple Bearer token auth.
// This is used for password-based sessions where DPoP is not required.
type bearerAuth struct {
	token string
}

// Ensure bearerAuth implements atclient.AuthMethod.
var _ atclient.AuthMethod = (*bearerAuth)(nil)

// DoWithAuth adds the Bearer token to the request and executes it.
func (b *bearerAuth) DoWithAuth(c *http.Client, req *http.Request, _ syntax.NSID) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+b.token)
	return c.Do(req)
}
