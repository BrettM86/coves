package serveraccount_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/serveraccount"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/auth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fixed K256 keys, generated once and pasted, so every expected value below is
// a literal rather than something computed by the code under test.
const (
	// atprotoPrivateKey and atprotoPublicKey are one pair: the account's own
	// signing key in the rendered document, and the key that signs B2's JWT.
	atprotoPrivateKey = "z3vLdLBNAJbC89Pp6UddxnZ939iUAi1BsVcc34g56b22HdBb"
	atprotoPublicKey  = "zQ3shnKUkZKz1Lr87JrHyxVBqvD6rTYnvKjNeqXhdKpVEH95p"
	// labelPublicKey is the label signing key (#atproto_label).
	labelPublicKey = "zQ3shtF2mRxaDpqu9STLjp2MgVTHbQfbhCa2NQiy4Z8r91qrx"
	// pdsHeldDIDKey and pdsHeldPublicKey are the key the fake PDS says it holds for the account,
	// as getRecommendedDidCredentials reports it (a did:key) and as a document
	// lists it (multibase).
	pdsHeldDIDKey    = "did:key:zQ3shhYCiL7t11zNteDaqBF4b6vKdvjKcUn2Gu3gxPyap6LMD"
	pdsHeldPublicKey = "zQ3shhYCiL7t11zNteDaqBF4b6vKdvjKcUn2Gu3gxPyap6LMD"

	// The endpoints a document lists are data written into it and read back,
	// never dialled; they are the CI stack's values.
	documentPDSURL          = "http://localhost:3001" // coves:allow-host-literal: a DID document field value, written and read back, never dialled
	documentLabelerEndpoint = "http://127.0.0.1:8081" // coves:allow-host-literal: a DID document field value, written and read back, never dialled

	serverDID       = "did:web:coves.social"
	serverHandle    = "coves-server.local.coves.dev"
	pdsDID          = "did:web:pds.test"
	createAccountLX = "com.atproto.server.createAccount"
)

// parseDocument reads a DID document the way an atProto service does: indigo's
// own parser, so the assertions are about what the network would believe.
func parseDocument(t *testing.T, raw []byte) (identity.DIDDocument, identity.Identity) {
	t.Helper()
	var doc identity.DIDDocument
	require.NoErrorf(t, json.Unmarshal(raw, &doc), "the rendered document is not a JSON DID document: %q", raw)
	return doc, identity.ParseIdentity(&doc)
}

func publicMultibase(t *testing.T, encoded string) atcrypto.PublicKey {
	t.Helper()
	key, err := atcrypto.ParsePublicMultibase(encoded)
	require.NoError(t, err, "the test's own literal key must parse")
	return key
}

func TestRenderDIDDocument_DocumentParsesToTheServerIdentity(t *testing.T) {
	t.Parallel()

	raw, err := serveraccount.RenderDIDDocument(serveraccount.DocumentInput{
		DID:             serverDID,
		AtprotoKey:      atprotoPublicKey,
		LabelKey:        labelPublicKey,
		PDSURL:          documentPDSURL,
		LabelerEndpoint: documentLabelerEndpoint,
		Handle:          serverHandle,
	})
	require.NoError(t, err)

	_, ident := parseDocument(t, raw)

	assert.Equal(t, syntax.DID(serverDID), ident.DID, "the document's id")
	declared, err := ident.DeclaredHandle()
	require.NoError(t, err, "the document must declare the handle in alsoKnownAs")
	assert.Equal(t, syntax.Handle(serverHandle), declared)

	atprotoKey, err := ident.GetPublicKey("atproto")
	require.NoError(t, err, "#atproto must be a key controlled by the DID")
	assert.True(t, atprotoKey.Equal(publicMultibase(t, atprotoPublicKey)), "#atproto must be the given account key")
	labelKey, err := ident.GetPublicKey("atproto_label")
	require.NoError(t, err, "#atproto_label must be a key controlled by the DID")
	assert.True(t, labelKey.Equal(publicMultibase(t, labelPublicKey)), "#atproto_label must be the given label key")

	assert.Equal(t, documentPDSURL, ident.PDSEndpoint())
	assert.Equal(t, documentLabelerEndpoint, ident.GetServiceEndpoint("atproto_labeler"))

	// indigo's accessors accept any key or service type, so the types a PDS
	// and the relay check are asserted separately.
	assert.Equal(t, "Multikey", ident.Keys["atproto"].Type)
	assert.Equal(t, "Multikey", ident.Keys["atproto_label"].Type)
	assert.Equal(t, "AtprotoPersonalDataServer", ident.Services["atproto_pds"].Type)
	assert.Equal(t, "AtprotoLabeler", ident.Services["atproto_labeler"].Type)
}

