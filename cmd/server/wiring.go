package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"Coves/internal/api/handlers/common"
	"Coves/internal/api/middleware"
	"Coves/internal/atproto/identity"
	"Coves/internal/atproto/jetstream"
	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/config"
	"Coves/internal/core/accountbans"
	"Coves/internal/core/accountdeletion"
	"Coves/internal/core/adminreports"
	"Coves/internal/core/aggregators"
	"Coves/internal/core/blobreferences"
	"Coves/internal/core/blobs"
	"Coves/internal/core/blueskypost"
	"Coves/internal/core/bridgedvotes"
	"Coves/internal/core/classification"
	"Coves/internal/core/comments"
	"Coves/internal/core/communities"
	"Coves/internal/core/communityFeeds"
	"Coves/internal/core/communitysignals"
	"Coves/internal/core/communitysuggestions"
	"Coves/internal/core/discover"
	"Coves/internal/core/emailverification"
	"Coves/internal/core/feedgen"
	"Coves/internal/core/imageproxy"
	"Coves/internal/core/labels"
	"Coves/internal/core/mailer"
	"Coves/internal/core/media"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/internal/core/saves"
	"Coves/internal/core/signupemail"
	"Coves/internal/core/unfurl"
	"Coves/internal/core/userblocks"
	"Coves/internal/core/users"
	"Coves/internal/core/votes"
	"Coves/internal/crypto/credentialcipher"
	"Coves/internal/notify/telegram"
	"Coves/internal/validation"

	imageproxyhandlers "Coves/internal/api/handlers/imageproxy"
	moderationhandlers "Coves/internal/api/handlers/moderation"
	postgresRepo "Coves/internal/db/postgres"

	indigoauth "github.com/bluesky-social/indigo/atproto/auth"
	indigoidentity "github.com/bluesky-social/indigo/atproto/identity"
)

const (
	// identityHTTPTimeout bounds DID document fetches made while validating
	// aggregator service JWTs. The middleware passes the request context to
	// the validator, so cancellation is already honoured; this is the safety
	// net for a PLC directory that accepts connections but never answers.
	identityHTTPTimeout = 10 * time.Second

	// unfurlTimeout bounds fetching and parsing a link preview target.
	unfurlTimeout = 10 * time.Second

	// unfurlCacheTTL is how long a link preview is reused before refetching.
	unfurlCacheTTL = 24 * time.Hour

	// blueskyFetchTimeout bounds fetching a quoted Bluesky post.
	blueskyFetchTimeout = 10 * time.Second

	// blueskyCacheTTL is deliberately shorter than unfurlCacheTTL: a quoted
	// post's engagement counts go stale faster than a link's title does.
	blueskyCacheTTL = time.Hour

	// unfurlUserAgent identifies Coves to the sites it fetches previews from.
	unfurlUserAgent = "CovesBot/1.0 (+https://coves.social)"
)

// application holds every constructed dependency, wired once at startup and
// then read-only. It exists so the wiring can be split across focused
// functions without threading a dozen parameters through each one.
type application struct {
	cfg         *config.Config
	db          *sql.DB
	savedLookup common.SavedLookup
	// sessionCoordinationDB is the dedicated pool OAuth session operations hold
	// connections from; see openSessionCoordinationDatabase.
	sessionCoordinationDB *sql.DB
	// identityRefreshLockDB is the dedicated pool identity refreshes hold
	// their per-DID locks on; see openIdentityRefreshLockDatabase.
	identityRefreshLockDB *sql.DB
	// communityActionDB is the dedicated pool community action transactions
	// hold connections from; see openCommunityActionDatabase.
	communityActionDB *sql.DB
	credentialCipher  *credentialcipher.Cipher

	// Identity and authentication
	identityResolver         identity.Resolver
	uncachedIdentityResolver identity.UncachedResolver
	oauthClient              *oauth.OAuthClient
	oauthStore               *oauth.MobileAwareStoreWrapper
	oauthHandler             *oauth.OAuthHandler
	// emailVerificationService sends and checks a Coves-hosted account's
	// email verification code, and reports verified methods on /api/me.
	emailVerificationService *emailverification.Service
	// signupEmailService emails the sign-up form's 6-digit code before the
	// account exists and issues the sign-up ticket.
	signupEmailService signupemail.Service
	// accountDeletionService deletes a Coves-hosted account on its PDS from
	// the /delete-account page.
	accountDeletionService *accountdeletion.Service
	// covesProfileRecords writes the Coves profile record at sign-in and
	// removes a bare one before account deletion, through the user's session.
	covesProfileRecords  *users.CovesProfileRecords
	authMiddleware       *middleware.OAuthAuthMiddleware
	dualAuth             *middleware.DualAuthMiddleware
	serviceAuthValidator middleware.ServiceAuthValidator
	// labelerServiceAuthValidator accepts service JWTs issued for the
	// instance's #atproto_labeler service, the audience a PDS uses when it
	// proxies com.atproto.moderation.createReport to this labeler.
	labelerServiceAuthValidator middleware.ServiceAuthValidator
	instanceAdminAuth           *middleware.InstanceAdminMiddleware
	// moderationAuthority answers who is an instance admin. It is the
	// allowlist instanceAdminAuth checks, shared with the read paths that
	// hydrate viewer.moderation and with getViewerAuthority.
	moderationAuthority moderation.Authority
	// accountBans reads this instance's account bans for the read paths that
	// show a banned account's profile as suspended and its ban notice
	// (actor.getProfile, getViewerAuthority). nil serves no notice.
	accountBans accountbans.Reader

	// Repositories reused outside their own service (Jetstream consumers,
	// route options).
	userRepo      users.UserRepository
	communityRepo communities.Repository
	// actorSearchService serves people search; it reads only the users table.
	actorSearchService users.ActorSearchService
	// postRepo is held as the CONCRETE repository rather than posts.Repository:
	// the comment service's PostReader requires the admission-aware
	// VisibleHeaderView as well, and storing the narrower interface here would
	// erase it before the wiring could hand it over.
	postRepo    *postgresRepo.PostRepository
	voteRepo    votes.Repository
	commentRepo comments.Repository
	// notificationRepo is handed to the consumers that write notifications.
	notificationRepo notifications.Repository
	// The same repository also performs the hourly retention sweeps.
	notificationRetentionSweeper notifications.RetentionSweeper
	// seenPostsRetentionSweeper expires feed_seen_posts rows hourly.
	seenPostsRetentionSweeper seenPostsRetentionSweeper
	// blobReferenceRepo is handed to the post consumer, which records the
	// blobs each indexed post embed serves.
	blobReferenceRepo blobreferences.Repository
	userBlockRepo     userblocks.Repository
	aggregatorRepo    aggregators.Repository
	// admissionRepo is shared by the ingestion consumer, which WRITES the
	// per-(community, post) decisions, and the status query, which reads them.
	admissionRepo posts.AdmissionRepository
	// communityCommentRemovals is shared by the post consumer (removal records
	// and root arrival) and the comment consumer (comment arrival).
	communityCommentRemovals moderation.CommunityCommentRemovalStore
	// communityContentLabels is shared by the post consumer (contentLabel
	// records and post arrival) and the comment consumer (comment arrival).
	communityContentLabels moderation.CommunityContentLabelStore

	// Domain services
	userService      users.UserService
	communityService communities.Service
	// communityRoleAuthorizer decides community owner and moderator authority
	// over the role index; the community service and the community.get and
	// getViewerAuthority reads share it.
	communityRoleAuthorizer communities.RoleAuthorizer
	// communityStateService serves social.coves.moderation.getCommunityState.
	// It is an interface so an unwired field is a nil interface and route
	// registration panics on it.
	communityStateService moderationhandlers.CommunityStateGetter
	// communityActionService runs the community roster actions (resign,
	// remove) and the expired community write intent sweep.
	communityActionService *moderation.CommunityActionService
	// communityInvitations serves the community invitation procedures and
	// queries over the invitation service and the action service's accept.
	communityInvitations moderationhandlers.CommunityInvitationActions

	postService posts.Service
	// postStatusService answers post.getStatus. Separate from postService
	// because a status query needs the admissions store and nothing else, and
	// widening the write-path interface to reach it would make every test
	// double of posts.Service carry a method it has no opinion about.
	postStatusService posts.StatusService
	// communityWriter publishes acceptances and removals into the repos of
	// communities this AppView hosts. Shared by the acceptance engine, which
	// writes verdicts, and the post consumer, which withdraws an acceptance
	// when the author deletes the post it covers.
	communityWriter posts.CommunityRecordWriter

	// instanceRemovalWriter mirrors instance removals into hosted communities'
	// repos, over the same repo factory as communityWriter.
	instanceRemovalWriter posts.InstanceRemovalWriter
	// acceptanceQueue walks the undecided backlog. nil when the driver is
	// disabled (ACCEPTANCE_QUEUE_INTERVAL=0).
	acceptanceQueue         *posts.QueueDriver
	voteService             votes.Service
	commentService          comments.Service
	notificationService     notifications.Service
	notificationListService notifications.ListService
	preferencesService      notifications.PreferencesService
	userBlockService        userblocks.Service
	adminReportService      adminreports.Service
	// communityReportQueue serves a hosted community's report queue to its
	// owner, moderators and instance admins.
	communityReportQueue *adminreports.CommunityQueueService
	// communityAppealDenials serves community moderators' denials of the
	// appeals of their community's content labels.
	communityAppealDenials *adminreports.CommunityAppealDenialService
	// appealQueue serves the open nsfw label appeals to instance admins.
	appealQueue                adminreports.AppealQueueService
	moderationService          moderation.Service
	labelPublisher             *labels.Publisher // nil when LABEL_SIGNING_KEY is unset
	labelStream                *labels.Stream    // nil when LABEL_SIGNING_KEY is unset; Close ends its subscriptions
	mediaReconciler            *moderation.MediaReconciler
	cdnPurgeQueue              *moderation.CDNPurgeQueue
	communityRecordWriteQueue  *moderation.CommunityRecordWriteQueue
	roleRecordDeleteQueue      *moderation.RoleRecordDeleteQueue
	communitySuggestionService communitysuggestions.Service
	feedService                communityFeeds.Service
	feedGeneratorService       feedgen.Service
	feedRegistry               *feedgen.Registry
	discoverHotStateCleaner    discover.DiscoverHotStateCleaner
	// communityHostingRecordSync is the startup hosting-record sweep, started
	// by run as a background job.
	communityHostingRecordSync func(context.Context)
	aggregatorService          aggregators.Service
	apiKeyService              *aggregators.APIKeyService
	blueskyService             blueskypost.Service

	// Jetstream indexing infrastructure
	jetstreamState *jetstream.PostgresStateStore
	revGate        *jetstream.RevGate
	bridgeTrust    *jetstream.BridgeTrust
	// moderationOutcomeGates gate the recipients of moderation outcome
	// notifications; buildModerationOutcomeGates sets them.
	moderationOutcomeGates notifications.ModerationOutcomeGates
	// accountStatusStore and accountStatusConfirmer are shared by the users
	// consumer (#account events) and the account status recheck job, which
	// retries the confirmations that failed.
	accountStatusStore     *postgresRepo.AccountStatusRepository
	accountStatusConfirmer *jetstream.PDSRepoStatusConfirmer

	// bridgedVotePoller is nil unless TRUSTED_BRIDGE_PDS_HOSTS or
	// HOSTED_COMMUNITY_VOTE_BRIDGE_HOST is set.
	bridgedVotePoller *bridgedvotes.Poller

	// imageProxyHandler is nil when the image proxy is disabled.
	imageProxyHandler *imageproxyhandlers.Handler
	mediaPipeline     *media.Pipeline
	mediaUploads      *media.UploadService
	// authorRepoFactory opens an author's own repo: the browser session when
	// there is one, the aggregator's stored session otherwise.
	authorRepoFactory posts.AuthorRepoFactory
	// stopImageProxyCleanup halts the disk cache eviction job and the blocked
	// media purge job. Never nil.
	stopImageProxyCleanup context.CancelFunc
	// closeOnce guards Close, which is reached from both serve and run's
	// deferred cleanup on every shutdown.
	closeOnce sync.Once

	// communitySignals sends community nsfw flag alerts (after commit, from
	// the community consumer, and by its retry sweep) and the weekly digest.
	communitySignals      *communitysignals.Service
	communitySignalConfig communitysignals.Config

	// classificationRepo, classificationEvaluation and classificationWorker
	// are set only when CLASSIFIER_ENABLED is true; otherwise they are nil
	// and the post consumer enqueues nothing.
	classificationRepo       *postgresRepo.ClassificationRepository
	classificationEvaluation classification.Evaluation
	// classificationScoreAlerts is the parsed CLASSIFIER_SCORE_ALERTS, set by
	// buildClassifier when the classifier is enabled.
	classificationScoreAlerts []classification.ScoreAlertThreshold
	classificationWorker      *classification.Worker
	// newClassificationWorker is set by buildClassifier and called by
	// buildClassificationWorker after the image proxy is built.
	newClassificationWorker func(...classification.WorkerOption) *classification.Worker
	// classificationAutoLabelResults reads a job's persisted result for the
	// automatic labeler; buildClassifier sets it to the classification
	// repository.
	classificationAutoLabelResults classification.AutoLabelResultReader
	// classificationAutoLabelFailures counts the worker's automatic label
	// failures and is reported by classificationMetrics; set by
	// buildClassifier.
	classificationAutoLabelFailures *classification.AutoLabelFailureCounter
	// classificationPolicy is the policy buildClassifier loads once and shares.
	classificationPolicy classification.Policy
	// classificationReview serves the admin review endpoints. It is built
	// whether or not the classifier is enabled, so stored results stay
	// reviewable while the worker is off.
	classificationReview *classification.ReviewService
	// classificationReenqueue and classificationSummary serve the admin
	// operations endpoints. Both are built whether or not the classifier is
	// enabled; with it disabled the re-enqueue service has no evaluation and
	// refuses every request.
	classificationReenqueue *classification.ReenqueueService
	classificationSummary   *classification.SummaryService
	// classificationMetrics serves the admin metrics endpoint, built whether
	// or not the classifier is enabled.
	classificationMetrics *classification.MetricsService
	// classificationAuthPause is the worker's pause on a refused Cloudflare
	// token, shared with the metrics; nil when the classifier is disabled.
	classificationAuthPause *classification.ProviderAuthPause
	// classificationScoreAlertService delivers score alerts after commit and
	// by its retry sweep. It is set only when CLASSIFIER_ENABLED is true; it
	// sends only when Telegram is configured.
	classificationScoreAlertService *classification.ScoreAlertService

	// imageProxyService is nil when the image proxy is disabled.
	imageProxyService *imageproxy.ImageProxyService
}

