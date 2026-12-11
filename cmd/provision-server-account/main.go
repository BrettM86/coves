// Command provision-server-account creates the instance's server account on
// its PDS under SERVER_DID (a did:web), or confirms it already exists, and
// writes the DID document that names it to a file a web server publishes.
//
// It prints "created" or "exists" on stdout and exits 0, or prints the error
// on stderr and exits 1. scripts/ci-bootstrap.sh runs it twice: the second run
// must print "exists", which is the idempotency proof against the real PDS.
//
// Environment:
//
//	SERVER_DID                 the did:web the account is created under (required)
//	SERVER_HANDLE              the account's handle, listed in alsoKnownAs (required)
//	SERVER_REPO_PASSWORD       the account's password (required)
//	COVES_CI_SERVER_EMAIL      the account's email (default instance@local.coves.dev)
//	PDS_URL                    the PDS, also listed as #atproto_pds (required)
//	PDS_ADMIN_PASSWORD         mints the invite code createAccount needs (required)
//	LABEL_SIGNING_KEY          private multibase; its public key is #atproto_label (required)
//	APPVIEW_PUBLIC_URL         the #atproto_labeler service endpoint (required)
//	SERVER_DID_DOCUMENT_PATH   the file the document is written to (required)
//	SERVER_DID_DOCUMENT_URL    where that file is served, read back to confirm the key (required)
//
// No secret is printed.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"Coves/internal/serveraccount"
)

// provisionTimeout bounds the whole run, so a PDS that stops answering fails
// the bootstrap instead of hanging it.
const provisionTimeout = 2 * time.Minute

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "provision-server-account: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := serveraccount.ConfigFromEnvironment(os.Getenv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
	defer cancel()
	outcome, err := serveraccount.Provision(ctx, cfg)
	if err != nil {
		return err
	}
	fmt.Println(outcome)
	return nil
}