func TestRenderDIDDocument_RejectsANonMultibaseKey(t *testing.T) {
	t.Parallel()

	_, err := serveraccount.RenderDIDDocument(serveraccount.DocumentInput{
		DID:             serverDID,
		AtprotoKey:      "not-a-multibase-key",
		LabelKey:        labelPublicKey,
		PDSURL:          documentPDSURL,
		LabelerEndpoint: documentLabelerEndpoint,
		Handle:          serverHandle,
	})

	require.Error(t, err, "a document listing an unparseable #atproto key would fail every PDS check later, far from its cause")
}

// verifyServiceAuth checks token with indigo's own service-auth validator, as
// the PDS does, against key listed as issuer's #atproto. It returns the
// validated issuer and the token's exp.
func verifyServiceAuth(token, issuer string, key atcrypto.PublicKey, audience string) (syntax.DID, time.Time, error) {
	directory := identity.NewMockDirectory()
	directory.Insert(identity.Identity{
		DID:    syntax.DID(issuer),
		Handle: syntax.HandleInvalid,
		Keys:   map[string]identity.VerificationMethod{"atproto": {Type: "Multikey", PublicKeyMultibase: key.Multibase()}},
	})
	validator := auth.ServiceAuthValidator{Audience: audience, Dir: directory}
	lexMethod := syntax.NSID(createAccountLX)
	iss, err := validator.Validate(context.Background(), token, &lexMethod)
	if err != nil {
		return "", time.Time{}, err
	}

	// Signature, aud and lxm are validated above; the payload is now trusted
	// enough to read exp from.
	parts := strings.Split(token, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", time.Time{}, err
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", time.Time{}, err
	}
	return iss, time.Unix(claims.Exp, 0), nil
}

func TestCreateAccountServiceAuth_VerifiesForThePDSWithAShortExpiry(t *testing.T) {
	t.Parallel()

	privateKey, err := atcrypto.ParsePrivateMultibase(atprotoPrivateKey)
	require.NoError(t, err)

	before := time.Now()
	token, err := serveraccount.CreateAccountServiceAuth(privateKey, serverDID, pdsDID)
	after := time.Now()
	require.NoError(t, err)

	iss, exp, err := verifyServiceAuth(token, serverDID, publicMultibase(t, atprotoPublicKey), pdsDID)
	require.NoErrorf(t, err, "the createAccount service-auth JWT must verify against the signing key with aud %s and lxm %s",
		pdsDID, createAccountLX)
	assert.Equal(t, syntax.DID(serverDID), iss)
	// exp has whole-second resolution, so the lower bound is truncated.
	assert.Truef(t, exp.After(before.Truncate(time.Second)), "exp %v must be after the signing time %v", exp, before)
	assert.Falsef(t, exp.After(after.Add(5*time.Minute)), "exp %v must be at most 5 minutes after signing (%v)", exp, after)
}

// fakePDS is one httptest server standing in for the PDS and for the static
// file server that publishes Config.DocumentURL from Config.DocumentPath.
type fakePDS struct {
	server       *httptest.Server
	documentPath string
	// sessionExists decides whether createSession signs the account in.
	sessionExists bool
	// sessionDeactivated makes createSession report "active": false.
	sessionDeactivated bool
	// sessionStatus, when not zero, is the status createSession answers with
	// instead of signing in or refusing the password.
	sessionStatus int
	// repoExists decides whether getLatestCommit finds the account's repo. It
	// differs from sessionExists when the PDS refuses the password of an
	// account it holds.
	repoExists bool
	// pdsHeldKey is pdsHeldDIDKey parsed, compared as key material against
	// the document's multibase #atproto.
	pdsHeldKey atcrypto.PublicKey

	mu       sync.Mutex
	requests []string
	// createAccountVerifyErr is the result of verifying createAccount's bearer
	// JWT against the document file's #atproto at the moment it arrived.
	createAccountChecked   bool
	createAccountVerifyErr error
	createAccountIssuer    syntax.DID
	// activateKeyMatches records whether, when activateAccount arrived, the
	// document file's #atproto was the PDS-held key.
	activateChecked     bool
	activateKeyMatches  bool
	activateDocumentErr error
}

const (
	fakeAccessJWT = "fake-access-jwt"
	fakeAdminPass = "fake-admin-password"
	fakeInvite    = "pds-test-invite"
)