// buildApplication constructs every repository, service, and middleware the
// server needs, in dependency order.
//
// Ordering here is load-bearing in a few places, each noted at the call site.
//
// On failure it cleans up whatever it already started and returns (nil, err),
// the conventional Go contract. Returning a usable value alongside an error
// and asking the caller to Close it would invert that convention. The deferred
// cleanup retains the constructed pointer separately: a `return nil, err`
// assigns nil to the named result before the defer executes.
func buildApplication(
	ctx context.Context,
	cfg *config.Config,
	db *sql.DB,
	sessionCoordinationDB *sql.DB,
	identityRefreshLockDB *sql.DB,
	communityActionDB *sql.DB,
	credentialCipher *credentialcipher.Cipher,
) (app *application, err error) {
	app = &application{
		cfg:                   cfg,
		db:                    db,
		sessionCoordinationDB: sessionCoordinationDB,
		identityRefreshLockDB: identityRefreshLockDB,
		communityActionDB:     communityActionDB,
		credentialCipher:      credentialCipher,
		stopImageProxyCleanup: func() {},
	}

	constructed := app
	defer func() {
		if err != nil {
			constructed.Close()
			app = nil
		}
	}()

	app.mediaPipeline, err = media.NewPipeline(cfg.Media.Upload)
	if err != nil {
		return nil, fmt.Errorf("creating media upload pipeline: %w", err)
	}
	uploadLimiter, err := media.NewUploadLimiter(cfg.Media.UploadLimit)
	if err != nil {
		return nil, fmt.Errorf("creating media upload limiter: %w", err)
	}
	app.mediaUploads = media.NewUploadService(app.mediaPipeline, uploadLimiter)

	app.buildIdentity()
	if err = app.buildAuth(); err != nil {
		return nil, err
	}
	// The classifier comes before the repositories: the community repository
	// enqueues classification jobs under its evaluation.
	if err = app.buildClassifier(); err != nil {
		return nil, err
	}
	if err = app.buildClassificationReview(); err != nil {
		return nil, err
	}
	if err = app.buildClassificationOperations(); err != nil {
		return nil, err
	}
	app.buildRepositories()
	if err = app.buildModerationOutcomeGates(); err != nil {
		return nil, err
	}
	app.buildAdmissionRepository()
	app.buildCommunityCommentRemovalRepository()
	app.buildCommunityContentLabelRepository()
	if err = app.buildServices(ctx); err != nil {
		return nil, err
	}
	moderationStore := app.buildModerationStore()
	app.cdnPurgeQueue, err = buildCDNPurgeQueue(app.cfg, cloudflareAPIBase, moderationStore)
	if err != nil {
		return nil, err
	}
	app.communityRecordWriteQueue = moderation.NewCommunityRecordWriteQueue(
		moderationStore, app.instanceRemovalWriter, app.admissionRepo, moderation.CommunityRecordWriteQueueConfig{})
	purger, err := app.buildImageProxy()
	if err != nil {
		return nil, err
	}
	app.moderationService, app.mediaReconciler, err = buildModeration(app.cfg, moderationDependencies{
		subjectReader:     moderation.NewRepositorySubjectReader(app.postRepo, app.commentRepo),
		store:             moderationStore,
		mediaBinder:       moderationStore,
		mediaPurger:       purger,
		communityResolver: app.communityService,
		handleResolver:    app.identityResolver,
		communities:       app.communityRepo,
		cdnPurgeQueue:     app.cdnPurgeQueue,
		communityRecords:  app.communityRecordWriteQueue,
	})
	if err != nil {
		return nil, err
	}
	// After the image proxy, which the worker reads images through, and after
	// moderation, which applies its automatic labels.
	app.buildClassificationWorker()
	app.buildJetstreamInfrastructure()
	if err = app.buildBridgedVotePoller(); err != nil {
		return nil, err
	}
	if tokens := app.savedTokens(); tokens != (saves.PageTokens{}) {
		app.savedLookup = common.SavedLookup{
			Access: app.oauthHandler, Tokens: tokens,
			Targets: app.postRepo.SavedTargets, Identities: app.postRepo.SavedIdentities,
		}
	}
	return app, nil
}

// startLabelPublisher builds and starts the label publisher and its stream.
// It reads the database, so it runs after buildApplication, which must not,
// and before the routes are registered and the HTTP listener starts.
func (a *application) startLabelPublisher(ctx context.Context) error {
	publisher, err := buildLabelPublisher(ctx, a.cfg, a.db)
	if err != nil {
		return err
	}
	a.labelPublisher = publisher
	if publisher != nil {
		a.labelStream = labels.NewStream(postgresRepo.NewLabelRepository(a.db), labels.StreamOptions{})
	}
	return nil
}

