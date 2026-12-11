// Command dev-server-account sets up the dev stack's server account: it
// creates the account on the dev PDS under the dev SERVER_DID (a did:web the
// dev stack serves itself), or confirms it already exists, writes the DID
// document the dev document server publishes, and records the two keys the
// AppView needs in an env file.
//
// It is a thin wrapper over the provisioning cmd/provision-server-account
// runs, with two dev conveniences: when LABEL_SIGNING_KEY is unset it
// generates a K-256 label signing key, and it writes LABEL_SIGNING_KEY and
// SERVER_ATPROTO_PUBLIC_KEY to .env.dev.server-account (mode 0600, gitignored),
// which `make dev-server-account`, `make run` and `make run-web` source after
// .env.dev. Rerunning it is safe while .env.dev.server-account or
// LABEL_SIGNING_KEY holds the label key the DID document lists: an existing
// account is left as it is. Otherwise the run refuses, writes no env file, and
// says how to recover.
//
// Run it with `make dev-server-account`. It reads the same environment as
// cmd/provision-server-account. It prints the outcome and the public values,
// never the private key.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"Coves/internal/serveraccount"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/identity"
)

// envFilePath is where the generated keys are written, relative to the repo
// root `make dev-server-account` runs from.
const envFilePath = ".env.dev.server-account"

// provisionTimeout bounds the whole run, so a PDS that stops answering fails
// the setup instead of hanging it.
const provisionTimeout = 2 * time.Minute

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
	err := run(ctx, os.Getenv, envFilePath, os.Stdout)
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "dev-server-account: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, getenv func(string) string, envFilePath string, stdout io.Writer) error {
	labelSigningKey := getenv("LABEL_SIGNING_KEY")
	generatedLabelKey := labelSigningKey == ""
	if generatedLabelKey {
		generated, err := atcrypto.GeneratePrivateKeyK256()
		if err != nil {
			return fmt.Errorf("generate LABEL_SIGNING_KEY: %w", err)
		}
		labelSigningKey = generated.Multibase()
	}
	cfg, err := serveraccount.ConfigFromEnvironment(func(name string) string {
		if name == "LABEL_SIGNING_KEY" {
			return labelSigningKey
		}
		return getenv(name)
	})
	if err != nil {
		return err
	}

	// The document directory is bind-mounted into the dev document server;
	// creating it here covers a checkout where `make dev-up` has not run.
	if err := os.MkdirAll(filepath.Dir(cfg.DocumentPath), 0o755); err != nil {
		return fmt.Errorf("create the DID document directory: %w", err)
	}

	// A generated key is recorded before Provision, so a run that fails after
	// creating the account (whose document then lists this key) cannot lose
	// it. Only a missing env file is written here: an existing one may hold
	// the key the document lists.
	wroteGeneratedKey := false
	if generatedLabelKey {
		if _, err := os.Stat(envFilePath); errors.Is(err, fs.ErrNotExist) {
			if err := writeEnvFile(envFilePath, labelSigningKey, ""); err != nil {
				return err
			}
			wroteGeneratedKey = true
		} else if err != nil {
			return fmt.Errorf("check %s: %w", envFilePath, err)
		}
	}

	outcome, err := serveraccount.Provision(ctx, cfg)
	if err != nil {
		return err
	}

	atprotoKey, labelKey, err := documentKeys(cfg.DocumentPath)
	if err != nil {
		return err
	}
	// Provision confirms an existing account by its #atproto key only, so a
	// label key other than the one the document lists would be recorded as if
	// it signed labels the served document vouches for.
	if labelKey.Multibase() != cfg.LabelKey {
		if wroteGeneratedKey {
			if err := os.Remove(envFilePath); err != nil {
				return fmt.Errorf("remove %s after a #atproto_label mismatch: %w", envFilePath, err)
			}
		}
		return fmt.Errorf("the DID document %s lists #atproto_label %s, but the label key this run holds (%s) is a different key; %s was not written. Restore the %s that holds the listed key, or delete %s and the server account %s on the PDS, then rerun",
			cfg.DocumentPath, labelKey.Multibase(), labelKeySource(generatedLabelKey), envFilePath, envFilePath, cfg.DocumentPath, cfg.DID)
	}
	atprotoPublicKey := atprotoKey.Multibase()
	if err := writeEnvFile(envFilePath, labelSigningKey, atprotoPublicKey); err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "%s\nSERVER_DID=%s\nSERVER_HANDLE=%s\nSERVER_ATPROTO_PUBLIC_KEY=%s\nwrote LABEL_SIGNING_KEY and SERVER_ATPROTO_PUBLIC_KEY to %s\n",
		outcome, cfg.DID, cfg.Handle, atprotoPublicKey, envFilePath)
	return err
}

// labelKeySource names where run's label key came from, for the mismatch
// error; it never includes the key.
func labelKeySource(generated bool) string {
	if generated {
		return "LABEL_SIGNING_KEY was unset, so this run generated a new one"
	}
	return "LABEL_SIGNING_KEY from the environment or the env file"
}

// documentKeys reads the #atproto and #atproto_label keys from the DID
// document file Provision wrote or confirmed.
func documentKeys(documentPath string) (atprotoKey, labelKey atcrypto.PublicKey, err error) {
	raw, err := os.ReadFile(documentPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read the DID document: %w", err)
	}
	var document identity.DIDDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, nil, fmt.Errorf("parse the DID document %s: %w", documentPath, err)
	}
	ident := identity.ParseIdentity(&document)
	atprotoKey, err = ident.PublicKey()
	if err != nil {
		return nil, nil, fmt.Errorf("the DID document %s: #atproto key: %w", documentPath, err)
	}
	labelKey, err = ident.GetPublicKey("atproto_label")
	if err != nil {
		return nil, nil, fmt.Errorf("the DID document %s: #atproto_label key: %w", documentPath, err)
	}
	return atprotoKey, labelKey, nil
}

// writeEnvFile replaces path atomically with a file readable only by its
// owner, since it holds the private label signing key. An empty
// atprotoPublicKey leaves SERVER_ATPROTO_PUBLIC_KEY out, so sourcing the file
// does not blank a value .env.dev sets.
func writeEnvFile(path, labelSigningKey, atprotoPublicKey string) error {
	content := "# Generated by make dev-server-account; sourced after .env.dev. Do not commit.\n" +
		"LABEL_SIGNING_KEY=" + labelSigningKey + "\n"
	if atprotoPublicKey != "" {
		content += "SERVER_ATPROTO_PUBLIC_KEY=" + atprotoPublicKey + "\n"
	}
	// os.CreateTemp creates the file with mode 0600.
	temporary, err := os.CreateTemp(filepath.Dir(path), ".env.dev.server-account-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer func() { _ = os.Remove(temporary.Name()) }()
	if _, err := temporary.WriteString(content); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