func newFakePDS(t *testing.T, documentPath string, sessionExists bool) *fakePDS {
	t.Helper()
	pdsHeldKey, err := atcrypto.ParsePublicDIDKey(pdsHeldDIDKey)
	require.NoError(t, err, "the test's own literal did:key must parse")
	fake := &fakePDS{documentPath: documentPath, sessionExists: sessionExists, repoExists: sessionExists, pdsHeldKey: pdsHeldKey}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)
	return fake
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// documentKey reads the document file and returns its #atproto key.
func (f *fakePDS) documentKey() (atcrypto.PublicKey, error) {
	raw, err := os.ReadFile(f.documentPath)
	if err != nil {
		return nil, err
	}
	var doc identity.DIDDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	ident := identity.ParseIdentity(&doc)
	return ident.PublicKey()
}

func (f *fakePDS) serve(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/xrpc/")
	f.mu.Lock()
	f.requests = append(f.requests, method)
	f.mu.Unlock()

	switch r.URL.Path {
	case "/.well-known/did.json":
		raw, err := os.ReadFile(f.documentPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	case "/xrpc/com.atproto.server.createSession":
		if f.sessionStatus != 0 {
			writeJSON(w, f.sessionStatus, map[string]string{"error": "InternalServerError", "message": "Internal Server Error"})
			return
		}
		if !f.sessionExists {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "AuthenticationRequired", "message": "Invalid identifier or password"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"did": serverDID, "handle": serverHandle, "accessJwt": fakeAccessJWT, "refreshJwt": "fake-refresh-jwt",
			"active": !f.sessionDeactivated,
		})
	case "/xrpc/com.atproto.sync.getLatestCommit":
		// The real PDS answers this unauthenticated: 400 RepoNotFound for a DID
		// it does not host, the latest commit for one it does.
		if r.URL.Query().Get("did") != serverDID || !f.repoExists {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "RepoNotFound", "message": "Could not find repo for DID: " + r.URL.Query().Get("did")})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"cid": "bafyreie5737gdxlw5i64vzichcalba3z2v5n6icifvx5xytvske7mr3hpm", "rev": "3l3qo2vutsw2b"})
	case "/xrpc/com.atproto.server.describeServer":
		writeJSON(w, http.StatusOK, map[string]any{
			"did": pdsDID, "availableUserDomains": []string{".local.coves.dev"}, "inviteCodeRequired": true,
		})
	case "/xrpc/com.atproto.server.createInviteCode":
		user, pass, ok := r.BasicAuth()
		if !ok || user != "admin" || pass != fakeAdminPass {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "AuthenticationRequired"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"code": fakeInvite})
	case "/xrpc/com.atproto.server.createAccount":
		f.mu.Lock()
		alreadyExists := f.repoExists
		f.repoExists = true
		f.mu.Unlock()
		if alreadyExists {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "InvalidRequest", "message": "Account already exists"})
			return
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		key, err := f.documentKey()
		var iss syntax.DID
		if err == nil {
			iss, _, err = verifyServiceAuth(token, serverDID, key, pdsDID)
		}
		f.mu.Lock()
		f.createAccountChecked, f.createAccountVerifyErr, f.createAccountIssuer = true, err, iss
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"did": serverDID, "handle": serverHandle, "accessJwt": fakeAccessJWT, "refreshJwt": "fake-refresh-jwt",
		})
	case "/xrpc/com.atproto.identity.getRecommendedDidCredentials":
		writeJSON(w, http.StatusOK, map[string]any{
			"alsoKnownAs":         []string{"at://" + serverHandle},
			"verificationMethods": map[string]string{"atproto": pdsHeldDIDKey},
			"rotationKeys":        []string{},
			"services":            map[string]any{},
		})
	case "/xrpc/com.atproto.server.activateAccount":
		key, err := f.documentKey()
		matches := false
		if err == nil {
			matches = key.Equal(f.pdsHeldKey)
		}
		f.mu.Lock()
		f.activateChecked, f.activateKeyMatches, f.activateDocumentErr = true, matches, err
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "MethodNotImplemented"})
	}
}

// writes returns the account-changing calls that reached the fake, in order.
func (f *fakePDS) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var writes []string
	for _, method := range f.requests {
		switch method {
		case "com.atproto.server.createInviteCode", "com.atproto.server.createAccount",
			"com.atproto.identity.getRecommendedDidCredentials", "com.atproto.server.activateAccount":
			writes = append(writes, method)
		}
	}
	return writes
}

