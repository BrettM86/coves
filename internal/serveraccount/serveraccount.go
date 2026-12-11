// Package serveraccount provisions the instance's server account on a PDS
// under the instance's own DID (SERVER_DID) and renders the DID document that
// names it.
//
// The DID is a did:web whose document is a static file this package writes;
// the PDS resolves that document while creating and activating the account, so
// the file has to list the right #atproto key at each step: a throwaway key
// that signs the createAccount service-auth JWT, then the key the PDS holds for
// the account before activation.
package serveraccount

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/auth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// createAccountServiceAuthLifetime bounds the createAccount JWT. It is used
// within seconds, so a short life limits what a leaked token could do.
const createAccountServiceAuthLifetime = time.Minute

// DocumentInput is what RenderDIDDocument writes into the DID document. Keys
// are public multibase strings.
type DocumentInput struct {
	DID, AtprotoKey, LabelKey, PDSURL, LabelerEndpoint, Handle string
}

// didDocument is indigo's DIDDocument plus the JSON-LD context, which indigo
// does not model but which a published document carries.
type didDocument struct {
	Context            []string                         `json:"@context"`
	DID                string                           `json:"id"`
	AlsoKnownAs        []string                         `json:"alsoKnownAs"`
	VerificationMethod []identity.DocVerificationMethod `json:"verificationMethod"`
	Service            []identity.DocService            `json:"service"`
}

// RenderDIDDocument renders the server account's DID document.
func RenderDIDDocument(input DocumentInput) ([]byte, error) {
	if _, err := syntax.ParseDID(input.DID); err != nil {
		return nil, fmt.Errorf("render DID document: %w", err)
	}
	// A key that does not parse would be published and then fail every PDS
	// and relay check later, far from its cause, so it is refused here.
	if _, err := atcrypto.ParsePublicMultibase(input.AtprotoKey); err != nil {
		return nil, fmt.Errorf("render DID document: #atproto key: %w", err)
	}
	if _, err := atcrypto.ParsePublicMultibase(input.LabelKey); err != nil {
		return nil, fmt.Errorf("render DID document: #atproto_label key: %w", err)
	}

	document := didDocument{
		Context:     []string{"https://www.w3.org/ns/did/v1", "https://w3id.org/security/multikey/v1"},
		DID:         input.DID,
		AlsoKnownAs: []string{"at://" + input.Handle},
		VerificationMethod: []identity.DocVerificationMethod{
			{ID: input.DID + "#atproto", Type: "Multikey", Controller: input.DID, PublicKeyMultibase: input.AtprotoKey},
			{ID: input.DID + "#atproto_label", Type: "Multikey", Controller: input.DID, PublicKeyMultibase: input.LabelKey},
		},
		Service: []identity.DocService{
			{ID: "#atproto_pds", Type: "AtprotoPersonalDataServer", ServiceEndpoint: input.PDSURL},
			{ID: "#atproto_labeler", Type: "AtprotoLabeler", ServiceEndpoint: input.LabelerEndpoint},
		},
	}
	raw, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("render DID document: %w", err)
	}
	return raw, nil
}

// CreateAccountServiceAuth signs the service-auth JWT a PDS requires to create
// an account under an existing DID.
func CreateAccountServiceAuth(key atcrypto.PrivateKey, did, pdsDID string) (string, error) {
	issuer, err := syntax.ParseDID(did)
	if err != nil {
		return "", fmt.Errorf("sign createAccount service auth: %w", err)
	}
	lexMethod := syntax.NSID("com.atproto.server.createAccount")
	token, err := auth.SignServiceAuth(issuer, pdsDID, createAccountServiceAuthLifetime, &lexMethod, key)
	if err != nil {
		return "", fmt.Errorf("sign createAccount service auth: %w", err)
	}
	return token, nil
}

// Config is what Provision needs to create or confirm the server account.
type Config struct {
	DID, Handle, Email, Password, PDSURL, PDSAdminPassword, LabelKey, LabelerEndpoint, DocumentPath, DocumentURL string
	HTTPClient                                                                                                   *http.Client
}

