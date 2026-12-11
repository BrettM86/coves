package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"Coves/internal/serveraccount"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/identity"
)

const (
	devServerDID    = "did:web:dev-server.coves.dev"
	devServerHandle = "coves-server.local.coves.dev"
	devRepoPassword = "dev-server-repo-password"
	devAdminPass    = "fake-admin-password"
	devAppViewURL   = "http://127.0.0.1:8081" // coves:allow-host-literal: APPVIEW_PUBLIC_URL, written into the document as #atproto_labeler, never dialled

	// The key the fake PDS holds for the account and recommends as #atproto.
	recommendedDIDKey    = "did:key:zQ3shhYCiL7t11zNteDaqBF4b6vKdvjKcUn2Gu3gxPyap6LMD"
	recommendedMultibase = "zQ3shhYCiL7t11zNteDaqBF4b6vKdvjKcUn2Gu3gxPyap6LMD"

	// A fixed label signing key pair for the exists path.
	givenLabelPrivateKey = "z3vLdLBNAJbC89Pp6UddxnZ939iUAi1BsVcc34g56b22HdBb"
	givenLabelPublicKey  = "zQ3shnKUkZKz1Lr87JrHyxVBqvD6rTYnvKjNeqXhdKpVEH95p"

	fakeAccessJWT = "fake-access-jwt"
)

// fakeDevPDS answers the XRPC calls serveraccount.Provision makes and serves
// the document file at /.well-known/did.json, standing in for both the dev PDS
// and the dev document server.
type fakeDevPDS struct {
	server       *httptest.Server
	documentPath string

	mu            sync.Mutex
	accountExists bool
	accountActive bool
	requests      []string
}

func newFakeDevPDS(t *testing.T, documentPath string, accountExists bool) *fakeDevPDS {
	t.Helper()
	fake := &fakeDevPDS{documentPath: documentPath, accountExists: accountExists, accountActive: accountExists}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)
	return fake
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (f *fakeDevPDS) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, strings.TrimPrefix(r.URL.Path, "/xrpc/"))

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
		if !f.accountExists {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "AuthenticationRequired", "message": "Invalid identifier or password"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"did": devServerDID, "handle": devServerHandle, "accessJwt": fakeAccessJWT, "refreshJwt": "fake-refresh-jwt",
			"active": f.accountActive,
		})
	case "/xrpc/com.atproto.sync.getLatestCommit":
		if r.URL.Query().Get("did") != devServerDID || !f.accountExists {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "RepoNotFound", "message": "Could not find repo for DID: " + r.URL.Query().Get("did")})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"cid": "bafyreie5737gdxlw5i64vzichcalba3z2v5n6icifvx5xytvske7mr3hpm", "rev": "3l3qo2vutsw2b"})
	case "/xrpc/com.atproto.server.describeServer":
		writeJSON(w, http.StatusOK, map[string]any{
			"did": "did:web:pds.test", "availableUserDomains": []string{".local.coves.dev"}, "inviteCodeRequired": true,
		})
	case "/xrpc/com.atproto.server.createInviteCode":
		user, pass, ok := r.BasicAuth()
		if !ok || user != "admin" || pass != devAdminPass {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "AuthenticationRequired"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"code": "pds-test-invite"})
	case "/xrpc/com.atproto.server.createAccount":
		if f.accountExists {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "InvalidRequest", "message": "Account already exists"})
			return
		}
		f.accountExists = true
		writeJSON(w, http.StatusOK, map[string]any{
			"did": devServerDID, "handle": devServerHandle, "accessJwt": fakeAccessJWT, "refreshJwt": "fake-refresh-jwt",
		})
	case "/xrpc/com.atproto.identity.getRecommendedDidCredentials":
		writeJSON(w, http.StatusOK, map[string]any{
			"alsoKnownAs":         []string{"at://" + devServerHandle},
			"verificationMethods": map[string]string{"atproto": recommendedDIDKey},
			"rotationKeys":        []string{},
			"services":            map[string]any{},
		})
	case "/xrpc/com.atproto.server.activateAccount":
		f.accountActive = true
		w.WriteHeader(http.StatusOK)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "MethodNotImplemented"})
	}
}