// Close releases resources owned by the application that are not tied to the
// process lifetime. It is safe to call more than once and from more than one
// goroutine — both serve and run's deferred cleanup reach it.
func (a *application) Close() {
	a.closeOnce.Do(func() {
		a.stopImageProxyCleanup()
		if a.labelStream != nil {
			a.labelStream.Close()
		}
	})
}

// allowPrivateHosts is the single conversion from configuration to SSRF policy
// in this binary. Every hatch-bearing call site below calls this rather than
// reading a.cfg.IsDevEnv, so there is one expression whose polarity has to be
// right and one place tested for the production branch
// (TestApplication_AllowPrivateHosts_IsOffUnderAProductionConfig).
//
// It deliberately does not read the environment: cfg.IsDevEnv is parsed once at
// boot, and an ambient read here would open every construction in this process
// at once — including productionPLCResolver, which must stay guarded in dev.
//
// NOT every a.cfg.IsDevEnv read belongs here. buildAuth's OAuthConfig.DevMode is
// an AUTHENTICATION gate (cookie Secure flags, redirect-URI validation) that
// happens to share the same input, and the two slog severity switches are about
// what an operator is told rather than about what may be dialled. Folding those
// in would make one accessor answer three different questions.
func (a *application) allowPrivateHosts() bool { return a.cfg.IsDevEnv }

func (a *application) buildIdentity() {
	// The hatch, and ONLY here. This resolver follows
	// cfg.Identity.ResolverPLCURL, which in dev is a PLC on the developer's own
	// machine. productionPLCResolver below is built from the same DefaultConfig
	// and must NOT get it — the two resolvers need opposite answers in the same
	// process, which is why this is an argument rather than something the
	// identity package works out for itself.
	identityOpts := identity.PrivateHostOptions(a.allowPrivateHosts())
	// HANDLE_WELL_KNOWN_HOSTS: the dev/CI-only redirect of the well-known leg of
	// handle verification to the local PDS. config.Load refuses it outside dev
	// and identity.DefaultConfig panics without the hatch above, so this line
	// cannot open it in production; it can only forget to pass it in dev, which
	// surfaces as every community resolving to handle.invalid.
	if len(a.cfg.Identity.WellKnownHosts) > 0 {
		identityOpts = append(identityOpts, identity.WithWellKnownHosts(a.cfg.Identity.WellKnownHosts))
	}
	// DID_WEB_HOSTS, gated the same way: in CI the instance's own
	// did:web:coves.social is served by a local front, and this resolver must
	// reach it as the service-JWT directory already does.
	if len(a.cfg.Identity.DIDWebHosts) > 0 {
		identityOpts = append(identityOpts, identity.WithDIDWebHosts(a.cfg.Identity.DIDWebHosts))
	}
	identityConfig := identity.DefaultConfig(identityOpts...)
	identityConfig.PLCURL = a.cfg.Identity.ResolverPLCURL
	if a.cfg.Identity.CacheTTL > 0 {
		identityConfig.CacheTTL = a.cfg.Identity.CacheTTL
	}
	identityConfig.NegativeCacheTTL = a.cfg.Identity.NegativeCacheTTL
	a.identityResolver = identity.NewResolver(a.db, identityConfig)
	a.uncachedIdentityResolver = identity.NewUncachedResolver(identityConfig)

	// The same expression the hatch above was derived from, not a second read of
	// the same config field: a log line describing the SSRF gate has to be unable
	// to disagree with the gate itself.
	if a.allowPrivateHosts() {
		slog.Warn("dev mode: identity resolver is using a local PLC directory",
			"plc_url", identityConfig.PLCURL)
	} else {
		slog.Info("identity resolver initialized", "plc_url", identityConfig.PLCURL)
	}
}

func (a *application) buildAuth() error {
	oauthConfig := &oauth.OAuthConfig{
		PublicURL:  a.cfg.OAuth.PublicURL,
		SealSecret: a.cfg.OAuth.SealSecret,
		Scopes:     oauthScopes(),
		DevMode:    a.cfg.IsDevEnv,
		// Private IPs are only resolvable in dev, where the PDS and PLC run
		// on localhost. In production this must stay off: it is what stops
		// OAuth from being pointed at an internal address.
		AllowPrivateIPs: a.allowPrivateHosts(),
		PLCURL:          a.cfg.Identity.PLCURL,
		PDSURL:          a.cfg.PDS.URL,
		// Setting both upgrades this to a confidential client, lifting the
		// 14-day session cap the authorization server imposes on public
		// clients. Our own defaults then apply — see oauth.NewOAuthClient.
		ClientPrivateKeyMultibase: a.cfg.OAuth.ClientPrivateKeyMultibase,
		ClientKeyID:               a.cfg.OAuth.ClientKeyID,
		SessionTTL:                oauth.DefaultSessionTTL,
	}

	// Session rows expire with the client's session lifetime. The wrapper
	// intercepts SaveAuthRequestInfo to capture mobile CSRF state from the
	// request context, so it must be what everything else holds.
	baseOAuthStore := oauth.NewCoordinatedPostgresOAuthStore(a.db, a.sessionCoordinationDB, oauthConfig.SessionTTL)
	a.oauthStore = oauth.NewMobileAwareStoreWrapper(baseOAuthStore)

	client, err := oauth.NewOAuthClient(oauthConfig, a.oauthStore)
	if err != nil {
		return fmt.Errorf("initializing OAuth client: %w", err)
	}
	a.oauthClient = client

	a.authMiddleware = middleware.NewOAuthAuthMiddleware(a.oauthClient, a.oauthStore)
	slog.Info("OAuth auth middleware initialized (sealed session tokens)")
	return nil
}

