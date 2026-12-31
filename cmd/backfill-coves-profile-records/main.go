// Command backfill-coves-profile-records writes the social.coves.actor.profile
// record for every eligible signed-in user.
//
// It pages the users who hold at least one unexpired interactive OAuth
// session, resumes each one's most recently updated session, and creates
// social.coves.actor.profile/self with only $type and createdAt (the users
// row's creation time). It never overwrites or deletes a record. Users whose
// record is already known, author-hydration rows, bridged users and
// aggregators are skipped. A written or already existing record marks the
// user seen, so a second run skips them.
//
// Usage:
//
//	backfill-coves-profile-records -dry-run    # count only, writes nothing
//	backfill-coves-profile-records             # write
//
// It prints one line: written=N already_existed=N skipped=N failed=N
// would_write=N. A per-user failure is logged by DID and counted; the run
// exits non-zero only when listing candidates fails.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/config"
	"Coves/internal/core/communities"
	"Coves/internal/core/users"
	"Coves/internal/crypto/credentialcipher"

	postgresRepo "Coves/internal/db/postgres"

	_ "github.com/lib/pq"
)

func main() {
	dryRun := flag.Bool("dry-run", false,
		"count the users who would get a record; build no session, write nothing, mark no one")
	pageSize := flag.Int("page-size", 100, "candidates read per database page")
	runTimeout := flag.Duration("timeout", 2*time.Hour, "abandon the run after this long")
	flag.Parse()

	if *pageSize <= 0 {
		log.Fatalf("backfill-coves-profile-records: -page-size must be positive, got %d", *pageSize)
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("backfill-coves-profile-records: loading config: %v", err)
	}

	db, err := openDatabase(cfg)
	if err != nil {
		log.Fatalf("backfill-coves-profile-records: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancelDeadline := context.WithTimeout(ctx, *runTimeout)
	defer cancelDeadline()

	oauthClient, err := buildOAuthClient(cfg, db)
	if err != nil {
		log.Fatalf("backfill-coves-profile-records: %v", err)
	}

	repo, ok := postgresRepo.NewUserRepository(db).(users.CovesProfileRecordRepository)
	if !ok {
		log.Fatal("backfill-coves-profile-records: the user repository cannot read profile record candidates")
	}
	records := users.NewCovesProfileRecords(repo, users.NewCovesProfileRecordOAuthClientFactory(oauthClient.ClientApp))

	counts, err := records.Backfill(ctx, users.CovesProfileRecordBackfillOptions{DryRun: *dryRun, PageSize: *pageSize})
	fmt.Printf("written=%d already_existed=%d skipped=%d failed=%d would_write=%d\n",
		counts.Written, counts.AlreadyExisted, counts.Skipped, counts.Failed, counts.WouldWrite)
	if err != nil {
		log.Fatalf("backfill-coves-profile-records: %v", err)
	}
}

// allowPrivateHosts is the one conversion from configuration to SSRF policy
// in this binary, the counterpart of cmd/server's method of the same name.
func allowPrivateHosts(cfg *config.Config) bool { return cfg.IsDevEnv }

// openDatabase opens the AppView Postgres with the pool bounds from config.
func openDatabase(cfg *config.Config) (*sql.DB, error) {
	db, err := sql.Open("postgres", cfg.Database.URL)
	if err != nil {
		return nil, fmt.Errorf("opening the database: %w", err)
	}
	db.SetMaxOpenConns(cfg.Database.MaxOpenConns)
	db.SetMaxIdleConns(cfg.Database.MaxIdleConns)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("pinging the database: %w", err)
	}
	return db, nil
}

// buildOAuthClient assembles the OAuth client the users' stored sessions are
// resumed through, wired as cmd/server wires it.
func buildOAuthClient(cfg *config.Config, db *sql.DB) (*oauth.OAuthClient, error) {
	store := oauth.NewMobileAwareStoreWrapper(oauth.NewPostgresOAuthStore(db, 0))
	if cfg.Saves.CredentialKey != "" {
		cipher, err := credentialcipher.NewFromBase64(cfg.Saves.CredentialKey)
		if err != nil {
			return nil, fmt.Errorf("loading combined login key: %w", err)
		}
		store.UnwrapPostgresStore().ConfigureCombinedLogins(oauth.NewPostgresSavesAuthorizationStore(db, cipher), append(oauthScopes(), oauth.SavesScope), "", "")
	}
	client, err := oauth.NewOAuthClient(&oauth.OAuthConfig{
		PublicURL:                 cfg.OAuth.PublicURL,
		SealSecret:                cfg.OAuth.SealSecret,
		Scopes:                    oauthScopes(),
		DevMode:                   cfg.IsDevEnv,
		AllowPrivateIPs:           allowPrivateHosts(cfg),
		PLCURL:                    cfg.Identity.PLCURL,
		PDSURL:                    cfg.PDS.URL,
		ClientPrivateKeyMultibase: cfg.OAuth.ClientPrivateKeyMultibase,
		ClientKeyID:               cfg.OAuth.ClientKeyID,
	}, store)
	if err != nil {
		return nil, fmt.Errorf("initializing the OAuth client: %w", err)
	}
	return client, nil
}

// oauthScopes mirrors cmd/server's list, which is the authority. The command
// resumes the sessions cmd/server issued, and in dev mode the loopback
// client_id embeds the declared scopes, so any other list would send a
// client_id the sessions were not issued to: the first refresh would fail with
// invalid_grant and delete the session. main_test.go asserts the two lists are
// equal, because cmd/server's own test cannot — it is a different package.
func oauthScopes() []string {
	return []string{
		"atproto",
		"blob:*/*",
		"repo:social.coves.community.postv2?action=create&action=update&action=delete",
		"repo:social.coves.community.post?action=create&action=update&action=delete",
		"repo:social.coves.community.comment?action=create&action=update&action=delete",
		"repo:social.coves.community.profile?action=create&action=update&action=delete",
		"repo:social.coves.community.subscription?action=create&action=update&action=delete",
		"repo:social.coves.actor.profile?action=create&action=update&action=delete",
		"repo:social.coves.feed.vote?action=create&action=delete",
		"repo:social.coves.actor.block?action=create&action=delete",
		communities.CommunityBlockOAuthScope,
	}
}