func (f *fakeDevPDS) requestCount(method string) int {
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

// devEnvironment is the closed environment run reads; labelSigningKey "" leaves
// LABEL_SIGNING_KEY unset.
func devEnvironment(fake *fakeDevPDS, documentPath, labelSigningKey string) func(string) string {
	values := map[string]string{
		"IS_DEV_ENV":               "true",
		"SERVER_DID":               devServerDID,
		"SERVER_HANDLE":            devServerHandle,
		"SERVER_REPO_PASSWORD":     devRepoPassword,
		"PDS_URL":                  fake.server.URL,
		"PDS_ADMIN_PASSWORD":       devAdminPass,
		"APPVIEW_PUBLIC_URL":       devAppViewURL,
		"SERVER_DID_DOCUMENT_PATH": documentPath,
		"SERVER_DID_DOCUMENT_URL":  fake.server.URL + "/.well-known/did.json",
	}
	if labelSigningKey != "" {
		values["LABEL_SIGNING_KEY"] = labelSigningKey
	}
	return func(name string) string { return values[name] }
}

// readEnvFile parses the KEY=VALUE lines run wrote.
func readEnvFile(t *testing.T, envFilePath string) map[string]string {
	t.Helper()
	file, err := os.Open(envFilePath)
	if err != nil {
		t.Fatalf("open the env file run wrote: %v", err)
	}
	defer func() { _ = file.Close() }()
	values := map[string]string{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !found {
			t.Errorf("env file line %q is not KEY=VALUE", line)
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		values[strings.TrimSpace(key)] = value
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read the env file run wrote: %v", err)
	}
	return values
}

func recommendedKey(t *testing.T) atcrypto.PublicKey {
	t.Helper()
	key, err := atcrypto.ParsePublicDIDKey(recommendedDIDKey)
	if err != nil {
		t.Fatalf("the test's own recommended did:key must parse: %v", err)
	}
	return key
}

// assertServerAtprotoPublicKey checks the env file's SERVER_ATPROTO_PUBLIC_KEY
// is the PDS's recommended key as a public multibase, the form config reads.
func assertServerAtprotoPublicKey(t *testing.T, envValues map[string]string) {
	t.Helper()
	value := envValues["SERVER_ATPROTO_PUBLIC_KEY"]
	key, err := atcrypto.ParsePublicMultibase(value)
	if err != nil {
		t.Errorf("env file SERVER_ATPROTO_PUBLIC_KEY = %q is not a public key multibase: %v", value, err)
		return
	}
	if !key.Equal(recommendedKey(t)) {
		t.Errorf("env file SERVER_ATPROTO_PUBLIC_KEY = %q, want the PDS's recommended key %q", value, recommendedMultibase)
	}
}

// TestRun_FreshDevStackCreatesTheServerAccount: with no account on the PDS and
// no LABEL_SIGNING_KEY, run creates the account, writes the document the dev
// document server publishes, and records the generated label key and the
// PDS-held key in the env file.
func TestRun_FreshDevStackCreatesTheServerAccount(t *testing.T) {
	directory := t.TempDir()
	documentPath := filepath.Join(directory, "data", "dev-server-did", "did.json")
	envFilePath := filepath.Join(directory, ".env.dev.server-account")
	fake := newFakeDevPDS(t, documentPath, false)
	var stdout bytes.Buffer

	if err := run(context.Background(), devEnvironment(fake, documentPath, ""), envFilePath, &stdout); err != nil {
		t.Fatalf("run: %v", err)
	}

	if !strings.Contains(stdout.String(), string(serveraccount.OutcomeCreated)) {
		t.Errorf("stdout does not report %q: %q", serveraccount.OutcomeCreated, stdout.String())
	}

	envValues := readEnvFile(t, envFilePath)
	labelSigningKey := envValues["LABEL_SIGNING_KEY"]
	labelPrivateKey, err := atcrypto.ParsePrivateMultibase(labelSigningKey)
	if err != nil {
		t.Fatalf("env file LABEL_SIGNING_KEY is not a private key multibase: %v", err)
	}
	labelPublicKey, err := labelPrivateKey.PublicKey()
	if err != nil {
		t.Fatalf("LABEL_SIGNING_KEY public key: %v", err)
	}
	assertServerAtprotoPublicKey(t, envValues)

	info, err := os.Stat(envFilePath)
	if err != nil {
		t.Fatalf("stat env file: %v", err)
	}
	if mode := info.Mode().Perm(); mode&0o044 != 0 {
		t.Errorf("env file mode %v lets group or other read the label signing key", mode)
	}
	if strings.Contains(stdout.String(), labelSigningKey) {
		t.Errorf("stdout contains the private LABEL_SIGNING_KEY: %q", stdout.String())
	}

	raw, err := os.ReadFile(documentPath)
	if err != nil {
		t.Fatalf("read the document at SERVER_DID_DOCUMENT_PATH: %v", err)
	}
	var document identity.DIDDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("the document is not a JSON DID document: %v (%q)", err, raw)
	}
	if document.DID.String() != devServerDID {
		t.Errorf("document id = %q, want %q", document.DID, devServerDID)
	}
	ident := identity.ParseIdentity(&document)
	if atprotoKey, err := ident.PublicKey(); err != nil || !atprotoKey.Equal(recommendedKey(t)) {
		t.Errorf("document #atproto = %v (err %v), want the PDS's recommended key %s", atprotoKey, err, recommendedMultibase)
	}
	if got := ident.PDSEndpoint(); got != fake.server.URL {
		t.Errorf("document #atproto_pds = %q, want PDS_URL %q", got, fake.server.URL)
	}
	if got := ident.GetServiceEndpoint("atproto_labeler"); got != devAppViewURL {
		t.Errorf("document #atproto_labeler = %q, want APPVIEW_PUBLIC_URL %q", got, devAppViewURL)
	}
	if documentLabelKey, err := ident.GetPublicKey("atproto_label"); err != nil || !documentLabelKey.Equal(labelPublicKey) {
		t.Errorf("document #atproto_label = %v (err %v), want the public key of the env file's LABEL_SIGNING_KEY %s",
			documentLabelKey, err, labelPublicKey.Multibase())
	}
}

// TestRun_ExistingServerAccountIsLeftAsIs: with the account active on the PDS
// and the served document already listing its key, run changes nothing on the
// PDS or in the document and records the given label key and the PDS-held key.
func TestRun_ExistingServerAccountIsLeftAsIs(t *testing.T) {
	directory := t.TempDir()
	documentPath := filepath.Join(directory, "data", "dev-server-did", "did.json")
	envFilePath := filepath.Join(directory, ".env.dev.server-account")
	fake := newFakeDevPDS(t, documentPath, true)

	// Fixture: the document a finished provisioning left behind.
	document, err := serveraccount.RenderDIDDocument(serveraccount.DocumentInput{
		DID: devServerDID, AtprotoKey: recommendedMultibase, LabelKey: givenLabelPublicKey,
		PDSURL: fake.server.URL, LabelerEndpoint: devAppViewURL, Handle: devServerHandle,
	})
	if err != nil {
		t.Fatalf("render the fixture document: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(documentPath), 0o755); err != nil {
		t.Fatalf("create the fixture document directory: %v", err)
	}
	if err := os.WriteFile(documentPath, document, 0o644); err != nil {
		t.Fatalf("write the fixture document: %v", err)
	}
	var stdout bytes.Buffer

	if err := run(context.Background(), devEnvironment(fake, documentPath, givenLabelPrivateKey), envFilePath, &stdout); err != nil {
		t.Fatalf("run: %v", err)
	}

	if !strings.Contains(stdout.String(), string(serveraccount.OutcomeExists)) {
		t.Errorf("stdout does not report %q: %q", serveraccount.OutcomeExists, stdout.String())
	}
	if strings.Contains(stdout.String(), givenLabelPrivateKey) {
		t.Errorf("stdout contains the private LABEL_SIGNING_KEY: %q", stdout.String())
	}
	for _, method := range []string{
		"com.atproto.server.createAccount",
		"com.atproto.server.activateAccount",
		"com.atproto.server.createInviteCode",
	} {
		if count := fake.requestCount(method); count != 0 {
			t.Errorf("run sent %d %s request(s) for an existing active account", count, method)
		}
	}
	after, err := os.ReadFile(documentPath)
	if err != nil {
		t.Fatalf("read the document after run: %v", err)
	}
	if !bytes.Equal(after, document) {
		t.Errorf("run changed the document of an existing account:\nbefore %s\nafter  %s", document, after)
	}

	envValues := readEnvFile(t, envFilePath)
	if got := envValues["LABEL_SIGNING_KEY"]; got != givenLabelPrivateKey {
		t.Errorf("env file LABEL_SIGNING_KEY = %q, want the given key", got)
	}
	assertServerAtprotoPublicKey(t, envValues)
}

// TestRun_ExistingAccountWithDifferentLabelKeyRefuses: with the account active
// on the PDS, no LABEL_SIGNING_KEY, and a document listing a label key run does
// not hold, run fails naming the mismatch and leaves no env file, rather than
// recording a freshly generated key the served document does not list.
func TestRun_ExistingAccountWithDifferentLabelKeyRefuses(t *testing.T) {
	directory := t.TempDir()
	documentPath := filepath.Join(directory, "data", "dev-server-did", "did.json")
	envFilePath := filepath.Join(directory, ".env.dev.server-account")
	fake := newFakeDevPDS(t, documentPath, true)

	// Fixture: a finished provisioning whose label key was given earlier and
	// is no longer in the environment or the env file.
	document, err := serveraccount.RenderDIDDocument(serveraccount.DocumentInput{
		DID: devServerDID, AtprotoKey: recommendedMultibase, LabelKey: givenLabelPublicKey,
		PDSURL: fake.server.URL, LabelerEndpoint: devAppViewURL, Handle: devServerHandle,
	})
	if err != nil {
		t.Fatalf("render the fixture document: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(documentPath), 0o755); err != nil {
		t.Fatalf("create the fixture document directory: %v", err)
	}
	if err := os.WriteFile(documentPath, document, 0o644); err != nil {
		t.Fatalf("write the fixture document: %v", err)
	}
	var stdout bytes.Buffer

	err = run(context.Background(), devEnvironment(fake, documentPath, ""), envFilePath, &stdout)
	if err == nil {
		t.Fatalf("run succeeded with a label key the DID document does not list; stdout %q", stdout.String())
	}
	if !strings.Contains(err.Error(), "#atproto_label") {
		t.Errorf("run error does not name the #atproto_label mismatch: %v", err)
	}
	if _, statErr := os.Stat(envFilePath); !os.IsNotExist(statErr) {
		t.Errorf("run left an env file after refusing (stat error %v)", statErr)
	}
}