// oauthScopes lists the atProto OAuth scopes Coves requests. Each collection
// is scoped to the exact actions the AppView performs on the user's behalf.
func oauthScopes() []string {
	return []string{
		"atproto",
		"blob:*/*", // avatar and image uploads
		// The author-owned post collection: CreatePost, UpdatePost (§3.4),
		// post.delete AND the cutover tool all write postv2 through the author's
		// own OAuth session, so a scope-enforcing PDS refuses the entire write
		// path without this grant.
		"repo:social.coves.community.postv2?action=create&action=update&action=delete",
		// The deprecated collection is RETAINED through the drain: the cutover tool
		// deletes legacy community.post records through these same sessions (§11);
		// dropping it would strand every legacy record undeleteable.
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

func (a *application) hydrateServerIdentity(ctx context.Context, actor string) error {
	return jetstream.HydrateServerIdentity(ctx, a.userService, actor)
}

func (a *application) buildRepositories() {
	a.bridgeTrust = jetstream.NewBridgeTrust(a.cfg.Instance.TrustedBridgePDSHosts)
	if len(a.cfg.Instance.TrustedBridgePDSHosts) > 0 {
		slog.Info("bridgedStats provenance configured",
			"trusted_bridge_hosts", len(a.cfg.Instance.TrustedBridgePDSHosts))
	} else {
		slog.Info("no trusted bridge PDS hosts configured; bridgedStats will be ignored")
	}

	// Content of an account under this instance's in-force account ban is
	// hidden from every other viewer on these read paths.
	accountRestriction := postgresRepo.WithAccountRestrictionAuthority(a.cfg.Instance.DID)
	a.userRepo = postgresRepo.NewUserRepository(a.db)
	a.actorSearchService = users.NewActorSearchService(
		postgresRepo.NewUserSearchRepository(a.db, a.cfg.CursorSecret, accountRestriction))
	// The instance domain marks a community whose origin is this instance as
	// native in its nsfw flag events.
	communityOptions := []postgresRepo.AccountRestrictionOption{
		accountRestriction, postgresRepo.WithLocalInstanceDomain(a.cfg.Instance.Domain),
		postgresRepo.WithSubscriptionIdentity(jetstream.DebounceServerLookup(a.cfg.Identity.NegativeCacheTTL, a.hydrateServerIdentity)),
	}
	if a.classificationRepo != nil {
		a.classificationRepo.WithScoreAlertBridgeTrust(a.bridgeTrust.TrustsActor, a.bridgeTrust.TrustsPDS)
		communityOptions = append(communityOptions, postgresRepo.WithCommunityClassification(a.classificationEvaluation))
	}
	a.communityRepo = postgresRepo.NewCommunityRepository(a.db, a.credentialCipher, communityOptions...)
	a.postRepo = postgresRepo.NewPostRepository(a.db, accountRestriction)
	a.voteRepo = postgresRepo.NewVoteRepository(a.db)
	a.commentRepo = postgresRepo.NewCommentRepository(a.db, accountRestriction)
	a.blobReferenceRepo = postgresRepo.NewBlobReferenceRepository(a.db)
	notificationOptions := []postgresRepo.NotificationRepositoryOption{
		postgresRepo.WithNotificationAccountRestrictionAuthority(a.cfg.Instance.DID),
	}
	// Either poller setting can apply bridged upvote totals, so either turns
	// them on in upvote notification groups.
	if a.bridgedVotePollerConfigured() {
		notificationOptions = append(notificationOptions, postgresRepo.WithBridgedUpvoteTotals())
	}
	a.notificationRepo = postgresRepo.NewNotificationRepository(a.db, notificationOptions...)
	a.notificationRetentionSweeper = a.notificationRepo.(notifications.RetentionSweeper)
	a.seenPostsRetentionSweeper = postgresRepo.NewFeedSeenRepository(a.db)
	a.userBlockRepo = postgresRepo.NewUserBlockRepository(a.db)
	a.aggregatorRepo = postgresRepo.NewAggregatorRepository(a.db, a.credentialCipher)
}

// buildModerationOutcomeGates builds the moderation outcome notification gates
// from the instance DID and bridge trust. buildRepositories must run first.
func (a *application) buildModerationOutcomeGates() error {
	gates, err := notifications.NewModerationOutcomeGates(a.cfg.Instance.DID, a.bridgeTrust)
	if err != nil {
		return fmt.Errorf("build moderation outcome notification gates: %w", err)
	}
	a.moderationOutcomeGates = gates
	return nil
}

// buildAdmissionRepository builds the admission repository, which writes
// content removal notifications through the moderation outcome gates.
// buildModerationOutcomeGates must run first.
func (a *application) buildAdmissionRepository() {
	a.admissionRepo = postgresRepo.NewAdmissionRepository(a.db, a.moderationOutcomeGates,
		postgresRepo.WithAccountBanAuthority(a.cfg.Instance.DID), postgresRepo.WithAdmissionIdentity(a.hydrateServerIdentity))
}

// buildCommunityCommentRemovalRepository builds the community comment removal
// store, which writes content removal notifications through the moderation
// outcome gates. buildModerationOutcomeGates must run first.
func (a *application) buildCommunityCommentRemovalRepository() {
	a.communityCommentRemovals = postgresRepo.NewCommunityCommentRemovalRepository(a.db, a.moderationOutcomeGates)
}

// buildCommunityContentLabelRepository builds the community content label
// store, which writes community mark and appeal notifications through the
// moderation outcome gates. buildModerationOutcomeGates must run first.
func (a *application) buildCommunityContentLabelRepository() {
	a.communityContentLabels = postgresRepo.NewCommunityContentLabelRepository(a.db, a.moderationOutcomeGates)
}

// buildModerationStore builds the moderation store the moderation service
// writes through, gated on the instance DID and bridge trust for the outcome
// notifications it inserts. buildModerationOutcomeGates must run first.
func (a *application) buildModerationStore() *postgresRepo.ModerationRepository {
	return postgresRepo.NewModerationRepository(a.db, a.moderationOutcomeGates)
}

// buildAdminReportRepository builds the admin report repository, gated on the
// instance DID and bridge trust for the appeal denial notifications it
// inserts. buildModerationOutcomeGates must run first.
func (a *application) buildAdminReportRepository() adminreports.Repository {
	return postgresRepo.NewAdminReportRepository(a.db, a.moderationOutcomeGates)
}

// buildMailer builds the AppView's SMTP mailer, or returns nil when the SMTP
// settings are unset.
func (a *application) buildMailer() (mailer.Mailer, error) {
	if a.cfg.Signup.EmailSMTPURL == "" {
		return nil, nil
	}
	smtpMailer, err := mailer.NewSMTPMailer(a.cfg.Signup.EmailSMTPURL, a.cfg.Signup.EmailFromAddress)
	if err != nil {
		// The mailer's errors never repeat the URL, which holds the password.
		return nil, fmt.Errorf("APPVIEW_EMAIL_SMTP_URL: %w", err)
	}
	return smtpMailer, nil
}

// buildSignupEmailService builds the requestSignupEmailCode service. Without
// a Turnstile secret its verifier stays nil, so every request answers
// SignupDisabled; with a nil mail (no SMTP settings) every ticket is issued
// with verification skipped. Keyed hashes use CURSOR_SECRET.
func (a *application) buildSignupEmailService(mail mailer.Mailer) signupemail.Service {
	var verifier signupemail.TurnstileVerifier
	if a.cfg.Signup.TurnstileSecretKey != "" {
		verifier = users.NewCloudflareTurnstile(
			a.cfg.Signup.TurnstileSecretKey,
			users.WithSiteverifyURL(a.cfg.Signup.TurnstileSiteverifyURL),
		)
	}
	return signupemail.NewService(
		verifier,
		postgresRepo.NewSignupEmailBudget(a.db, a.cfg.Signup.EmailDailyBudget),
		mail,
		postgresRepo.NewSignupEmailTicketRepository(a.db),
		a.cfg.CursorSecret,
	)
}

// buildSignupTickets builds the sign-up ticket redeemer createAccount checks
// and claims tickets with. It exists under the same condition as the
// requestSignupEmailCode verifier (a Turnstile secret), since no ticket can be
// issued otherwise; without it createAccount answers SignupDisabled.
func (a *application) buildSignupTickets() users.SignupTickets {
	if a.cfg.Signup.TurnstileSecretKey == "" {
		return nil
	}
	return signupemail.NewTicketRedeemer(postgresRepo.NewSignupEmailTicketRepository(a.db), a.cfg.CursorSecret, nil)
}

func (a *application) buildServices(ctx context.Context) error {
	// Profile backfill covers users indexed without profile data — typically
	// because their profile firehose event was missed — by fetching
	// social.coves.actor.profile from their PDS asynchronously while the user
	// is indexed, by either door: the firehose's IndexUser and the OAuth
	// callback's IndexAuthenticatedUser share that tail.
	a.accountBans = postgresRepo.NewAccountBanVisibilityReader(a.db, a.cfg.Instance.DID)
	// Every DID-keyed email — signed-in verification codes and deletion codes
	// alike — spends this one budget.
	emailBudget := postgresRepo.NewEmailBudget(a.db, a.cfg.Signup.EmailDailyBudget)
	// An erasure queues guarded deletes of the account's role records in
	// hosted communities; the queue attempts them right after the erasure
	// commits. The community service it opens repos through is built below,
	// and is read per attempt, after the build is done.
	a.roleRecordDeleteQueue = moderation.NewRoleRecordDeleteQueue(
		postgresRepo.NewRoleRecordDeleteRepository(a.db),
		newRoleRecordDeleterFactory(func() posts.CommunityRepoFactory {
			return posts.NewCommunityRepoFactory(a.communityService, pds.PrivateHostOptions(a.allowPrivateHosts())...)
		}),
		moderation.RoleRecordDeleteQueueConfig{})
	var sessionHandles users.SessionHandleUpdater
	if a.oauthStore != nil {
		if store := a.oauthStore.UnwrapPostgresStore(); store != nil {
			sessionHandles = store
		}
	}
	a.userService = users.NewUserService(
		a.userRepo,
		a.identityResolver,
		a.cfg.PDS.URL,
		a.buildSignupTickets(),
		a.cfg.PDS.AdminPassword,
		users.WithUncachedIdentityResolver(a.uncachedIdentityResolver),
		users.WithSessionHandleUpdater(sessionHandles),
		// The backfill dials a PDS URL taken from the indexed user's record —
		// firehose-discovered users bring that value from another instance — so
		// the guard stays on in production and the hatch opens only in dev,
		// where every PDS a developer indexes against is on loopback.
		users.WithProfileBackfill(users.NewProfileBackfillClient(a.allowPrivateHosts())),
		users.WithInstanceDomain(a.cfg.Instance.Domain),
		// A banned account's profile reads as suspended to every other viewer
		// and carries the ban notice on the account's own read.
		users.WithAccountBans(a.accountBans),
		// So does an account whose PDS confirmed it takendown or suspended.
		users.WithAccountStatusRestrictions(postgresRepo.NewAccountStatusRepository(a.db)),
		// A new account's handle is purged from the OAuth client's directory,
		// whose cached not-found would otherwise fail the first sign-in.
		users.WithOAuthDirectory(a.oauthClient.ClientApp.Dir),
		users.WithErasureFollowUp(a.roleRecordDeleteQueue),
		// Users and communities share the instance's handle namespace, so
		// sign-up refuses a name a community here already holds.
		users.WithCommunityNameCheck(a.communityNameTaken),
	)

	mail, err := a.buildMailer()
	if err != nil {
		return err
	}
	a.signupEmailService = a.buildSignupEmailService(mail)

	// Signed-in verification reads the address from this instance's PDS with
	// the admin credential and mails the code itself; the code's keyed hash
	// uses CURSOR_SECRET. Without SMTP settings every request fails before
	// the budget is spent.
	a.emailVerificationService = emailverification.NewService(
		a.cfg.PDS.IsCovesPDS,
		postgresRepo.NewEmailVerificationRepository(a.db),
		emailverification.NewPDSAccountEmailReader(a.cfg.PDS.URL, a.cfg.PDS.AdminPassword,
			&http.Client{Timeout: 10 * time.Second}), // coves:allow-bare-client: the PDS URL is operator config (PDS_URL), this instance's own PDS
		emailBudget,
		mail,
		a.cfg.CursorSecret,
	)

	oauthApp := a.oauthClient.ClientApp

	// Deleting a Coves-hosted account emails a deletion code, which spends the
	// same budget, and erases the AppView copy through the user service.
	a.accountDeletionService = accountdeletion.NewService(a.cfg.PDS.IsCovesPDS, emailBudget, a.userService,
		accountdeletion.PrivateHostOptions(a.allowPrivateHosts())...)

	// The Coves profile record is written and removed as the user, through
	// the same coordinated, persisted session auth as every other user-session
	// PDS write.
	profileRecordRepo, ok := a.userRepo.(users.CovesProfileRecordRepository)
	if !ok {
		return fmt.Errorf("user repository %T cannot read Coves profile record candidates", a.userRepo)
	}
	a.covesProfileRecords = users.NewCovesProfileRecords(profileRecordRepo,
		users.NewCovesProfileRecordOAuthClientFactory(oauthApp))

	// The OAuth handler indexes users into the AppView after login, so it
	// must be built after userService.
	handlerOptions := []oauth.OAuthHandlerOption{
		oauth.WithUserIndexer(a.userService),
		oauth.WithProfileRecordEnsurer(a.ensureCovesProfileRecord),
	}
	a.oauthHandler = oauth.NewOAuthHandler(a.oauthClient, a.oauthStore,
		append(handlerOptions, a.savesAuthorizationOptions()...)...)

	// The remote-fetch SSRF guard is ON in production and off only in dev, where
	// the PDS, the PLC and every fixture origin live on loopback — exactly what
	// the guard refuses. Derived from config ONCE, here, rather than read inside
	// the fetch: an environment read at the call site would make the guarded
	// branch untestable alongside t.Parallel and hide the most consequential
	// input to a security decision from the place that makes it.
	//
	// The decision goes through blobs.PrivateHostOptions rather than an inline
	// `if` here, for the reason that helper documents: `.env.ci:140` sets
	// IS_DEV_ENV=true, so `make ci` takes the permissive branch, and an inline
	// conditional in wiring is reachable only by standing up this wiring with a
	// production config — which nothing in this tree does. As a pure function the
	// branch production actually runs becomes testable. The warning stays here,
	// because it is about this process and not about the option — and it reads the
	// SAME accessor the option is derived from, so it cannot drift into describing
	// a gate state that is not the one in force.
	if a.allowPrivateHosts() {
		slog.Warn("dev mode: the blob SSRF guard is disabled on both the remote fetch and the " +
			"PDS upload; remote image URLs and PDS URLs may resolve to private addresses")
	}
	blobService := blobs.NewBlobService(a.cfg.PDS.URL, blobs.PrivateHostOptions(a.allowPrivateHosts())...)

	// V2.0: the PDS generates and manages community DIDs and keys entirely;
	// Coves performs no cryptography of its own here.
	//
	// The same gate as the blob service above, on the xrpc calls this package
	// makes to a community's PDS: account provisioning, token refresh, and the
	// password re-auth that carries the community's cleartext password. All three
	// used to leave xrpc.Client.Client nil, which makes indigo substitute an
	// unguarded util.RobustHTTPClient(). In dev cfg.PDS.URL is a loopback address
	// the guard would otherwise refuse.
	communityPDSOptions := communities.PrivateHostOptions(a.allowPrivateHosts())
	provisioner := communities.NewPDSAccountProvisioner(
		a.cfg.Instance.Domain, a.cfg.PDS.URL,
		append(communityPDSOptions, communities.WithPDSAdminPassword(a.cfg.PDS.AdminPassword))...,
	)
	// Community authority comes from the indexed roster of a community this
	// instance hosts, suspended by an instance ban or a PDS restriction, with
	// instance admins acting for any hosted community.
	a.moderationAuthority = moderation.NewAllowlistAuthority(a.cfg.Moderation.Admins)
	communityRoles := postgresRepo.NewCommunityRoleRepository(a.db)
	a.communityRoleAuthorizer = communities.NewRoleAuthorizer(communities.RoleAuthorizerConfig{
		Hosted:        postgresRepo.NewHostedCommunityQuery(a.db),
		Removals:      postgresRepo.NewCommunityRemovalReader(a.db, a.cfg.Instance.DID),
		Roles:         communityRoles,
		AccountBans:   postgresRepo.NewAccountBanReader(a.db, a.cfg.Instance.DID).WithServerIdentity(a.hydrateServerIdentity),
		AccountStatus: postgresRepo.NewAccountStatusRepository(a.db),
		Admins:        a.moderationAuthority,
		Now:           time.Now,
	})
	a.communityStateService = moderation.NewCommunityStateService(
		postgresRepo.NewCommunityBanRepository(a.db, a.moderationOutcomeGates), a.communityRoleAuthorizer,
		postgresRepo.NewCommunitySubjectStateReader(a.db))
	// CreateCommunity writes the community's hosting record into the server
	// account's repo. Without SERVER_HANDLE / SERVER_REPO_PASSWORD no login is
	// passed, and every create fails retryably with 503 PDSUnavailable.
	if a.cfg.PDS.HasServerCredentials() {
		serverLogin := passwordRecordLogin(pds.PrivateHostOptions(a.allowPrivateHosts())...)
		pdsCfg := a.cfg.PDS
		communityPDSOptions = append(communityPDSOptions, communities.WithServerRecordLogin(
			func(ctx context.Context) (communities.HostingRecordClient, error) {
				return serverLogin(ctx, pdsCfg.URL, pdsCfg.ServerHandle, pdsCfg.ServerRepoPassword)
			}))
	} else {
		slog.Error("SERVER_HANDLE / SERVER_REPO_PASSWORD not set; community creates fail until they are set",
			"pds_url", a.cfg.PDS.URL)
	}
	a.communityService = communities.NewCommunityService(
		a.communityRepo,
		a.cfg.PDS.URL,
		a.cfg.Instance.DID,
		a.cfg.Instance.Domain,
		provisioner,
		a.oauthClient,
		blobService, a.mediaPipeline,
		append(communityPDSOptions,
			communities.WithRoleAuthorization(communityRoles, a.communityRoleAuthorizer),
			communities.WithCreationLimits(a.cfg.Instance.CommunityCreationLimits),
			communities.WithCreationLimitExemption(a.moderationAuthority))...,
	)
	communityActions := postgresRepo.NewCommunityActionRepository(a.db, a.communityActionDB, a.moderationOutcomeGates)
	a.communityActionService = moderation.NewCommunityActionService(a.communityActionConfig(communityActions))
	a.communityInvitations = newCommunityInvitationActions(a.communityRoleAuthorizer, communityActions,
		postgresRepo.NewCommunityInvitationRepository(a.db), a.userService, a.communityActionService,
		a.cfg.Moderation.IdempotencyRetention)

	a.aggregatorService = aggregators.NewAggregatorService(a.aggregatorRepo, a.communityService)
	a.apiKeyService = aggregators.NewAPIKeyService(a.aggregatorRepo, a.oauthClient.ClientApp)

	a.buildDualAuth()
	a.instanceAdminAuth = buildInstanceAdminMiddleware(a.moderationAuthority, a.oauthClient, a.oauthStore, a.serviceAuthValidator)
	slog.Info("instance moderation admins configured", "admin_count", len(a.cfg.Moderation.Admins))

	// The SSRF hatch is open only in dev, where the links a developer pastes and
	// the fixtures the test suite serves both live on the developer's own
	// machine. In production this fetch dials whatever address a link pasted into
	// a post resolves to — and unlike every other guarded fetch in this tree, it
	// hands the response's CONTENT back, so an internal endpoint's page title
	// would land in the unfurl cache and then in the post itself.
	unfurlOptions := append([]unfurl.ServiceOption{
		unfurl.WithTimeout(unfurlTimeout),
		unfurl.WithUserAgent(unfurlUserAgent),
		unfurl.WithCacheTTL(unfurlCacheTTL),
	}, unfurl.PrivateHostOptions(a.allowPrivateHosts())...)
	unfurlService := unfurl.NewService(unfurl.NewRepository(a.db), unfurlOptions...)

	// Quoted Bluesky posts reference real handles on the production atProto
	// network, which the dev/test PLC cannot resolve. This resolver is
	// therefore always pointed at plc.directory, in every environment.
	//
	// NO SSRF HATCH, IN DEV EITHER — deliberately, and unlike a.identityResolver
	// above. It is aimed at the public directory, so it has no reason to dial a
	// private address; and dev is precisely the environment where the loopback
	// it would otherwise be allowed to dial is a real PLC, a real Postgres and
	// a real PDS. DefaultConfig() with no options is the guarded construction,
	// which is why this line looks like it is doing nothing.
	//
	// (An earlier comment justified this resolver as "safe to use in dev
	// because identity.Resolver only ever issues HTTP GETs". That reasoning is
	// backwards: only-GETs IS the SSRF primitive. The image-proxy port scanner
	// closed in ff901a5 was GET-only.)
	productionPLCConfig := identity.DefaultConfig()
	productionPLCConfig.PLCURL = "https://plc.directory"
	productionPLCConfig.NegativeCacheTTL = a.cfg.Identity.NegativeCacheTTL
	productionPLCResolver := identity.NewResolver(a.db, productionPLCConfig)

	a.blueskyService = blueskypost.NewService(
		blueskypost.NewRepository(a.db),
		productionPLCResolver,
		blueskypost.WithTimeout(blueskyFetchTimeout),
		blueskypost.WithCacheTTL(blueskyCacheTTL),
	)

	// userBlockRepo backs viewer block enforcement on GetPosts, keeping
	// permalink and cold-load reads consistent with feed/timeline filtering.
	// The admission policy is what makes the ban lookup and the per-author
	// submission quota live (docs/POSTS.md §4.1, §8). A post service
	// built without it enforces only what CreatePost enforced before those
	// existed, so this is not an optional enrichment — it is the enforcement.
	// The limits come from config, which refuses to start the process with a
	// non-positive one rather than letting an omission read as "unlimited".
	//
	// The engine is built FIRST because the write path now holds it: §4.2 step
	// 4 has CreatePost settle a local community's admission before it answers,
	// so the author gets the community's decision with their post rather than
	// waiting for their own write to come back around the firehose.
	acceptanceEngine := a.buildAcceptanceEngine()

	// The final postv2 and comment records are checked against their lexicons
	// before they are written, from the schemas compiled into the binary (a
	// deployed server has no lexicon directory beside it). Failing to load them
	// fails startup.
	lexiconValidator, err := validation.NewEmbeddedLexiconValidator(false)
	if err != nil {
		return fmt.Errorf("building the lexicon validator: %w", err)
	}

	a.authorRepoFactory = posts.NewAuthorRepoFactory(a.oauthClient.ClientApp, aggregators.DefaultSessionID)
	a.postService = posts.NewPostService(
		a.postRepo, a.communityService, a.aggregatorService, blobService,
		unfurlService, a.blueskyService, a.cfg.PDS.URL,
		posts.WithBlockChecker(a.userBlockRepo),
		// The SSRF dev gate for the clients this service builds against a
		// COMMUNITY's repo, whose PDS URL is a database column. deleteCommunityPost
		// is the path that needs it here; the withdrawer's factory carries its own,
		// set in buildAcceptanceEngine.
		posts.WithPDSClientOptions(pds.PrivateHostOptions(a.allowPrivateHosts())...),
		// The AUTHOR's own credentials: a browser session when there is one,
		// and an aggregator's stored tokens when there is not (§4.2 step 3).
		posts.WithAuthorRepoFactory(a.authorRepoFactory),
		// Unfurled thumbnails are sanitized before they reach the author's repo.
		posts.WithMediaPipeline(a.mediaPipeline),
		posts.WithLexiconValidator(lexiconValidator),
		posts.WithSyncAcceptance(a.admissionRepo, acceptanceEngine),
		// The SAME writer the engine accepts through, so both ends of an
		// acceptance's life — the write the fast path makes and the withdrawal
		// the author's delete makes (§5.3) — go through one configured writer
		// (same repo factory and clock func). The writer is stateless per call,
		// so this is shared configuration, not shared runtime budget.
		// buildAcceptanceEngine above is what populated it.
		posts.WithAcceptanceWithdrawal(a.communityWriter),
		posts.WithAdmissionPolicy(posts.AdmissionPolicy{
			Ledger:      postgresRepo.NewSubmissionLedger(a.db),
			Bans:        postgresRepo.NewCommunityBanRepository(a.db, a.moderationOutcomeGates),
			AccountBans: postgresRepo.NewAccountBanReader(a.db, a.cfg.Instance.DID).WithServerIdentity(a.hydrateServerIdentity),
			Limits: posts.SubmissionLimits{
				MaxPerAuthorPerCommunity: a.cfg.Submissions.MaxPerAuthorPerCommunity,
				Window:                   a.cfg.Submissions.Window,
				DedupeWindow:             a.cfg.Submissions.DedupeWindow,
			},
			Now: time.Now,
		}),
	)

	// getStatus is how an author on another server learns what happened to
	// their post. It is the ONLY way a rejection is reachable — a submission
	// refused before it was ever accepted writes no community record, so there
	// is nothing on the firehose to read.
	a.postStatusService = posts.NewStatusService(a.admissionRepo)

	// Subject existence is deliberately not validated: the vote is written to
	// the user's own PDS regardless, and the Jetstream consumer only updates
	// counts for subjects that still exist. Checking here would trade a
	// harmless orphan vote for a race against eventual consistency.
	a.voteService = votes.NewService(a.voteRepo, a.oauthClient, a.oauthStore, nil,
		votes.WithCommunityBans(postgresRepo.NewCommunityBanRepository(a.db, a.moderationOutcomeGates)),
		votes.WithCommunityRemovals(postgresRepo.NewCommunityRemovalReader(a.db, a.cfg.Instance.DID)),
		votes.WithAccountBans(postgresRepo.NewAccountBanReader(a.db, a.cfg.Instance.DID).WithServerIdentity(a.hydrateServerIdentity)))

	a.notificationService = notifications.NewService(a.notificationRepo.(notifications.ReadRepository))
	a.notificationListService = notifications.NewListService(a.notificationRepo.(notifications.ReadRepository), a.userRepo, a.postRepo, a.commentRepo)
	a.preferencesService = notifications.NewPreferencesService(a.notificationRepo.(notifications.PreferencesRepository))
	a.userBlockService = userblocks.NewService(a.userBlockRepo, nil, a.oauthClient, a.oauthStore, nil)
	adminReportOptions, err := adminReportAlertOptions(a.cfg.OAuth.PublicURL)
	if err != nil {
		return err
	}
	adminReportRepo := a.buildAdminReportRepository()
	appealSubjectReader, ok := adminReportRepo.(adminreports.AppealSubjectReader)
	if !ok {
		return fmt.Errorf("admin report repository %T does not read appeal subjects", adminReportRepo)
	}
	reportableSubjectReader, ok := adminReportRepo.(adminreports.ReportableSubjectReader)
	if !ok {
		return fmt.Errorf("admin report repository %T does not read reportable subjects", adminReportRepo)
	}
	communityAppealRepo, ok := adminReportRepo.(adminreports.CommunityAppealRepository)
	if !ok {
		return fmt.Errorf("admin report repository %T does not store community appeals", adminReportRepo)
	}
	communityAppealDenialRepo, ok := adminReportRepo.(adminreports.CommunityAppealDenialRepository)
	if !ok {
		return fmt.Errorf("admin report repository %T does not deny community appeals", adminReportRepo)
	}
	a.adminReportService = adminreports.NewService(
		adminReportRepo,
		append(adminReportOptions,
			adminreports.WithAppealSubjectReader(appealSubjectReader),
			adminreports.WithReportableSubjectReader(reportableSubjectReader),
			adminreports.WithCommunityAppealRepository(communityAppealRepo),
		)...,
	)
	a.communityAppealDenials = adminreports.NewCommunityAppealDenialService(
		communityAppealDenialRepo, a.communityRoleAuthorizer,
	)
	appealQueueRepo, ok := adminReportRepo.(adminreports.AppealQueueRepository)
	if !ok {
		return fmt.Errorf("admin report repository %T does not serve the appeal queue", adminReportRepo)
	}
	a.appealQueue = adminreports.NewAppealQueueService(appealQueueRepo)
	a.communityReportQueue = adminreports.NewCommunityQueueService(
		postgresRepo.NewCommunityReportQueueRepository(a.db), a.communityRoleAuthorizer,
	)
	if err := a.buildCommunitySignals(); err != nil {
		return err
	}
	a.communitySuggestionService = communitysuggestions.NewService(
		postgresRepo.NewCommunitySuggestionRepository(a.db),
	)

	accountRestriction := postgresRepo.WithAccountRestrictionAuthority(a.cfg.Instance.DID)
	a.feedService = communityFeeds.NewCommunityFeedService(
		postgresRepo.NewCommunityFeedRepository(a.db, a.cfg.CursorSecret, accountRestriction), a.communityService,
	)
	discoverRepository := postgresRepo.NewDiscoverRepository(a.db, a.cfg.CursorSecret, accountRestriction)
	a.discoverHotStateCleaner = discoverRepository

	// getFeed: built-in generators addressed by SERVER_DID, ranking with the
	// same cursor secret and account restriction as searchPosts above.
	feedRegistry := feedgen.NewRegistry(a.cfg.Instance.DID,
		productionBuiltins(a.db, accountRestriction, discoverRepository)...)
	a.feedGeneratorService = feedgen.NewService(feedRegistry,
		postgresRepo.NewPostHydrator(a.db, accountRestriction),
		postgresRepo.NewCursorSigner(a.cfg.CursorSecret))
	syncBuiltinFeedRecords(ctx, a.cfg.PDS,
		passwordRecordLogin(pds.PrivateHostOptions(a.allowPrivateHosts())...),
		feedRegistry, time.Now())
	a.feedRegistry = feedRegistry

	// The hosting-record sweep reads the database, so it is only built here;
	// run starts it as a background job after buildApplication.
	hostedCommunities := postgresRepo.NewHostedCommunityQuery(a.db)
	hostingRecordLogin := passwordRecordLogin(pds.PrivateHostOptions(a.allowPrivateHosts())...)
	a.communityHostingRecordSync = func(syncCtx context.Context) {
		syncCommunityHostingRecords(syncCtx, a.cfg.PDS, hostingRecordLogin, hostedCommunities, time.Now())
	}

	// getComments resolves its comment generator (feed or sort) from the same
	// registry, so it is built after it.
	a.commentService = comments.NewCommentService(
		a.commentRepo, a.userRepo, a.postRepo, a.communityRepo,
		a.oauthClient, a.oauthStore, nil,
		comments.WithCommunityBans(postgresRepo.NewCommunityBanRepository(a.db, a.moderationOutcomeGates)),
		comments.WithCommunityRemovals(postgresRepo.NewCommunityRemovalReader(a.db, a.cfg.Instance.DID)),
		comments.WithAccountBans(postgresRepo.NewAccountBanReader(a.db, a.cfg.Instance.DID).WithServerIdentity(a.hydrateServerIdentity)),
		comments.WithInstanceDID(a.cfg.Instance.DID),
		comments.WithLexiconValidator(lexiconValidator),
		comments.WithFeedRegistry(feedRegistry),
		comments.WithBlockChecker(a.userBlockRepo),
		// searchComments ranks with the same cursor secret and account
		// restriction as searchPosts, and resolves its community filter as
		// searchPosts does.
		comments.WithCommentSearch(
			postgresRepo.NewCommentSearchRepository(a.db, a.cfg.CursorSecret, accountRestriction),
			a.communityService),
	)

	slog.Info("domain services initialized")
	return nil
}

// productionBuiltins is the built-in generator set the production getFeed and
// getComments serve and declare records for.
func productionBuiltins(db *sql.DB, accountRestriction postgresRepo.AccountRestrictionOption, discoverHot feedgen.HydratedPostGenerator) []feedgen.Builtin {
	return []feedgen.Builtin{
		feedgen.HotBuiltin(postgresRepo.NewHotGenerator(db, accountRestriction)),
		feedgen.NewBuiltin(postgresRepo.NewNewGenerator(db, accountRestriction)),
		feedgen.TopBuiltin(postgresRepo.NewTopGenerator(db, accountRestriction)),
		feedgen.DiscoverHotBuiltin(discoverHot),
		feedgen.CommentsHotBuiltin(postgresRepo.NewCommentsHotGenerator(db)),
		feedgen.CommentsTopBuiltin(postgresRepo.NewCommentsTopGenerator(db)),
		feedgen.CommentsNewBuiltin(postgresRepo.NewCommentsNewGenerator(db)),
	}
}

// buildAcceptanceEngine wires the §5.6 acceptance engine and the driver that
// feeds it.
//
// EVERYTHING HERE IS ABOUT WRITING INTO A COMMUNITY'S OWN REPO, which only that
// community's host can do — so on an instance that hosts nothing, all of it is
// a no-op that costs one query a minute: the repo factory refuses with
// ErrCommunityNotHosted and the backlog query returns nothing. Both are keyed on
// STORED CREDENTIALS rather than on communities.hosted_by_did, which is copied
// out of a community's own profile record and can therefore be claimed by any
// repo on the network.
// buildDeciderDeps assembles everything the production admission decider reads.
//
// Extracted from buildAcceptanceEngine so the wiring itself is testable: the §8
// firehose quota is only enforced when DeciderDeps.Admissions is wired
// (decider.go applyQuota short-circuits on a nil counter), and a struct literal
// that silently omits the field disables the abuse control in production with no
// error anywhere. wiring_quota_test.go asserts the field is set.
func (a *application) buildDeciderDeps() posts.DeciderDeps {
	return posts.DeciderDeps{
		Posts:       a.postRepo,
		Communities: a.communityService,
		Authorizer:  a.aggregatorService,
		// The §8 firehose quota counter. Without it decider.go's applyQuota
		// short-circuits and admits UNLIMITED posts — the same admissions repo the
		// ingestion consumer writes and the engine settles, so the rows counted as
		// admitted are the rows the quota meters.
		Admissions:  a.admissionRepo,
		Aggregators: a.aggregatorService,
		Policy: posts.AdmissionPolicy{
			Ledger:      postgresRepo.NewSubmissionLedger(a.db),
			Bans:        postgresRepo.NewCommunityBanRepository(a.db, a.moderationOutcomeGates),
			AccountBans: postgresRepo.NewAccountBanReader(a.db, a.cfg.Instance.DID).WithServerIdentity(a.hydrateServerIdentity),
			Limits: posts.SubmissionLimits{
				MaxPerAuthorPerCommunity: a.cfg.Submissions.MaxPerAuthorPerCommunity,
				Window:                   a.cfg.Submissions.Window,
				DedupeWindow:             a.cfg.Submissions.DedupeWindow,
			},
			Now: time.Now,
		},
		// Resolved ONCE, here, rather than read per decision — and through the
		// same helper the write path uses, so the two cannot drift into
		// disagreeing about who is privileged.
		TrustedAggregatorDIDs: posts.TrustedAggregatorDIDs(),
	}
}

func (a *application) buildAcceptanceEngine() *posts.AcceptanceEngine {
	repoFactory := posts.NewCommunityRepoFactory(a.communityService,
		pds.PrivateHostOptions(a.allowPrivateHosts())...)
	a.communityWriter = posts.NewCommunityRecordWriter(repoFactory, time.Now)
	a.instanceRemovalWriter = posts.NewInstanceRemovalWriter(repoFactory, time.Now)

	decider := posts.NewAdmissionEngineDecider(a.buildDeciderDeps())

	engine := posts.NewAcceptanceEngine(
		a.admissionRepo, decider, a.communityWriter,
		posts.NewCommunityCredentialRefresher(a.communityService),
	)

	// Zero DISABLES the driver, and leaving the field nil is what makes
	// /health/consumers omit the queue block entirely. An all-zero queue and an
	// absent one mean different things: the first reads as a driver that is
	// running and settling nothing, which is the exact failure an operator
	// watches for.
	if a.cfg.Submissions.AcceptanceQueueInterval <= 0 {
		slog.Warn("acceptance queue driver disabled (ACCEPTANCE_QUEUE_INTERVAL=0); " +
			"posts left undecided by the fast path and the firehose will not be revisited")
		return engine
	}

	a.acceptanceQueue = posts.NewQueueDriver(a.admissionRepo, engine, time.Now,
		posts.WithQueueBatchSize(a.cfg.Submissions.AcceptanceQueueBatchSize))

	// RETURNED, NOT ONLY STORED IN THE DRIVER. The write path's fast path and
	// the queue driver settle the same subjects through the same engine on
	// purpose: the deterministic rkeys and swap guards make concurrent passes
	// converge, and a second engine instance would just be a second set of the
	// same collaborators.
	return engine
}

// adminReportAlertOptions builds the operator-alert wiring for admin reports.
//
// Alerting is opt-in (TELEGRAM_ALERTS_ENABLED): most operators running their
// own Coves instance will not want it, and a deployment must not need a
// Telegram account to boot. When it is switched on, however, a misconfiguration
// fails startup rather than degrading to "no alerts" — a silent alerter is
// indistinguishable from a quiet week, which is the fault this exists to fix.
func adminReportAlertOptions(webBaseURL string) ([]adminreports.ServiceOption, error) {
	cfg, err := telegram.ConfigFromEnv()
	if err != nil {
		return nil, fmt.Errorf("telegram alerts: %w", err)
	}

	if !cfg.Enabled {
		if cfg.CredentialsPresentWhileDisabled {
			// Almost certainly a half-finished setup rather than a deliberate
			// opt-out. Not fatal — disabling a noisy channel in a hurry is
			// legitimate — but it must not pass as quietly as a real opt-out.
			slog.Warn("Telegram credentials are configured but TELEGRAM_ALERTS_ENABLED is not true; "+
				"reports will be stored and NOBODY will be notified",
				"fix", "set TELEGRAM_ALERTS_ENABLED=true")
		} else {
			slog.Info("admin report alerts disabled; reports are stored but nobody is notified",
				"enable_with", "TELEGRAM_ALERTS_ENABLED=true")
		}
		return nil, nil
	}

	reasons, err := adminreports.ParseAlertReasons(cfg.AlertReasons)
	if err != nil {
		return nil, fmt.Errorf("TELEGRAM_ALERT_REASONS: %w", err)
	}

	client, err := telegram.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("telegram alerts: %w", err)
	}

	// Log which reasons alert, never the token or chat ID.
	alerting := "all reasons"
	if len(reasons) > 0 {
		names := make([]string, 0, len(reasons))
		for _, reason := range reasons {
			names = append(names, string(reason))
		}
		alerting = strings.Join(names, ",")
	}
	slog.Info("admin report alerts enabled", "channel", "telegram", "reasons", alerting)

	return []adminreports.ServiceOption{
		adminreports.WithNotifier(adminreports.NewMessageNotifier(client, reasons, webBaseURL)),
	}, nil
}

// serviceJWTIdentityDirectory builds the identity directory that service-JWT
// validation resolves an inbound `iss` DID through.
//
// # THE MOST CREDENTIAL-FREE FETCH IN THE PROCESS
//
// indigo's ServiceAuthValidator resolves a JWT's `iss` DID in order to find the
// key that would verify its signature — so the resolution happens BEFORE the
// credential is trusted, and it has to: there is nothing to verify against
// until the DID document is in hand. An attacker sends a syntactically valid
// JWT claiming any `iss` they like and the AppView fetches whatever that DID
// document points at. No token needs to be valid and no account needs to exist.
//
// # WHY A FUNCTION AND NOT AN `if` IN buildDualAuth
//
// buildDualAuth is a method on *application, so reaching it means standing up
// wiring with a config, a database and an OAuth client, which nothing in this
// tree does. `.env.ci:140` sets IS_DEV_ENV=true, so `make ci` would take the
// permissive branch even if it could. Extracted, the decision is testable in T0
// without any of that — and the gate must stay an ARGUMENT rather than an
// ambient read of the environment, because this same process builds
// productionPLCResolver, which has to stay guarded in dev. Do not inline it
// back.
//
// # DID_WEB_HOSTS
//
// didWebHosts (nil outside dev and CI) maps a did:web host to a local
// host:port, so a mapped `iss` resolves against the local host serving its DID
// document. The directory comes from identity.NewIndigoDirectory, the
// constructor label clients share.
//
// # TIMEOUT
//
// BaseDirectory.HTTPClient is a VALUE, not a pointer: NewIndigoDirectory
// copies its client into the directory it returns, so the timeout is set here
// on the directory's own HTTPClient, after that copy. Setting it on any other
// client would not reach the requests the directory makes.
//
// The copy shares rather than duplicates the transport: http.Client holds a
// Transport interface, two funcs and a Duration, and no lock, so the copied
// value points at the same transport (the SSRF-safe transport, or the
// DID_WEB_HOSTS rewrite wrapping it) and the guard and connection pool behind
// it stay one instance.
//
// identityHTTPTimeout and the shared constructor's own timeout are both 10s.
// It is set explicitly anyway because it bounds a fetch an unauthenticated
// caller can trigger, which makes it a denial-of-service bound and not just a
// latency one, and must not drift if the shared default changes.
func serviceJWTIdentityDirectory(plcURL string, allowPrivateHosts bool, didWebHosts map[string]string) *indigoidentity.BaseDirectory {
	directory := identity.NewIndigoDirectory(plcURL, allowPrivateHosts, didWebHosts)
	directory.HTTPClient.Timeout = identityHTTPTimeout
	return directory
}

// buildDualAuth wires the middleware that accepts all three credential types:
// sealed OAuth session tokens (users), PDS-signed service JWTs (aggregators),
// and API keys (aggregator bots).
func (a *application) buildDualAuth() {
	identityDir := serviceJWTIdentityDirectory(a.cfg.Identity.PLCURL, a.allowPrivateHosts(),
		a.cfg.Identity.DIDWebHosts)
	serviceValidator := &indigoauth.ServiceAuthValidator{
		// The instance DID is the audience aggregator JWTs must be issued for.
		Audience:        a.cfg.Instance.DID,
		Dir:             identityDir,
		TimestampLeeway: 30 * time.Second,
	}
	a.serviceAuthValidator = serviceValidator
	a.labelerServiceAuthValidator = &indigoauth.ServiceAuthValidator{
		Audience:        a.cfg.Instance.DID + "#atproto_labeler",
		Dir:             identityDir,
		TimestampLeeway: serviceValidator.TimestampLeeway,
	}

	a.dualAuth = middleware.NewDualAuthMiddleware(
		a.oauthClient,    // SessionUnsealer for OAuth
		a.oauthStore,     // ClientAuthStore for OAuth sessions
		serviceValidator, // service JWT validation
		a.aggregatorRepo, // AggregatorChecker
	).WithAPIKeyValidator(middleware.NewAPIKeyValidatorAdapter(a.apiKeyService))

	slog.Info("dual auth middleware initialized (OAuth + service JWT + API keys)",
		"service_jwt_audience", a.cfg.Instance.DID)
}

// buildImageProxy sets up the resizing image proxy and publishes the settings
// every view builder uses to render media URLs.
//
// The URL config is published on every success path — including when the proxy
// is disabled — because the view builders need to know whether to emit proxy
// URLs or direct blob URLs. In production, config.Validate has already refused
// the disabled path unless the operator opted into it explicitly.
func (a *application) buildImageProxy() (moderation.MediaPurger, error) {
	cfg := a.cfg.Media.ImageProxy

	// Published on every path, including the disabled one. Set explicitly at
	// each exit rather than via defer — defer is for cleanup, and using it for
	// control flow hides that this is the function's main effect when the proxy
	// is off.
	publishURLConfig := func() {
		blobs.SetImageURLConfig(blobs.ImageURLConfig{
			ProxyEnabled:          cfg.Enabled,
			ProxyBaseURL:          cfg.BaseURL,
			CDNURL:                cfg.CDNURL,
			AllowPrivateBlobHosts: a.allowPrivateHosts(),
		})
	}

	if !cfg.Enabled {
		publishURLConfig()
		// Warn, not Info. With the proxy off, every image URL this server hands
		// a client addresses a PDS blob endpoint directly — media served around
		// whatever CDN is scanning it, and blocked by the shipped CSP. Nothing
		// downstream logs that: URL generation succeeds, the embeds projection
		// succeeds, and the responses look entirely normal. This line is the
		// only signal that a whole deployment is in that state, so it needs to
		// be findable in the logs rather than buried at Info alongside routine
		// startup chatter. Production additionally refuses to boot here unless
		// the operator set ALLOW_UNPROXIED_MEDIA (see config.mediaProblems).
		slog.Warn("[IMAGE-PROXY] disabled: image URLs will address PDS blob endpoints directly",
			"consequence", "media bypasses any scanning CDN and is blocked by the default Content-Security-Policy",
		)
		return nil, nil
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("image proxy configuration: %w", err)
	}

	cache, err := imageproxy.NewDiskCache(cfg.CachePath, cfg.CacheMaxGB, cfg.CacheTTLDays)
	if err != nil {
		return nil, fmt.Errorf("creating image proxy cache: %w", err)
	}
	a.stopImageProxyCleanup = cache.StartCleanupJob(cfg.CleanupInterval)

	processor, err := imageproxy.NewProcessor(cfg.MaxSourceMegapixels)
	if err != nil {
		return nil, fmt.Errorf("creating image proxy processor: %w", err)
	}

	service, handler, stopBlockedMediaPurge, err := buildImageProxyService(cfg, a.cfg.Media.CDNPurge, a.cdnPurgeQueue, a.imageProxyServiceDependencies(cfg, cache, processor))
	if err != nil {
		return nil, fmt.Errorf("creating image proxy service: %w", err)
	}
	// The startup sweep finishes any moderation purge a restart interrupted;
	// later sweeps retry purges the disk refused.
	stopCacheCleanup := a.stopImageProxyCleanup
	a.stopImageProxyCleanup = func() {
		stopCacheCleanup()
		stopBlockedMediaPurge()
	}

	a.imageProxyHandler = handler
	a.imageProxyService = service
	publishURLConfig()

	slog.Info("image proxy enabled",
		"base_url", cfg.BaseURL,
		"cdn_url", cfg.CDNURL,
		"cache_path", cfg.CachePath,
		"cache_max_gb", cfg.CacheMaxGB,
		"cache_ttl_days", cfg.CacheTTLDays,
		"cleanup_interval", cfg.CleanupInterval,
		"fetch_timeout", cfg.FetchTimeout,
		"max_source_size_mb", cfg.MaxSourceSizeMB,
		"max_source_megapixels", cfg.MaxSourceMegapixels,
		"max_concurrent_processes", cfg.MaxConcurrentProcesses,
		"process_queue_wait", cfg.ProcessQueueWait,
		"max_in_flight_requests", cfg.MaxInFlightRequests,
	)
	return service, nil
}

// imageProxyServiceDependencies assembles the service dependencies without I/O.
func (a *application) imageProxyServiceDependencies(cfg imageproxy.Config, cache imageproxy.Cache, processor imageproxy.Processor) imageProxyDependencies {
	moderationRepository := postgresRepo.NewModerationRepository(a.db, a.moderationOutcomeGates)
	return imageProxyDependencies{
		cache:     cache,
		processor: processor,
		// The SSRF hatch is open only in dev, where the PDS runs on the
		// developer's own machine. In production this fetch dials whatever
		// address a DID document's serviceEndpoint names, over a public route
		// that carries no credential.
		fetcher: imageproxy.NewPDSFetcher(cfg.FetchTimeout, cfg.MaxSourceSizeMB,
			imageproxy.PrivateHostOptions(a.allowPrivateHosts())...),
		blocks:     moderationRepository,
		lister:     moderationRepository,
		resolver:   a.identityResolver,
		blobOwners: a.blobReferenceRepo,
		references: a.blobReferenceRepo,
	}
}

func (a *application) buildJetstreamInfrastructure() {
	// Cursors let each consumer resume from its last processed event after a
	// restart instead of silently losing the gap; the dead letter queue
	// captures events that fail every in-line retry so the redriver can
	// replay them once the cause is fixed.
	a.jetstreamState = jetstream.NewPostgresStateStore(a.db)
	a.revGate = jetstream.NewRevGate(a.db)

	// #account takendown/suspended events are confirmed with the account's
	// current PDS (uncached resolution) before the stored restriction changes.
	// The PDS is named by an attacker-writable DID document, so the SSRF guard
	// stays on outside dev; the decision goes through
	// PrivateRepoStatusConfirmerOptions for the reason documented at the post
	// fetcher in buildPostConsumer.
	a.accountStatusStore = postgresRepo.NewAccountStatusRepository(a.db)
	a.accountStatusConfirmer = jetstream.NewPDSRepoStatusConfirmer(a.uncachedIdentityResolver,
		jetstream.PrivateRepoStatusConfirmerOptions(a.allowPrivateHosts())...)
}

// bridgedVotePollerConfigured reports whether either poller setting is set:
// the trusted bridge list or the hosted community vote bridge host.
func (a *application) bridgedVotePollerConfigured() bool {
	return len(a.cfg.Instance.TrustedBridgePDSHosts) > 0 || a.cfg.Instance.HostedCommunityVoteBridgeHost != ""
}

// buildBridgedVotePoller constructs the poller when either poller setting is
// set. The trust list and the hosted host are the poller's only sources of
// network destinations, so an unconfigured deployment must never turn
// community metadata in the database into outbound traffic. The hosted host
// is passed to the poller only: it never joins BridgeTrust or the
// notification BridgeHostChecker, so it gains no bridge-community trust. A bridge is third-party infrastructure, not the
// operator's own PDS, so it dials through the SSRF-guarded client like every
// other outbound fetch; the private-host hatch follows allowPrivateHosts.
func (a *application) buildBridgedVotePoller() error {
	if !a.bridgedVotePollerConfigured() {
		return nil
	}
	hosts := a.cfg.Instance.TrustedBridgePDSHosts

	client := bridgedvotes.NewClient(
		oauth.NewSSRFSafeHTTPClient(oauth.PrivateAddressOptions(a.allowPrivateHosts())...),
	)
	poller, err := bridgedvotes.NewPoller(
		postgresRepo.NewBridgedVotesRepository(a.db,
			postgresRepo.WithBridgedVoteAuthorHosts(hosts),
			postgresRepo.WithBridgedVoteNotifications(a.notificationRepo, a.bridgeTrust),
			postgresRepo.WithBridgedVoteInstanceAuthority(a.cfg.Instance.DID)), client, hosts, bridgedvotes.Options{
			Lookback:                      a.cfg.Instance.BridgedVotePollLookback,
			SweepCap:                      a.cfg.Instance.BridgedVotePollSweepCap,
			HostedCommunityVoteBridgeHost: a.cfg.Instance.HostedCommunityVoteBridgeHost,
		},
	)
	if err != nil {
		// NewPoller's message already names the stage and the offending host.
		return err
	}
	a.bridgedVotePoller = poller
	slog.Info("bridged vote poller configured",
		"trusted_bridge_hosts", len(hosts),
		"hosted_community_vote_bridge_host", a.cfg.Instance.HostedCommunityVoteBridgeHost,
		"interval", a.cfg.Instance.BridgedVotePollInterval,
	)
	return nil
}

// ensureCovesProfileRecord is the sign-in hook: it writes the user's Coves
// profile record if they are eligible. EnsureAtSignIn logs its own failures.
func (a *application) ensureCovesProfileRecord(ctx context.Context, did, sessionID string) {
	a.covesProfileRecords.EnsureAtSignIn(ctx, did, sessionID)
}

// removeBareCovesProfileRecord is the account-deletion hook: it removes the
// user's Coves profile record if it holds nothing but $type and createdAt.
// RemoveIfBare logs its own failures.
func (a *application) removeBareCovesProfileRecord(ctx context.Context, did, sessionID string) {
	a.covesProfileRecords.RemoveIfBare(ctx, did, sessionID)
}

// communityNameTaken reports whether a community on this instance holds name,
// for the sign-up checks that keep a user off a community's name.
func (a *application) communityNameTaken(ctx context.Context, name string) (bool, error) {
	return communities.LocalNameTaken(ctx, a.communityRepo, name, a.cfg.Instance.Domain)
}