// creationSequence is writes without createInviteCode: the order of the three
// calls that create, key and activate the account is what the PDS enforces.
func (f *fakePDS) creationSequence() []string {
	var sequence []string
	for _, method := range f.writes() {
		if method != "com.atproto.server.createInviteCode" {
			sequence = append(sequence, method)
		}
	}
	return sequence
}

// existingDocument is a served document that already lists the PDS-held key
// as #atproto: the state a finished provisioning leaves behind.
const existingDocument = `{"@context":["https://www.w3.org/ns/did/v1","https://w3id.org/security/multikey/v1"],` +
	`"id":"did:web:coves.social","alsoKnownAs":["at://coves-server.local.coves.dev"],` +
	`"verificationMethod":[` +
	`{"id":"did:web:coves.social#atproto","type":"Multikey","controller":"did:web:coves.social","publicKeyMultibase":"` + pdsHeldPublicKey + `"},` +
	`{"id":"did:web:coves.social#atproto_label","type":"Multikey","controller":"did:web:coves.social","publicKeyMultibase":"` + labelPublicKey + `"}],` +
	`"service":[{"id":"#atproto_pds","type":"AtprotoPersonalDataServer","serviceEndpoint":"` + documentPDSURL + `"},` +
	`{"id":"#atproto_labeler","type":"AtprotoLabeler","serviceEndpoint":"` + documentLabelerEndpoint + `"}]}`

// staleDocument is existingDocument with an #atproto key the PDS does not hold
// for the account: the document was replaced after provisioning.
var staleDocument = strings.Replace(existingDocument, pdsHeldPublicKey, atprotoPublicKey, 1)

func TestProvision(t *testing.T) {
	t.Parallel()

	for _, row := range []struct {
		name          string
		sessionExists bool
		// initialDocument is the document file's content before Provision; empty
		// means the file does not exist yet.
		initialDocument string
		// deactivated: the account exists but an earlier run stopped between
		// createAccount and activateAccount.
		deactivated bool
		// repaired: the account exists and Provision must rewrite the document
		// to the PDS-held key and activate the account, without creating it.
		repaired bool
	}{
		{name: "exists", sessionExists: true, initialDocument: existingDocument},
		{name: "missing", sessionExists: false},
		{name: "exists but deactivated", sessionExists: true, initialDocument: existingDocument, deactivated: true, repaired: true},
		{name: "active but document lists another key", sessionExists: true, initialDocument: staleDocument, repaired: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			documentPath := filepath.Join(t.TempDir(), "did.json")
			if row.initialDocument != "" {
				require.NoError(t, os.WriteFile(documentPath, []byte(row.initialDocument), 0o600))
			}
			fake := newFakePDS(t, documentPath, row.sessionExists)
			fake.sessionDeactivated = row.deactivated

			outcome, err := serveraccount.Provision(context.Background(), serveraccount.Config{
				DID:              serverDID,
				Handle:           serverHandle,
				Email:            "instance@local.coves.dev",
				Password:         "server-repo-password",
				PDSURL:           fake.server.URL,
				PDSAdminPassword: fakeAdminPass,
				LabelKey:         labelPublicKey,
				LabelerEndpoint:  documentLabelerEndpoint,
				DocumentPath:     documentPath,
				DocumentURL:      fake.server.URL + "/.well-known/did.json",
				HTTPClient:       fake.server.Client(),
			})
			require.NoError(t, err)

			if row.repaired {
				assert.Equal(t, serveraccount.OutcomeCreated, outcome)
				for _, method := range fake.writes() {
					assert.NotContainsf(t, []string{
						"com.atproto.server.createInviteCode", "com.atproto.server.createAccount",
					}, method, "an account that already exists must not be created again; %s reached the PDS", method)
				}
				fake.mu.Lock()
				defer fake.mu.Unlock()
				require.True(t, fake.activateChecked, "the account must be activated; activateAccount never reached the PDS")
				require.NoError(t, fake.activateDocumentErr, "the document file must hold a parseable #atproto key at activation")
				assert.True(t, fake.activateKeyMatches,
					"when activateAccount arrived, the served #atproto key was not the PDS-held key from getRecommendedDidCredentials")
				finalKey, keyErr := fake.documentKey()
				require.NoError(t, keyErr)
				assert.True(t, finalKey.Equal(fake.pdsHeldKey), "the document must be left listing the PDS-held key as #atproto")
				return
			}

			if row.sessionExists {
				assert.Equal(t, serveraccount.OutcomeExists, outcome)
				for _, method := range fake.writes() {
					assert.NotContainsf(t, []string{
						"com.atproto.server.createInviteCode",
						"com.atproto.server.createAccount", "com.atproto.server.activateAccount",
					}, method,
						"an existing, active account with a matching document must not be written to; %s reached the PDS", method)
				}
				after, readErr := os.ReadFile(documentPath)
				require.NoError(t, readErr)
				assert.Equal(t, existingDocument, string(after), "the document of an existing account must be left as it is")
				return
			}

			assert.Equal(t, serveraccount.OutcomeCreated, outcome)
			assert.Equal(t, []string{
				"com.atproto.server.createAccount",
				"com.atproto.identity.getRecommendedDidCredentials",
				"com.atproto.server.activateAccount",
			}, fake.creationSequence(), "a missing account is created, its PDS-held key fetched, and only then activated")

			fake.mu.Lock()
			defer fake.mu.Unlock()
			require.True(t, fake.createAccountChecked, "createAccount never reached the PDS")
			require.NoErrorf(t, fake.createAccountVerifyErr,
				"when createAccount arrived, the served document's #atproto key did not verify its service-auth JWT "+
					"(iss %s, aud %s, lxm %s); the PDS resolves the document and would refuse the account", serverDID, pdsDID, createAccountLX)
			assert.Equal(t, syntax.DID(serverDID), fake.createAccountIssuer)
			require.True(t, fake.activateChecked, "activateAccount never reached the PDS")
			require.NoError(t, fake.activateDocumentErr, "the document file must hold a parseable #atproto key at activation")
			assert.True(t, fake.activateKeyMatches,
				"when activateAccount arrived, the served #atproto key was not the PDS-held key from getRecommendedDidCredentials; "+
					"the PDS refuses activation until the document lists its signing key")
		})
	}
}