// ConfigFromEnvironment builds a Config from the environment variables
// cmd/provision-server-account documents, read through getenv. Errors name
// missing or malformed variables and never echo a secret.
func ConfigFromEnvironment(getenv func(string) string) (Config, error) {
	var missing []string
	required := func(name string) string {
		value := strings.TrimSpace(getenv(name))
		if value == "" {
			missing = append(missing, name)
		}
		return value
	}
	cfg := Config{
		DID:              required("SERVER_DID"),
		Handle:           required("SERVER_HANDLE"),
		Password:         required("SERVER_REPO_PASSWORD"),
		PDSURL:           required("PDS_URL"),
		PDSAdminPassword: required("PDS_ADMIN_PASSWORD"),
		LabelerEndpoint:  required("APPVIEW_PUBLIC_URL"),
		DocumentPath:     required("SERVER_DID_DOCUMENT_PATH"),
		DocumentURL:      required("SERVER_DID_DOCUMENT_URL"),
		Email:            strings.TrimSpace(getenv("COVES_CI_SERVER_EMAIL")),
		HTTPClient:       &http.Client{Timeout: 30 * time.Second}, // coves:allow-bare-client: both hosts are operator config (PDS_URL, SERVER_DID_DOCUMENT_URL)
	}
	labelSigningKey := required("LABEL_SIGNING_KEY")
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing environment: %s", strings.Join(missing, ", "))
	}
	if cfg.Email == "" {
		cfg.Email = "instance@local.coves.dev"
	}
	if !strings.HasPrefix(cfg.DID, "did:web:") {
		return Config{}, fmt.Errorf("SERVER_DID must be a did:web DID, got %q", cfg.DID)
	}

	// The error from parsing is deliberately not wrapped: it could echo the
	// private key material it failed on.
	privateKey, err := atcrypto.ParsePrivateMultibase(labelSigningKey)
	if err != nil {
		return Config{}, errors.New("LABEL_SIGNING_KEY is not a private key multibase")
	}
	publicKey, err := privateKey.PublicKey()
	if err != nil {
		return Config{}, fmt.Errorf("LABEL_SIGNING_KEY public key: %w", err)
	}
	cfg.LabelKey = publicKey.Multibase()
	return cfg, nil
}

// Outcome reports what Provision did.
type Outcome string

const (
	OutcomeCreated Outcome = "created"
	OutcomeExists  Outcome = "exists"
)

// errAuthenticationRequired marks a createSession refusal: either the account
// does not exist or the PDS refused the password of one it holds.
var errAuthenticationRequired = errors.New("authentication required")

// Provision creates the server account under cfg.DID, or confirms it exists.
func Provision(ctx context.Context, cfg Config) (Outcome, error) {
	client := &pdsClient{baseURL: strings.TrimSuffix(cfg.PDSURL, "/"), httpClient: cfg.HTTPClient}

	session, err := client.createSession(ctx, cfg.DID, cfg.Password)
	switch {
	case errors.Is(err, errAuthenticationRequired):
		// A refused password (rotated, or the account taken down) must not be
		// read as a missing account: createAccount would replace the served
		// document's #atproto with a key nobody holds before failing.
		repoExists, probeErr := client.repoExists(ctx, cfg.DID)
		if probeErr != nil {
			return "", fmt.Errorf("provision server account %s: createSession refused SERVER_REPO_PASSWORD and the repo check failed; the DID document was not changed: %w", cfg.DID, probeErr)
		}
		if repoExists {
			return "", fmt.Errorf("provision server account %s: the PDS holds this account but createSession refused SERVER_REPO_PASSWORD; the DID document was not changed: %w", cfg.DID, err)
		}
		return createAccount(ctx, cfg, client)
	case err != nil:
		return "", err
	}
	if session.DID != cfg.DID {
		return "", fmt.Errorf("provision server account: createSession signed in %s, expected %s", session.DID, cfg.DID)
	}

	recommendedKey, err := client.recommendedKey(ctx, session.AccessJWT)
	if err != nil {
		return "", err
	}
	servedKey, err := fetchDocumentKey(ctx, cfg.HTTPClient, cfg.DocumentURL)
	if err != nil {
		return "", err
	}
	if session.Active && servedKey.Equal(recommendedKey) {
		return OutcomeExists, nil
	}

	// The account exists but an earlier run stopped between createAccount and
	// activateAccount (or the document was replaced): finish the same steps
	// rather than leave the bootstrap wedged on an account it cannot recreate.
	if err := activate(ctx, cfg, client, session.AccessJWT, recommendedKey); err != nil {
		return "", err
	}
	return OutcomeCreated, nil
}