func provisionConfig(fake *fakePDS, documentPath string) serveraccount.Config {
	return serveraccount.Config{
		DID:              serverDID,
		Handle:           serverHandle,
		Email:            "instance@local.coves.dev",
		Password:         "server-repo-password",
		PDSURL:           fake.server.URL,
		PDSAdminPassword: fakeAdminPass,
		LabelKey:         labelPublicKey,
		LabelerEndpoint:  documentLabelerEndpoint,
		DocumentPath:     documentPath,
		DocumentURL:      fake.server.URL + "/.well-known/did.json",
		HTTPClient:       fake.server.Client(),
	}
}

// requestCount returns how many requests for method reached the fake.
func (f *fakePDS) requestCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, request := range f.requests {
		if request == method {
			count++
		}
	}
	return count
}

func TestProvision_RefusedPasswordForAnExistingRepoLeavesTheDocument(t *testing.T) {
	t.Parallel()

	documentPath := filepath.Join(t.TempDir(), "did.json")
	require.NoError(t, os.WriteFile(documentPath, []byte(existingDocument), 0o600))
	// The PDS holds the repo but refuses SERVER_REPO_PASSWORD (rotated, or the
	// account is taken down).
	fake := newFakePDS(t, documentPath, false)
	fake.repoExists = true

	_, err := serveraccount.Provision(context.Background(), provisionConfig(fake, documentPath))

	require.Error(t, err, "a refused password for an account the PDS holds is not a missing account")
	assert.Contains(t, err.Error(), serverDID, "the error must name the DID")
	assert.Contains(t, err.Error(), "AuthenticationRequired", "the error must keep the PDS error name")
	assert.NotContains(t, err.Error(), "server-repo-password", "the error must never carry the password")
	after, readErr := os.ReadFile(documentPath)
	require.NoError(t, readErr)
	assert.Equal(t, existingDocument, string(after),
		"the existing account's document must not be replaced with a key nobody holds")
	assert.Empty(t, fake.writes(), "no account-changing call may reach the PDS")
}

func TestProvision_CreateSessionServerErrorWritesNothing(t *testing.T) {
	t.Parallel()

	documentPath := filepath.Join(t.TempDir(), "did.json")
	fake := newFakePDS(t, documentPath, false)
	fake.sessionStatus = http.StatusInternalServerError

	_, err := serveraccount.Provision(context.Background(), provisionConfig(fake, documentPath))

	require.Error(t, err)
	assert.Empty(t, fake.writes(), "no account-changing call may reach the PDS")
	assert.Zero(t, fake.requestCount("com.atproto.sync.getLatestCommit"), "a PDS failure is not a refused password")
	_, statErr := os.Stat(documentPath)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "no document may be written")
}