// createAccount creates the account under cfg.DID and activates it.
func createAccount(ctx context.Context, cfg Config, client *pdsClient) (Outcome, error) {
	// Both calls can fail on their own, so they run before the document is
	// replaced with the throwaway key.
	pdsDID, err := client.describeServerDID(ctx)
	if err != nil {
		return "", err
	}
	inviteCode, err := client.createInviteCode(ctx, cfg.PDSAdminPassword)
	if err != nil {
		return "", err
	}

	// The throwaway key only proves control of the DID to the PDS for
	// createAccount; the PDS generates the account's real signing key.
	throwawayKey, err := atcrypto.GeneratePrivateKeyK256()
	if err != nil {
		return "", fmt.Errorf("provision server account: generate key: %w", err)
	}
	throwawayPublic, err := throwawayKey.PublicKey()
	if err != nil {
		return "", fmt.Errorf("provision server account: throwaway public key: %w", err)
	}
	if err := writeDocument(cfg, throwawayPublic.Multibase()); err != nil {
		return "", err
	}

	token, err := CreateAccountServiceAuth(throwawayKey, cfg.DID, pdsDID)
	if err != nil {
		return "", err
	}
	accessJWT, err := client.createAccount(ctx, token, createAccountRequest{
		DID: cfg.DID, Handle: cfg.Handle, Email: cfg.Email, Password: cfg.Password, InviteCode: inviteCode,
	})
	if err != nil {
		return "", err
	}

	recommendedKey, err := client.recommendedKey(ctx, accessJWT)
	if err != nil {
		return "", err
	}
	if err := activate(ctx, cfg, client, accessJWT, recommendedKey); err != nil {
		return "", err
	}
	return OutcomeCreated, nil
}

// activate publishes the PDS-held key as #atproto and then activates the
// account. The order matters: the PDS refuses activation until the document
// lists its signing key.
func activate(ctx context.Context, cfg Config, client *pdsClient, accessJWT string, pdsKey atcrypto.PublicKey) error {
	if err := writeDocument(cfg, pdsKey.Multibase()); err != nil {
		return err
	}
	return client.activateAccount(ctx, accessJWT)
}

// writeDocument renders the document with atprotoKey and replaces the file in
// one rename, so the server publishing it never serves a partial document.
func writeDocument(cfg Config, atprotoKey string) error {
	raw, err := RenderDIDDocument(DocumentInput{
		DID: cfg.DID, AtprotoKey: atprotoKey, LabelKey: cfg.LabelKey,
		PDSURL: cfg.PDSURL, LabelerEndpoint: cfg.LabelerEndpoint, Handle: cfg.Handle,
	})
	if err != nil {
		return fmt.Errorf("provision server account: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(cfg.DocumentPath), ".did.json-*")
	if err != nil {
		return fmt.Errorf("provision server account: write DID document: %w", err)
	}
	defer func() { _ = os.Remove(temporary.Name()) }()
	if _, err := temporary.Write(raw); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("provision server account: write DID document: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("provision server account: write DID document: %w", err)
	}
	// Readable by the separate web server that publishes the file.
	if err := os.Chmod(temporary.Name(), 0o644); err != nil {
		return fmt.Errorf("provision server account: write DID document: %w", err)
	}
	if err := os.Rename(temporary.Name(), cfg.DocumentPath); err != nil {
		return fmt.Errorf("provision server account: write DID document: %w", err)
	}
	return nil
}

// fetchDocumentKey reads the served document's #atproto key, which is what the
// PDS and the relay will see, rather than the local file.
func fetchDocumentKey(ctx context.Context, httpClient *http.Client, documentURL string) (atcrypto.PublicKey, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, documentURL, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch served DID document: %w", err)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("fetch served DID document %s: %w", documentURL, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch served DID document %s: status %d", documentURL, response.StatusCode)
	}
	var document identity.DIDDocument
	if err := json.NewDecoder(response.Body).Decode(&document); err != nil {
		return nil, fmt.Errorf("fetch served DID document %s: %w", documentURL, err)
	}
	parsed := identity.ParseIdentity(&document)
	key, err := parsed.PublicKey()
	if err != nil {
		return nil, fmt.Errorf("served DID document %s: #atproto key: %w", documentURL, err)
	}
	return key, nil
}

// pdsClient makes the handful of XRPC calls provisioning needs.
type pdsClient struct {
	baseURL    string
	httpClient *http.Client
}

type sessionResponse struct {
	DID       string `json:"did"`
	AccessJWT string `json:"accessJwt"`
	// Active is a pointer because older PDSes omit it for active accounts.
	Active *bool `json:"active"`
}

type session struct {
	DID, AccessJWT string
	Active         bool
}

func (c *pdsClient) createSession(ctx context.Context, identifier, password string) (session, error) {
	var response sessionResponse
	err := c.call(ctx, http.MethodPost, "com.atproto.server.createSession", nil,
		map[string]string{"identifier": identifier, "password": password}, &response)
	var responseError *xrpcError
	if errors.As(err, &responseError) && responseError.status == http.StatusUnauthorized {
		return session{}, fmt.Errorf("createSession: %w: %w", errAuthenticationRequired, err)
	}
	if err != nil {
		return session{}, err
	}
	return session{DID: response.DID, AccessJWT: response.AccessJWT, Active: response.Active == nil || *response.Active}, nil
}

// repoExists reports whether the PDS hosts a repo for did, asking without
// credentials. Only RepoNotFound means absent: a deactivated or taken-down repo
// (RepoDeactivated, RepoTakendown) still exists, and any other failure is
// returned rather than guessed at.
func (c *pdsClient) repoExists(ctx context.Context, did string) (bool, error) {
	err := c.call(ctx, http.MethodGet, "com.atproto.sync.getLatestCommit?did="+url.QueryEscape(did), nil, nil, nil)
	if err == nil {
		return true, nil
	}
	var responseError *xrpcError
	if errors.As(err, &responseError) && responseError.status == http.StatusBadRequest {
		var body struct {
			Error string `json:"error"`
		}
		if json.Unmarshal([]byte(responseError.body), &body) == nil && body.Error == "RepoNotFound" {
			return false, nil
		}
	}
	return false, err
}

func (c *pdsClient) describeServerDID(ctx context.Context) (string, error) {
	var response struct {
		DID string `json:"did"`
	}
	if err := c.call(ctx, http.MethodGet, "com.atproto.server.describeServer", nil, nil, &response); err != nil {
		return "", err
	}
	if response.DID == "" {
		return "", errors.New("describeServer: response has no did")
	}
	return response.DID, nil
}

func (c *pdsClient) createInviteCode(ctx context.Context, adminPassword string) (string, error) {
	var response struct {
		Code string `json:"code"`
	}
	authorize := func(request *http.Request) { request.SetBasicAuth("admin", adminPassword) }
	if err := c.call(ctx, http.MethodPost, "com.atproto.server.createInviteCode", authorize,
		map[string]int{"useCount": 1}, &response); err != nil {
		return "", err
	}
	if response.Code == "" {
		return "", errors.New("createInviteCode: response has no code")
	}
	return response.Code, nil
}

type createAccountRequest struct {
	DID        string `json:"did"`
	Handle     string `json:"handle"`
	Email      string `json:"email"`
	Password   string `json:"password"`
	InviteCode string `json:"inviteCode"`
}

func (c *pdsClient) createAccount(ctx context.Context, serviceAuth string, body createAccountRequest) (string, error) {
	var response struct {
		AccessJWT string `json:"accessJwt"`
	}
	if err := c.call(ctx, http.MethodPost, "com.atproto.server.createAccount", bearer(serviceAuth), body, &response); err != nil {
		return "", err
	}
	if response.AccessJWT == "" {
		return "", errors.New("createAccount: response has no accessJwt")
	}
	return response.AccessJWT, nil
}

// recommendedKey returns the signing key the PDS holds for the account.
func (c *pdsClient) recommendedKey(ctx context.Context, accessJWT string) (atcrypto.PublicKey, error) {
	var response struct {
		VerificationMethods map[string]string `json:"verificationMethods"`
	}
	if err := c.call(ctx, http.MethodGet, "com.atproto.identity.getRecommendedDidCredentials", bearer(accessJWT), nil, &response); err != nil {
		return nil, err
	}
	key, err := atcrypto.ParsePublicDIDKey(response.VerificationMethods["atproto"])
	if err != nil {
		return nil, fmt.Errorf("getRecommendedDidCredentials: atproto key: %w", err)
	}
	return key, nil
}

func (c *pdsClient) activateAccount(ctx context.Context, accessJWT string) error {
	return c.call(ctx, http.MethodPost, "com.atproto.server.activateAccount", bearer(accessJWT), nil, nil)
}

func bearer(token string) func(*http.Request) {
	return func(request *http.Request) { request.Header.Set("Authorization", "Bearer "+token) }
}

// xrpcError is a non-2xx XRPC response. Its body is the PDS's error object,
// which names the failure and carries no credential.
type xrpcError struct {
	method string
	status int
	body   string
}

func (e *xrpcError) Error() string {
	return fmt.Sprintf("%s: status %d: %s", e.method, e.status, e.body)
}

// maximumErrorBody bounds how much of an error response is quoted.
const maximumErrorBody = 1024

func (c *pdsClient) call(ctx context.Context, method, nsid string, authorize func(*http.Request), body, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("%s: encode request: %w", nsid, err)
		}
		reader = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/xrpc/"+nsid, reader)
	if err != nil {
		return fmt.Errorf("%s: %w", nsid, err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if authorize != nil {
		authorize(request)
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("%s: %w", nsid, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		quoted, _ := io.ReadAll(io.LimitReader(response.Body, maximumErrorBody))
		return &xrpcError{method: nsid, status: response.StatusCode, body: strings.TrimSpace(string(quoted))}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		return fmt.Errorf("%s: decode response: %w", nsid, err)
	}
	return nil
}
