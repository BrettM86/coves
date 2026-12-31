package config

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"Coves/internal/core/blobs"
	"Coves/internal/core/bridgedvotes"
	"Coves/internal/core/communities"
	"Coves/internal/core/imageproxy"
	"Coves/internal/core/media"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// devCursorSecret is the placeholder HMAC key used for pagination cursors when
// CURSOR_SECRET is unset. It is only ever accepted in dev: in production a
// known cursor secret lets anyone forge a signed cursor, so Validate rejects it.
const devCursorSecret = "dev-cursor-secret-change-in-production"

const (
	// sealSecretBytes is the decoded length oauth.NewOAuthClient requires of
	// OAUTH_SEAL_SECRET.
	sealSecretBytes = 32
	// encryptionKeyBytes is the decoded length AES-256 requires of
	// ENCRYPTION_KEY.
	encryptionKeyBytes = 32

	// minSecretLength is the shortest value accepted for a production secret
	// that is used directly as key material rather than decoded.
	minSecretLength = 16

	// defaultRedriveInterval is how long a dead-lettered event waits for its
	// next replay. Five minutes is slow enough that a backlog of events failing
	// for the same reason does not hammer the dependency that is already unwell,
	// and fast enough that MaxRedriveAttempts passes still fit inside an outage
	// a person would call brief.
	defaultRedriveInterval = 5 * time.Minute
)

// placeholderPrefix marks the documented "fill this in" values in
// .env.prod.example. They are published in the repository, so a production
// deployment still carrying one has no secret at all.
const placeholderPrefix = "CHANGE_ME"

// isPlaceholder reports whether value is one of the documented placeholders.
func isPlaceholder(value string) bool {
	return strings.HasPrefix(value, placeholderPrefix)
}

// committedSecretDigests holds hex SHA-256 digests of the base64-decoded
// ENCRYPTION_KEY and OAUTH_SEAL_SECRET values committed in .env.dev, .env.ci
// and .env.dev.example. Digesting the decoded bytes catches every spelling
// base64.StdEncoding accepts for the same key (embedded newlines, non-zero
// unused trailing bits). Those values are public, so production must refuse them.
// Digests rather than the values keep the secrets out of the binary's source.
// Update this list whenever those files' values change;
// TestLoad_ProductionRejectsCommittedSecrets fails until it is.
var committedSecretDigests = map[string]bool{
	"05b0a07d4ae3720faaa01284642f6ddb9cd7c15394770e66af63af43ac8ad5e2": true, // ENCRYPTION_KEY
	"05483bca0ffd6b0b5cf2c65d55335f9a7653c0062463353af198bc4b9fbd4961": true, // OAUTH_SEAL_SECRET
}

// isCommittedSecret reports whether decoded is the decoded form of a secret
// committed in the repository's env files.
func isCommittedSecret(decoded []byte) bool {
	digest := sha256.Sum256(decoded)
	return committedSecretDigests[hex.EncodeToString(digest[:])]
}

// turnstileTestSecrets are Cloudflare's published Turnstile test secret keys
// (always passes, always fails, token already spent). In production one makes
// the sign-up captcha meaningless.
var turnstileTestSecrets = map[string]bool{
	"1x0000000000000000000000000000000AA": true,
	"2x0000000000000000000000000000000AA": true,
	"3x0000000000000000000000000000000AA": true,
}

// requirePublicHost rejects a URL that is empty, not absolute, or points at the
// loopback interface, which in production means the dev default was never
// replaced.
//
// Absoluteness is checked explicitly because url.Parse accepts almost anything:
// "img.coves.social" parses without error as a bare *path* — no scheme, no
// host — and Hostname() then returns "", which is not in the loopback list and
// so used to slip through. Every URL this guards is handed to clients verbatim,
// and a URL with no origin is one the mobile app cannot resolve at all, so an
// absolute http(s) URL is the actual requirement rather than merely a
// well-formed string.
func requirePublicHost(name, rawURL string) error {
	if rawURL == "" {
		return fmt.Errorf("%s is required in production", name)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("%s is not a valid URL: %w", name, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%s must be an absolute http(s) URL in production (got %q); "+
			"a value with no scheme is parsed as a relative path and reaches clients "+
			"as a URL they cannot resolve", name, rawURL)
	}
	host := parsed.Hostname()
	if host == "" {
		return fmt.Errorf("%s must include a hostname in production (got %q)", name, rawURL)
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return fmt.Errorf("%s must not point at localhost in production (got %q); "+
			"the loopback default is dev-only and leaves this unreachable to clients",
			name, rawURL)
	}
	return nil
}

// legacyJetstreamVars are single-feed environment variables replaced by
// JETSTREAM_FEEDS. They are rejected rather than ignored — silently dropping a
// configured firehose URL would leave the AppView indexing nothing while
// looking healthy.
var legacyJetstreamVars = []string{
	"JETSTREAM_URL",
	"COMMUNITY_JETSTREAM_URL",
	"POST_JETSTREAM_URL",
	"AGGREGATOR_JETSTREAM_URL",
	"VOTE_JETSTREAM_URL",
	"COMMENT_JETSTREAM_URL",
}

// Config is the fully resolved server configuration. Defaults are applied
// during Load; Validate then enforces the constraints that differ between dev
// and production.
type Config struct {
	// IsDevEnv relaxes several production requirements (private-IP OAuth
	// resolution, generated secrets, localhost defaults). It must never be
	// true in a real deployment.
	IsDevEnv bool

	Database  DatabaseConfig
	Server    ServerConfig
	Identity  IdentityConfig
	OAuth     OAuthConfig
	Instance  InstanceConfig
	PDS       PDSConfig
	Jetstream JetstreamConfig
	Signup    SignupConfig
	Media     MediaConfig

	// Saves holds the optional private saves authorization settings.
	Saves SavesConfig

	// Submissions bounds what one author may post into one community.
	Submissions SubmissionsConfig

	// Moderation holds the instance moderation settings.
	Moderation ModerationConfig

	// Labels holds the label publication settings.
	Labels LabelsConfig

	// Classifier holds the content classifier settings.
	Classifier ClassifierConfig

	// CursorSecret is the HMAC key that signs pagination cursors, preventing
	// clients from forging or tampering with them.
	CursorSecret string

	// EncryptionKey is the base64-encoded 32-byte AES-256 key that seals
	// stored credentials (community PDS credentials, aggregator OAuth
	// sessions). It lives in the environment, never in the database.
	EncryptionKey string

	// EncryptionKeyGenerated reports that EncryptionKey was randomly generated
	// because ENCRYPTION_KEY was unset in dev. Credentials sealed under a
	// generated key do not survive a restart.
	EncryptionKeyGenerated bool
}

// SavesConfig holds the optional private saves authorization settings.
// Offering Saves requires a dedicated key and verified local archive.
type SavesConfig struct {
	// PilotFile is the optional instance-wide emergency control (on/off/delayed).
	PilotFile string

	// AuthorizationEnabled is SAVES_AUTHORIZATION_ENABLED (default true).
	AuthorizationEnabled bool

	// CredentialKey is SAVES_CREDENTIAL_KEY: the base64 32-byte key that
	// seals saves grants and pending DPoP keys. Dedicated to saves, separate
	// from ENCRYPTION_KEY, and never stored in the database.
	CredentialKey string `json:"-"`

	// Changing SAVES_CONSENT_VERSION invalidates pending offers and stops
	// access and sync under existing grants. Ordinary sign-in continues,
	// but renewal no longer extends those grants' retention deadlines.
	ConsentVersion string

	// Empty by default. The secret itself never enters Config.
	DebugAddr       string `json:"-"`
	BrokerURL       string `json:"-"`
	BrokerTokenFile string `json:"-"`
}

// ClassifierConfig holds the content classifier settings.
type ClassifierConfig struct {
	// TextMaxAgeDays and ImageMaxAgeDays are CLASSIFIER_TEXT_MAX_AGE_DAYS and
	// CLASSIFIER_IMAGE_MAX_AGE_DAYS: a subject created more than this many days
	// before it is indexed is not classified. 0 means no limit.
	TextMaxAgeDays  int
	ImageMaxAgeDays int
	Enabled         bool
	AccountID       string
	APIToken        string `json:"-"`
	TextModelID     string
	ImageModelID    string
	DailyRequestCap int
	WorkerInterval  time.Duration
	Concurrency     int
	TextCharLimit   int
	AttemptLimit    int
	RetryBaseDelay  time.Duration
	PendingDeferral time.Duration
	// ScoreAlerts is CLASSIFIER_SCORE_ALERTS, comma-separated
	// question_key:threshold[:scope] entries parsed against the policy.
	ScoreAlerts              string
	ScoreAlertAttemptLimit   int
	ScoreAlertRetryBaseDelay time.Duration
	ScoreAlertSweepInterval  time.Duration
	// AutoLabelEnabled is CLASSIFIER_AUTO_LABEL_ENABLED: stored results
	// meeting the automatic nsfw label rule are labelled by the instance.
	// It requires LABEL_SIGNING_KEY.
	AutoLabelEnabled bool
	// ClosedJobRetentionDays is CLASSIFIER_CLOSED_JOB_RETENTION_DAYS: closed
	// jobs last updated more than this many days ago are pruned, except one
	// with a result and the newest jobs of a subject under the current
	// evaluation. 0 disables the prune; at most maxClosedJobRetentionDays.
	ClosedJobRetentionDays int
	// PolicyFile is CLASSIFIER_POLICY_FILE: the JSON file holding the
	// classifier policy. Empty uses the public default policy embedded in the
	// binary; production sets it to the private policy file.
	PolicyFile string
}

// ErrAutoLabelRequiresSigningKey is returned by Load when automatic
// labels are enabled without LABEL_SIGNING_KEY: an automatic label must be
// signed and published.
var ErrAutoLabelRequiresSigningKey = errors.New("CLASSIFIER_AUTO_LABEL_ENABLED requires LABEL_SIGNING_KEY")

// maxClosedJobRetentionDays is the largest CLASSIFIER_CLOSED_JOB_RETENTION_DAYS,
// 100 years, well below the days a time.Duration can hold.
const maxClosedJobRetentionDays = 36500

// String redacts the API token when a Config is formatted with %v or %+v.
// GoString covers %#v, and the json:"-" tag on APIToken covers JSON encoding.
func (c ClassifierConfig) String() string {
	return fmt.Sprintf("{Enabled:%t AccountID:%q APIToken:[REDACTED] TextModelID:%q ImageModelID:%q "+
		"DailyRequestCap:%d WorkerInterval:%s Concurrency:%d TextCharLimit:%d AttemptLimit:%d "+
		"RetryBaseDelay:%s PendingDeferral:%s ScoreAlerts:%q ScoreAlertAttemptLimit:%d "+
		"ScoreAlertRetryBaseDelay:%s ScoreAlertSweepInterval:%s AutoLabelEnabled:%t ClosedJobRetentionDays:%d}",
		c.Enabled, c.AccountID, c.TextModelID, c.ImageModelID, c.DailyRequestCap, c.WorkerInterval,
		c.Concurrency, c.TextCharLimit, c.AttemptLimit, c.RetryBaseDelay, c.PendingDeferral,
		c.ScoreAlerts, c.ScoreAlertAttemptLimit, c.ScoreAlertRetryBaseDelay, c.ScoreAlertSweepInterval,
		c.AutoLabelEnabled, c.ClosedJobRetentionDays)
}

// GoString redacts the API token when a Config is formatted with %#v.
func (c ClassifierConfig) GoString() string { return c.String() }

// LabelsConfig holds the label publication settings.
type LabelsConfig struct {
	// SigningKey signs published labels (LABEL_SIGNING_KEY). Nil disables
	// publication.
	SigningKey atcrypto.PrivateKey
	// RetiringKey is the public multibase of the label key being retired
	// (LABEL_SIGNING_KEY_RETIRING).
	RetiringKey string
}

// ModerationConfig holds the instance moderation settings.
type ModerationConfig struct {
	// Admins is the operator-managed allowlist of instance admin DIDs
	// (MODERATION_ADMINS). An empty list grants nobody admin authority.
	Admins                 []string
	IdempotencyRetention   time.Duration
	MaxLiveIdempotencyKeys int

	// CommunityRemovalsPerModerator caps one moderator's community post
	// removals per hour (COMMUNITY_REMOVALS_PER_MODERATOR_PER_HOUR).
	CommunityRemovalsPerModerator int
	// CommunityRemovalsPerCommunity caps one community's post removals per
	// hour (COMMUNITY_REMOVALS_PER_COMMUNITY_PER_HOUR).
	CommunityRemovalsPerCommunity int

	// CommunityBansPerModerator caps one moderator's community bans per hour
	// (COMMUNITY_BANS_PER_MODERATOR_PER_HOUR).
	CommunityBansPerModerator int
	// CommunityBansPerCommunity caps one community's bans per hour
	// (COMMUNITY_BANS_PER_COMMUNITY_PER_HOUR).
	CommunityBansPerCommunity int
	// CommunityLabelsPerModerator caps one moderator's community content
	// labels and retractions per hour (COMMUNITY_LABELS_PER_MODERATOR_PER_HOUR).
	CommunityLabelsPerModerator int
	// CommunityLabelsPerCommunity caps one community's content labels and
	// retractions per hour (COMMUNITY_LABELS_PER_COMMUNITY_PER_HOUR).
	CommunityLabelsPerCommunity int
}

// DatabaseConfig holds the AppView PostgreSQL connection and pool settings.
//
// The pool bounds matter: database/sql defaults to an unlimited number of open
// connections, so a traffic spike can open connections until PostgreSQL's
// max_connections (100 by default) is exhausted — which locks out every other
// client, including psql and the maintenance commands under cmd/.
type DatabaseConfig struct {
	// URL is the libpq connection string for the AppView database.
	URL string

	// MaxOpenConns caps total connections (in use + idle). Kept well below
	// PostgreSQL's default max_connections of 100 so operators and the
	// backfill/reindex tools can still connect during a spike.
	//
	// OAuth session coordination and community action transactions do not
	// draw on this pool: see SessionCoordinationMaxOpenConns and
	// CommunityActionMaxOpenConns, which add to the server's total.
	MaxOpenConns int

	// SessionCoordinationMaxOpenConns caps a second, dedicated pool that OAuth
	// session operations use. Every authenticated PDS write holds one of these
	// connections, under a per-session advisory lock, for the whole PDS round
	// trip (resume, write, refresh and retry). Concurrent operations on the same
	// session wait on that lock, for at most a bounded lock_timeout, on their
	// own coordination connection. Keeping this separate from MaxOpenConns
	// means slow PDS writes cannot starve session lookups and feed queries.
	// Small on purpose: when it is exhausted only PDS writes queue for a
	// connection, and reads keep flowing.
	SessionCoordinationMaxOpenConns int

	// CommunityActionMaxOpenConns caps the dedicated pool that community
	// action transactions (roster removals and the intent sweep) run on. Each
	// holds its connection while it waits on or holds a community's roster
	// and account locks; the lock holder's other reads and the intent write
	// use the main pool. Separating them means waiters queued on one
	// community's lock cannot take the connections the holder needs to
	// finish. When it is exhausted, only community actions queue.
	CommunityActionMaxOpenConns int

	// MaxIdleConns caps connections retained for reuse. The database/sql
	// default is 2, which forces a fresh connection and PostgreSQL startup
	// handshake for nearly every query under concurrency; matching
	// MaxOpenConns avoids that churn.
	MaxIdleConns int

	// ConnMaxLifetime retires connections after this age, so a rolling
	// PostgreSQL restart or failover does not strand the pool on dead
	// connections.
	ConnMaxLifetime time.Duration

	// ConnMaxIdleTime releases connections idle for this long, returning
	// server-side memory after a spike subsides.
	ConnMaxIdleTime time.Duration

	// StatementTimeout bounds how long a single query may run server-side.
	// This is enforced by PostgreSQL rather than by the client, so a runaway
	// query is actually cancelled instead of merely being abandoned while it
	// continues to hold a connection and a backend process. Zero disables it.
	StatementTimeout time.Duration

	// AcceptNewerSchema is DATABASE_SCHEMA_ACCEPT_NEWER with surrounding
	// whitespace trimmed and otherwise unparsed; the server compares it with
	// the database's schema version at startup.
	AcceptNewerSchema string
}

// ServerConfig holds the HTTP listener settings.
//
// The timeouts are required, not optional hardening: with all four at zero
// (the net/http default) a single client that opens a connection and never
// completes its request headers pins a goroutine and a file descriptor
// indefinitely. Enough of them exhaust the process's file-descriptor limit —
// the classic slowloris attack. Validate enforces that none is zero.
type ServerConfig struct {
	// Port is the TCP port to listen on.
	Port string

	// ReadHeaderTimeout bounds the time allowed to send request headers.
	// This is the specific defence against slowloris.
	ReadHeaderTimeout time.Duration

	// ReadTimeout bounds reading the entire request, headers plus body.
	ReadTimeout time.Duration

	// WriteTimeout bounds the time from end-of-headers to end-of-response.
	// It must comfortably exceed the slowest legitimate handler — the image
	// proxy, which may spend IMAGE_PROXY_FETCH_TIMEOUT_SECONDS (30s by
	// default) fetching from a remote PDS before it encodes anything.
	WriteTimeout time.Duration

	// IdleTimeout bounds how long an idle keep-alive connection is kept open.
	IdleTimeout time.Duration

	// ShutdownTimeout bounds graceful shutdown: draining in-flight requests
	// and flushing Jetstream consumer cursors.
	ShutdownTimeout time.Duration
}

// IdentityConfig holds atProto identity resolution settings.
type IdentityConfig struct {
	// PLCURL is the PLC directory used to resolve DIDs.
	PLCURL string

	// ResolverPLCURL is the PLC directory used by the identity resolver. In
	// dev this is forced to the local PLC so end-to-end tests never touch
	// plc.directory; in production IDENTITY_PLC_URL may point reads at a
	// separate mirror.
	ResolverPLCURL string

	// CacheTTL overrides the resolver's default cache lifetime. Zero means
	// use the resolver default.
	CacheTTL time.Duration

	// NegativeCacheTTL bounds process-local caching of failed or unverified DID
	// resolutions. It must stay below RedriveInterval: a redrive served from the
	// negative cache burns one of only UnresolvedRedriveAttempts without reaching
	// the network to observe recovery.
	NegativeCacheTTL time.Duration

	// WellKnownHosts redirects the HTTP leg of handle verification, mapping a
	// handle suffix to the host:port that answers /.well-known/atproto-did for
	// it. Read from HANDLE_WELL_KNOWN_HOSTS.
	//
	// DEV AND CI ONLY. See handle_well_known_hosts_config_test.go for the
	// format, the leading-dot rule, and why a value outside dev is a hard
	// error rather than an ignored one.
	WellKnownHosts map[string]string

	// DIDWebHosts maps a did:web host to the host:port that serves its
	// /.well-known/did.json (DID_WEB_HOSTS). Dev and CI only.
	DIDWebHosts map[string]string
}

// OAuthConfig holds the atProto OAuth client settings.
type OAuthConfig struct {
	// PublicURL is this AppView's externally reachable base URL. It appears
	// in the OAuth client metadata and the redirect URI, so it must match
	// what the authorization server sees.
	PublicURL string

	// SealSecret encrypts the sealed session tokens handed to clients. It
	// must be stable across restarts: rotating it invalidates every live
	// session, signing out every mobile and web user.
	SealSecret string

	// SealSecretGenerated reports that SealSecret was randomly generated
	// because OAUTH_SEAL_SECRET was unset. Dev-only, and worth warning about
	// loudly — it means every restart signs all users out.
	SealSecretGenerated bool

	// ClientPrivateKeyMultibase and ClientKeyID upgrade this to a
	// confidential OAuth client when both are set, which raises the session
	// lifetime the authorization server will grant.
	ClientPrivateKeyMultibase string
	ClientKeyID               string
}

// InstanceConfig holds this Coves instance's atProto identity.
type InstanceConfig struct {
	// DID identifies this instance and is the audience for aggregator
	// service JWTs.
	DID string

	// Domain suffixes community handles. For did:web instance DIDs it is
	// derived from the DID itself rather than read from the environment:
	// allowing an arbitrary domain would let an instance mint handles like
	// !leagueoflegends@riotgames.com and impersonate another operator.
	Domain string

	// CommunityCreation says who may create a community (COMMUNITY_CREATION):
	// "anyone" lets any signed-in account create one, "instance-admins"
	// restricts creation to MODERATION_ADMINS. Unset or empty means
	// instance-admins; any other value fails Validate.
	CommunityCreation communities.CreationPolicy

	// CommunityCreationLimits caps community creation per account per
	// rolling 7 days (COMMUNITY_CREATION_LIMIT_PER_ACCOUNT_WEEK) and
	// instance-wide per rolling hour (COMMUNITY_CREATION_LIMIT_INSTANCE_HOUR).
	CommunityCreationLimits communities.CreationLimits

	// TrustedBridgePDSHosts may assert bridged vote aggregates
	// (bridgedStats) for the repos they host. Every other repo is
	// default-denied so it cannot inflate its own vote counts. Nil means
	// bridgedStats are ignored everywhere. Never list this instance's own
	// PDS: communities on a listed host whose handle is under its domain are
	// treated as bridge communities (BridgeTrust.TrustsCommunity), and
	// CreateCommunity's instance-provisioned handles would then qualify.
	TrustedBridgePDSHosts []string

	// SkipDIDWebVerification disables did:web domain verification in the
	// community consumer. Dev-only: it is what stops a community record from
	// claiming to be hosted by a domain it does not control.
	SkipDIDWebVerification bool

	// BridgedVotePollInterval is how often the bridged-vote poller sweeps the
	// trusted bridges' vote-aggregate side channel. It must be positive: unlike
	// its two siblings below, zero does not mean "poller default", and the
	// poller has no disabled state of its own — an instance that should not
	// poll leaves TRUSTED_BRIDGE_PDS_HOSTS unset. Validate enforces this so a
	// typo fails the boot instead of leaving a job that logs "configured" and
	// never runs.
	BridgedVotePollInterval time.Duration

	// BridgedVotePollLookback bounds hosted candidates and trusted bridge
	// reconciliation by created_at. Known native authors in trusted bridge
	// communities have no age limit. Zero uses the poller's default.
	BridgedVotePollLookback time.Duration

	// BridgedVotePollSweepCap bounds subjects polled per sweep. Zero means the
	// poller's own default applies.
	BridgedVotePollSweepCap int

	// HostedCommunityVoteBridgeHost (HOSTED_COMMUNITY_VOTE_BRIDGE_HOST) is the
	// bridge host polled for fediverse vote aggregates on posts and comments
	// in communities this instance hosts. Empty turns that share of the poller
	// off. It is a dial target only: it is never added to bridge trust, so it
	// cannot assert bridgedStats or make any community a bridge community.
	HostedCommunityVoteBridgeHost string

	// AtprotoPublicKey is the public multibase of the server's #atproto key
	// (SERVER_ATPROTO_PUBLIC_KEY), published in the server's DID document.
	AtprotoPublicKey string
}

// PDSConfig holds this server's PDS settings: the default PDS URL, the
// server's own account on that PDS, and the PDS admin password.
type PDSConfig struct {
	// URL is the default PDS for this instance.
	URL string

	// ServerHandle and ServerRepoPassword (SERVER_HANDLE, SERVER_REPO_PASSWORD)
	// authenticate the server's own account on the PDS — not the PDS admin —
	// which publishes the built-in feed generator records at startup. When
	// either is empty, startup logs an ERROR and no feed generator records are
	// published.
	ServerHandle       string
	ServerRepoPassword string

	// AdminPassword mints single-use PDS invite codes after a successful
	// captcha, and mints the invite for each community PDS account. Empty
	// disables the create-account call and creates community accounts
	// without an invite.
	AdminPassword string

	// AdditionalURLs are other URLs that reach the same PDS as URL
	// (PDS_ADDITIONAL_URLS).
	AdditionalURLs []string
}

// IsCovesPDS reports whether rawURL is this instance's PDS: URL or one of
// AdditionalURLs, compared by scheme and host after lower-casing both, dropping
// the scheme's default port and a trailing slash. A URL with any other path, a
// query, or that does not parse is never the Coves PDS.
func (p PDSConfig) IsCovesPDS(rawURL string) bool {
	origin, ok := pdsOrigin(rawURL)
	if !ok {
		return false
	}
	for _, known := range append([]string{p.URL}, p.AdditionalURLs...) {
		if knownOrigin, ok := pdsOrigin(known); ok && knownOrigin == origin {
			return true
		}
	}
	return false
}

// pdsOrigin returns rawURL's normalised scheme://host[:port], or false when
// rawURL is not an absolute URL with only a scheme and host.
func pdsOrigin(rawURL string) (string, bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Opaque != "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	if (scheme != "http" && scheme != "https") || host == "" {
		return "", false
	}
	port := parsed.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host, true
}

// HasServerCredentials reports whether the server can authenticate with
// its own PDS account to publish the built-in feed generator records.
func (p PDSConfig) HasServerCredentials() bool {
	return p.ServerHandle != "" && p.ServerRepoPassword != ""
}

// JetstreamConfig holds the firehose feed topology.
type JetstreamConfig struct {
	// FeedsSpec is the raw semicolon-separated <feedKey>=<baseURL> list.
	// Parsing into feeds lives in the jetstream package, which owns the
	// primary-feed and cursor-naming semantics.
	FeedsSpec string

	// RedriveInterval is how often the dead letter redriver replays the
	// backlog.
	//
	// It must be STRICTLY POSITIVE, which is the opposite of
	// SubmissionsConfig.AcceptanceQueueInterval, and the difference is worth
	// keeping straight because the two look interchangeable. Zero disables the
	// acceptance driver, and disabling it is a supported deployment: an AppView
	// that hosts no communities has no backlog to walk. The redriver has no
	// such deployment — every consumer dead-letters, so a disabled redriver is
	// a queue that only ever grows — and a zero interval would panic
	// time.NewTicker on the first boot after a typo rather than quietly
	// disabling anything.
	RedriveInterval time.Duration
}

// SignupConfig holds the bot-protected signup settings.
//
// Signup stays gated by the PDS's own PDS_INVITE_REQUIRED, so missing config
// here means signup is closed, never that it is open and unprotected.
type SignupConfig struct {
	// TurnstileSiteKey is the public Cloudflare key embedded in the mobile
	// WebView captcha page. Empty makes that page return 503.
	TurnstileSiteKey string

	// TurnstileSecretKey verifies captcha tokens server-side.
	TurnstileSecretKey string

	// TurnstileSiteverifyURL replaces Cloudflare's siteverify endpoint. Read
	// from TURNSTILE_SITEVERIFY_URL and honoured ONLY when IS_DEV_ENV is true,
	// so a stray env var can never redirect production's captcha check at an
	// endpoint that answers "success" to everything. The hermetic CI stack sets
	// it because its Docker network is egress-blocked; empty everywhere else.
	TurnstileSiteverifyURL string

	// EmailDailyBudget is the instance-wide daily cap on AppView-triggered
	// emails, from APPVIEW_EMAIL_DAILY_BUDGET. 0 (unset) sends none.
	EmailDailyBudget int

	// EmailSMTPURL is the SMTP relay for the AppView's sign-up codes and
	// signed-in email verification codes, from APPVIEW_EMAIL_SMTP_URL. Empty
	// means sign-up skips its code and every signed-in verification request
	// fails.
	EmailSMTPURL string

	// EmailFromAddress is the sender of those emails, from
	// APPVIEW_EMAIL_FROM_ADDRESS. Set together with EmailSMTPURL or not at all.
	EmailFromAddress string
}

// MediaConfig holds how user media is served to clients.
type MediaConfig struct {
	// ImageProxy configures the resizing proxy at /img/{preset}/plain/{did}/{cid}.
	// It is parsed here rather than at the point of use so Validate can enforce
	// the production invariant below before anything starts.
	ImageProxy imageproxy.Config

	Upload media.Config

	UploadLimit media.UploadLimitConfig

	// UploadReadTimeout is the read deadline for an image upload body (MEDIA_UPLOAD_READ_TIMEOUT).
	UploadReadTimeout time.Duration

	// CDNPurge configures optional Cloudflare edge invalidation for blocked media.
	CDNPurge CDNPurgeConfig

	// AllowUnproxiedMedia acknowledges, for a production deployment, that
	// media will be served straight from PDS blob endpoints.
	//
	// coves.social routes media through the image proxy on a single CDN-fronted
	// hostname because that is the only surface an upstream CSAM scanner can
	// see; with the proxy off, the AppView emits com.atproto.sync.getBlob URLs
	// that bypass it entirely (and violate the site CSP). Validate therefore
	// refuses to start a production server with the proxy disabled, and this
	// flag is the deliberate opt-out — a self-hoster who is not fronting media
	// with a scanning CDN sets ALLOW_UNPROXIED_MEDIA=true rather than patching
	// the source. The point is that no one arrives there by forgetting a
	// variable.
	//
	// Taking the opt-out is not complete on its own: the shipped Caddyfile
	// pins img-src to the media hostname, so a deployment serving direct PDS
	// URLs must widen that CSP or its own web client will block every image.
	// Validate says so in the startup error rather than leaving it to be
	// discovered in a browser console.
	AllowUnproxiedMedia bool

	// BlueskyProfileImagePreviewSource selects where getBlueskyProfileImport
	// points the preview URLs of Bluesky avatar and banner images: Bluesky's
	// public CDN (the default) or the user's PDS getBlob endpoint, for local
	// and CI stacks whose accounts the CDN cannot see. Read from
	// BLUESKY_PROFILE_IMAGE_PREVIEW_SOURCE; an unknown value refuses startup.
	BlueskyProfileImagePreviewSource blobs.BlueskyProfileImagePreviewSource
}

// SubmissionsConfig bounds what one author may submit to one community
// (docs/POSTS.md §8).
//
// It mirrors posts.SubmissionLimits field for field rather than embedding it.
// The duplication is deliberate: this package is imported by everything that
// starts a process, and giving it a dependency on a core domain package would
// make the domain's import graph the startup path's problem. The mapping is one
// struct literal at wiring time.
//
// EVERY FIELD IS REQUIRED. There is no "unset means unlimited" reading, which
// is the whole reason these are validated at startup: a quota that evaporates
// when someone forgets an environment variable is indistinguishable, in
// production, from having no quota at all — and it fails open, silently, on the
// one path that exists to bound abuse.
type SubmissionsConfig struct {
	// MaxPerAuthorPerCommunity is how many posts one author may have admitted
	// to one community inside Window.
	MaxPerAuthorPerCommunity int

	// Window is the rolling window the quota is counted over.
	Window time.Duration

	// DedupeWindow scopes how long an identical resubmission is refused as a
	// repeat. It is separate from Window because the two answer different
	// questions: one bounds volume, the other catches retries.
	DedupeWindow time.Duration

	// AcceptanceQueueInterval is how often the acceptance engine's driver walks
	// the undecided backlog (docs/POSTS.md §5.6).
	//
	// It is the PULL side of admission. The synchronous fast path and the
	// firehose consumer both push work at the engine, and neither can see a
	// subject that was left undecided because a credential expired or a lookup
	// blipped — this pass is what eventually reaches those, so its cadence is
	// the worst-case delay before a stranded post becomes visible.
	//
	// Zero DISABLES the driver, which is a supported deployment rather than a
	// misconfiguration: an AppView that hosts no communities can accept nothing
	// and has no backlog to walk. It is the one submission setting Validate does
	// not require to be positive, for exactly that reason.
	AcceptanceQueueInterval time.Duration

	// AcceptanceQueueBatchSize bounds how many subjects one pass lists. The
	// backlog table grows with every submission the instance has ever seen, so
	// an unbounded pass would hold a transaction open across all of it and then
	// try to settle it inside a single cycle.
	//
	// Unlike the quotas above it is not validated, because it cannot fail open:
	// the backlog query substitutes its own page size for a non-positive value
	// and clamps an over-large one, so a bound exists whatever is set here.
	AcceptanceQueueBatchSize int
}

// CreateAccountEnabled reports whether the create-account call can operate.
// It needs both the captcha secret and (from PDSConfig) an admin password to
// mint invite codes, so the caller passes the latter in.
func (s SignupConfig) CreateAccountEnabled(pdsAdminPassword string) bool {
	return s.TurnstileSecretKey != "" && pdsAdminPassword != ""
}

// Load reads the full server configuration from the environment, applies
// defaults, and validates the result. A returned error is fatal: the process
// is misconfigured and should not start.
func Load() (*Config, error) {
	isDevEnv, err := boolVar("IS_DEV_ENV", false)
	if err != nil {
		return nil, err
	}

	cfg := &Config{IsDevEnv: isDevEnv}

	if err := cfg.loadDatabase(); err != nil {
		return nil, err
	}
	if err := cfg.loadServer(); err != nil {
		return nil, err
	}
	if err := cfg.loadIdentity(); err != nil {
		return nil, err
	}
	if err := cfg.loadOAuth(); err != nil {
		return nil, err
	}
	cfg.EncryptionKey = lookup("ENCRYPTION_KEY")
	if cfg.EncryptionKey == "" && cfg.IsDevEnv {
		// Dev convenience only. A generated key cannot decrypt credentials after
		// a restart, so production requires an operator-provided key.
		randomBytes := make([]byte, encryptionKeyBytes)
		if _, err := rand.Read(randomBytes); err != nil {
			return nil, fmt.Errorf("generating dev encryption key: %w", err)
		}
		cfg.EncryptionKey = base64.StdEncoding.EncodeToString(randomBytes)
		cfg.EncryptionKeyGenerated = true
	}
	if err := cfg.loadInstance(); err != nil {
		return nil, err
	}
	savesEnabled, err := boolVar("SAVES_AUTHORIZATION_ENABLED", true)
	if err != nil {
		return nil, err
	}
	cfg.Saves = SavesConfig{
		PilotFile:            lookup("SAVES_PILOT_FILE"),
		AuthorizationEnabled: savesEnabled,
		CredentialKey:        lookup("SAVES_CREDENTIAL_KEY"),
		ConsentVersion:       stringVar("SAVES_CONSENT_VERSION", "saves-consent-draft-1"),
		BrokerURL:            lookup("SAVES_BROKER_URL"),
		DebugAddr:            lookup("SAVES_SPACES_DEBUG_ADDR"),
		BrokerTokenFile:      lookup("SAVES_BROKER_TOKEN_FILE"),
	}
	if err := cfg.loadJetstream(); err != nil {
		return nil, err
	}
	if err := cfg.loadSubmissions(); err != nil {
		return nil, err
	}
	if err := cfg.loadModeration(); err != nil {
		return nil, err
	}
	if err := cfg.loadLabels(); err != nil {
		return nil, err
	}
	if err := cfg.loadClassifier(); err != nil {
		return nil, err
	}

	cfg.PDS = PDSConfig{
		URL:                stringVar("PDS_URL", "http://localhost:3001"),
		ServerHandle:       renamedVar("SERVER_HANDLE", "PDS_INSTANCE_HANDLE"),
		ServerRepoPassword: renamedVar("SERVER_REPO_PASSWORD", "PDS_INSTANCE_PASSWORD"),
		AdminPassword:      lookup("PDS_ADMIN_PASSWORD"),
		AdditionalURLs:     csvVar("PDS_ADDITIONAL_URLS"),
	}

	emailDailyBudget, err := intVar("APPVIEW_EMAIL_DAILY_BUDGET", 0)
	if err != nil {
		return nil, err
	}
	cfg.Signup = SignupConfig{
		TurnstileSiteKey:   lookup("TURNSTILE_SITE_KEY"),
		TurnstileSecretKey: lookup("TURNSTILE_SECRET_KEY"),
		EmailDailyBudget:   emailDailyBudget,
		EmailSMTPURL:       lookup("APPVIEW_EMAIL_SMTP_URL"),
		EmailFromAddress:   lookup("APPVIEW_EMAIL_FROM_ADDRESS"),
	}
	if (cfg.Signup.EmailSMTPURL == "") != (cfg.Signup.EmailFromAddress == "") {
		return nil, errors.New("APPVIEW_EMAIL_SMTP_URL and APPVIEW_EMAIL_FROM_ADDRESS must be set together or not at all")
	}
	if isDevEnv {
		cfg.Signup.TurnstileSiteverifyURL = lookup("TURNSTILE_SITEVERIFY_URL")
	} else if override := lookup("TURNSTILE_SITEVERIFY_URL"); override != "" {
		// Dropping it silently would let an operator believe captcha
		// verification is pointed somewhere it is not. The value is still
		// ignored — that is the fail-closed behaviour — but they hear about it.
		slog.Warn("TURNSTILE_SITEVERIFY_URL ignored in non-dev env; captcha verification uses Cloudflare",
			slog.String("ignored_value", override),
			slog.String("siteverify_url", "https://challenges.cloudflare.com/turnstile/v0/siteverify"),
		)
	}

	allowUnproxiedMedia, err := boolVar("ALLOW_UNPROXIED_MEDIA", false)
	if err != nil {
		return nil, err
	}

	imageProxy := imageproxy.ConfigFromEnv()
	// IMAGE_PROXY_ENABLED gates a security invariant, so it is re-read through
	// boolVar rather than left to ConfigFromEnv's `v == "true" || v == "1"`.
	// That comparison is case-sensitive and untrimmed, so left alone
	// IMAGE_PROXY_ENABLED=TRUE — or a trailing space in a .env file — would mean
	// *disabled*: in production a refused boot whose message says the proxy is
	// off while the operator's .env plainly says it is on, and in dev every
	// image URL silently dropping back to a direct PDS blob URL. Reading it here
	// is what makes those spellings work.
	//
	// The other eight IMAGE_PROXY_* variables are still parsed by ConfigFromEnv
	// on the raw os.Getenv path, so they keep its looser behavior (untrimmed
	// strings, unparseable numerics warning and falling back to defaults).
	imageProxyEnabled, err := boolVar("IMAGE_PROXY_ENABLED", imageProxy.Enabled)
	if err != nil {
		return nil, err
	}
	imageProxy.Enabled = imageProxyEnabled
	uploadMaxConcurrent, err := intVar("MEDIA_UPLOAD_MAX_CONCURRENT", media.DefaultMaxConcurrent)
	if err != nil {
		return nil, err
	}
	if uploadMaxConcurrent < 1 {
		return nil, fmt.Errorf("MEDIA_UPLOAD_MAX_CONCURRENT must be positive")
	}
	uploadMaxLongEdge, err := intVar("MEDIA_UPLOAD_MAX_LONG_EDGE", media.DefaultMaxLongEdge)
	if err != nil {
		return nil, err
	}
	if uploadMaxLongEdge < 1 {
		return nil, fmt.Errorf("MEDIA_UPLOAD_MAX_LONG_EDGE must be positive")
	}
	uploadsPerTenMinutes, err := intVar("MEDIA_UPLOAD_RATE_PER_10MIN", media.DefaultUploadsPerTenMinutes)
	if err != nil {
		return nil, err
	}
	if uploadsPerTenMinutes < 1 {
		return nil, fmt.Errorf("MEDIA_UPLOAD_RATE_PER_10MIN must be positive")
	}

	uploadBytesPerDay := media.DefaultUploadBytesPerDay
	if raw := lookup("MEDIA_UPLOAD_BYTES_PER_DAY"); raw != "" {
		uploadBytesPerDay, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("MEDIA_UPLOAD_BYTES_PER_DAY must be an integer: %w", err)
		}
	}
	if uploadBytesPerDay <= 0 {
		return nil, fmt.Errorf("MEDIA_UPLOAD_BYTES_PER_DAY must be positive")
	}
	uploadWarnFraction := media.DefaultUploadWarnFraction
	if raw := lookup("MEDIA_UPLOAD_WARN_FRACTION"); raw != "" {
		uploadWarnFraction, err = strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, fmt.Errorf("MEDIA_UPLOAD_WARN_FRACTION must be a number: %w", err)
		}
	}
	if math.IsNaN(uploadWarnFraction) || math.IsInf(uploadWarnFraction, 0) || uploadWarnFraction <= 0 || uploadWarnFraction > 1 {
		return nil, fmt.Errorf("MEDIA_UPLOAD_WARN_FRACTION must be in (0, 1]")
	}
	uploadReadTimeout, err := durationVar("MEDIA_UPLOAD_READ_TIMEOUT", 120*time.Second)
	if err != nil {
		return nil, err
	}
	// uploadImage extends the connection's read deadline to this value, so it
	// must be positive and must not shorten the listener's own read deadline.
	if uploadReadTimeout <= 0 {
		return nil, fmt.Errorf("MEDIA_UPLOAD_READ_TIMEOUT must be greater than 0")
	}
	if uploadReadTimeout < cfg.Server.ReadTimeout {
		return nil, fmt.Errorf("MEDIA_UPLOAD_READ_TIMEOUT (%s) must not be below HTTP_READ_TIMEOUT (%s)",
			uploadReadTimeout, cfg.Server.ReadTimeout)
	}

	blueskyProfileImagePreviewSource, err := blobs.ParseBlueskyProfileImagePreviewSource(
		lookup("BLUESKY_PROFILE_IMAGE_PREVIEW_SOURCE"))
	if err != nil {
		return nil, fmt.Errorf("BLUESKY_PROFILE_IMAGE_PREVIEW_SOURCE: %w", err)
	}

	cfg.Media = MediaConfig{
		ImageProxy: imageProxy,
		Upload:     media.Config{MaxConcurrent: uploadMaxConcurrent, MaxLongEdge: uploadMaxLongEdge},
		UploadLimit: media.UploadLimitConfig{
			UploadsPerTenMinutes: uploadsPerTenMinutes,
			BytesPerDay:          uploadBytesPerDay, WarnFraction: uploadWarnFraction,
		},
		UploadReadTimeout: uploadReadTimeout,
		CDNPurge: CDNPurgeConfig{
			ZoneID:   lookup("CLOUDFLARE_CACHE_PURGE_ZONE_ID"),
			APIToken: lookup("CLOUDFLARE_CACHE_PURGE_API_TOKEN"),
		},
		AllowUnproxiedMedia:              allowUnproxiedMedia,
		BlueskyProfileImagePreviewSource: blueskyProfileImagePreviewSource,
	}
	if cfg.Media.CDNPurge.Enabled() {
		cfg.Media.CDNPurge.BaseURLs = []string{imageProxy.BaseURL}
		if imageProxy.CDNURL != "" && imageProxy.CDNURL != imageProxy.BaseURL {
			cfg.Media.CDNPurge.BaseURLs = append(cfg.Media.CDNPurge.BaseURLs, imageProxy.CDNURL)
		}
	}

	cfg.CursorSecret = stringVar("CURSOR_SECRET", devCursorSecret)

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) loadDatabase() error {
	maxOpen, err := intVar("DB_MAX_OPEN_CONNS", 25)
	if err != nil {
		return err
	}
	// Default idle to open so a burst of concurrent queries reuses warm
	// connections instead of reconnecting; database/sql's default of 2 makes
	// the pool thrash under exactly the load it exists to absorb.
	maxIdle, err := intVar("DB_MAX_IDLE_CONNS", maxOpen)
	if err != nil {
		return err
	}
	sessionCoordinationMaxOpen, err := intVar("DB_SESSION_COORDINATION_MAX_OPEN_CONNS", 5)
	if err != nil {
		return err
	}
	communityActionMaxOpen, err := intVar("DB_COMMUNITY_ACTION_MAX_OPEN_CONNS", 5)
	if err != nil {
		return err
	}
	connMaxLifetime, err := durationVar("DB_CONN_MAX_LIFETIME", 30*time.Minute)
	if err != nil {
		return err
	}
	connMaxIdleTime, err := durationVar("DB_CONN_MAX_IDLE_TIME", 5*time.Minute)
	if err != nil {
		return err
	}
	statementTimeout, err := durationVar("DB_STATEMENT_TIMEOUT", 30*time.Second)
	if err != nil {
		return err
	}

	c.Database = DatabaseConfig{
		URL: stringVar("DATABASE_URL",
			"postgres://dev_user:dev_password@localhost:5435/coves_dev?sslmode=disable"),
		MaxOpenConns:                    maxOpen,
		MaxIdleConns:                    maxIdle,
		SessionCoordinationMaxOpenConns: sessionCoordinationMaxOpen,
		CommunityActionMaxOpenConns:     communityActionMaxOpen,
		ConnMaxLifetime:                 connMaxLifetime,
		ConnMaxIdleTime:                 connMaxIdleTime,
		StatementTimeout:                statementTimeout,
		AcceptNewerSchema:               lookup("DATABASE_SCHEMA_ACCEPT_NEWER"),
	}
	return nil
}

func (c *Config) loadServer() error {
	readHeaderTimeout, err := durationVar("HTTP_READ_HEADER_TIMEOUT", 10*time.Second)
	if err != nil {
		return err
	}
	readTimeout, err := durationVar("HTTP_READ_TIMEOUT", 30*time.Second)
	if err != nil {
		return err
	}
	// Generous by design: the image proxy may spend its full fetch timeout
	// (30s default) pulling a source image from a remote PDS before writing
	// a single byte. The goal is a bound, not an aggressive one.
	writeTimeout, err := durationVar("HTTP_WRITE_TIMEOUT", 120*time.Second)
	if err != nil {
		return err
	}
	idleTimeout, err := durationVar("HTTP_IDLE_TIMEOUT", 120*time.Second)
	if err != nil {
		return err
	}
	shutdownTimeout, err := durationVar("HTTP_SHUTDOWN_TIMEOUT", 30*time.Second)
	if err != nil {
		return err
	}

	// PORT is what docker-compose sets; APPVIEW_PORT is the legacy name.
	port := stringVar("PORT", stringVar("APPVIEW_PORT", "8080"))

	c.Server = ServerConfig{
		Port:              port,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		ShutdownTimeout:   shutdownTimeout,
	}
	return nil
}

func (c *Config) loadIdentity() error {
	cacheTTL, err := durationVar("IDENTITY_CACHE_TTL", 0)
	if err != nil {
		return err
	}
	negativeCacheTTL, err := durationVar("IDENTITY_NEGATIVE_CACHE_TTL", 90*time.Second)
	if err != nil {
		return err
	}
	// Rejected here rather than in Validate for the same reason as
	// REDRIVE_INTERVAL: only a value loaded from the environment can be required
	// when hand-assembled Config values use zero to mean unspecified.
	if negativeCacheTTL <= 0 {
		return fmt.Errorf("IDENTITY_NEGATIVE_CACHE_TTL must be greater than 0 (got %s)", negativeCacheTTL)
	}

	plcURL := stringVar("PLC_DIRECTORY_URL", "https://plc.directory")

	// In dev, identity resolution must use the same local PLC that
	// registration writes to, or end-to-end tests resolve DIDs that do not
	// exist yet. In production a separate read mirror may be configured.
	resolverPLCURL := plcURL
	if !c.IsDevEnv {
		resolverPLCURL = stringVar("IDENTITY_PLC_URL", plcURL)
	}

	wellKnownHosts, err := wellKnownHostsVar(c.IsDevEnv)
	if err != nil {
		return err
	}
	didWebHosts, err := didWebHostsVar(c.IsDevEnv)
	if err != nil {
		return err
	}

	c.Identity = IdentityConfig{
		PLCURL:           plcURL,
		ResolverPLCURL:   resolverPLCURL,
		CacheTTL:         cacheTTL,
		NegativeCacheTTL: negativeCacheTTL,
		WellKnownHosts:   wellKnownHosts,
		DIDWebHosts:      didWebHosts,
	}
	return nil
}

// wellKnownHostsVar parses HANDLE_WELL_KNOWN_HOSTS: comma-separated
// <suffix>=<host:port> entries naming where handle verification should look for
// each handle suffix when DNS cannot answer.
//
// Returns nil when unset, so "not configured" contributes NOTHING rather than an
// empty map — the same shape identity.PrivateHostOptions(false) returns, and the
// shape production must have.
//
// # WHY A MALFORMED ENTRY IS FATAL RATHER THAN SKIPPED
//
// A partial parse is the dangerous outcome. The operator sees the stack
// half-work, with one namespace verifying and another silently not, and no
// reason to suspect an entry was dropped rather than a PDS being wrong. Every
// malformed shape here is a typo in a file someone edited by hand, and stopping
// the boot is the only report that reaches them.
//
// # WHY THE LEADING DOT IS REQUIRED AND NOT ADDED
//
// The suffix is matched against a hostname, so `pds2.test` also matches
// `evilpds2.test` — a different domain, somebody else's, whose handle
// verification would then be redirected to a host we chose. The dot forces the
// match onto a label boundary; it is the same rule admitCommunityOrigin applies
// to origins. It is refused rather than silently inserted because a config value
// that quietly means something other than what was typed is worse than one that
// stops the boot.
//
// # WHY IT IS AN ERROR OUTSIDE DEV
//
// Unlike TURNSTILE_SITEVERIFY_URL earlier in this file, there is no safe fallback to
// ignore this in favour of. identity.NewResolver PANICS when handed well-known
// hosts without the private-address hatch, and cmd/server passes that hatch only
// when IsDevEnv — so the combination this variable creates in production is a
// panic deep in resolver wiring, with a stack trace where an explanation should
// be. Refusing here turns it into one readable line naming the variable. A
// warning would be worse than either: the operator would be left with a resolver
// that verifies nothing in the namespace they thought they had configured.
func wellKnownHostsVar(isDevEnv bool) (map[string]string, error) {
	const key = "HANDLE_WELL_KNOWN_HOSTS"

	entries := csvVar(key)
	if len(entries) == 0 {
		return nil, nil
	}
	if !isDevEnv {
		return nil, fmt.Errorf("%s: handle verification may only be redirected in dev and CI; "+
			"set IS_DEV_ENV=true or unset %s", key, key)
	}

	hosts := make(map[string]string, len(entries))
	order := make([]string, 0, len(entries))
	for _, entry := range entries {
		rawSuffix, rawHost, found := strings.Cut(entry, "=")
		if !found {
			return nil, fmt.Errorf("%s: %q is not a <suffix>=<host:port> entry", key, entry)
		}
		suffix := strings.TrimSpace(rawSuffix)
		host := strings.TrimSpace(rawHost)
		if suffix == "" {
			return nil, fmt.Errorf("%s: %q has an empty handle suffix, which is a suffix of every "+
				"hostname and would redirect all handle verification", key, entry)
		}
		if host == "" {
			return nil, fmt.Errorf("%s: %q names no host for %q, so verification would be sent to "+
				"http:///.well-known/atproto-did", key, entry, suffix)
		}
		if !strings.HasPrefix(suffix, ".") {
			return nil, fmt.Errorf("%s: suffix %q must start with a dot, or it also matches "+
				"evil%s — a domain we do not own", key, suffix, suffix)
		}

		// The value is DIALLED, not fetched: the rewrite transport puts it
		// straight into URL.Host and supplies the scheme and the path itself. So
		// anything URL-shaped is a misunderstanding of the format that would
		// otherwise surface long after boot, as handles that quietly will not
		// verify.
		if strings.Contains(host, "://") {
			return nil, fmt.Errorf("%s: %q names a URL, but %q is dialled as a host:port — the transport "+
				"supplies the scheme, and this one would end up inside the authority", key, entry, host)
		}
		// Checked SEPARATELY from SplitHostPort, which accepts it: that function
		// splits on the last colon and hands back the port "3011/pds" without an
		// error, so a check that only called it would pass a path straight
		// through.
		if strings.Contains(host, "/") {
			return nil, fmt.Errorf("%s: %q has a path in its host, but %q is dialled as a host:port — the "+
				"transport supplies /.well-known/atproto-did itself", key, entry, host)
		}
		hostname, port, splitErr := net.SplitHostPort(host)
		if splitErr != nil || hostname == "" || port == "" {
			return nil, fmt.Errorf("%s: %q in %q is not a host:port — the transport dials exactly this "+
				"string and there is no default port to fall back on", key, host, entry)
		}
		// SplitHostPort does not look at the port beyond finding it: it returns
		// "notaport" as happily as "3011". So the only thing that would notice a
		// port that cannot be dialled is the dial itself, once per resolution,
		// reported by indigo as handle.invalid — a config typo surfacing as
		// "handles do not verify in this environment".
		//
		// 1-65535 because TCP port numbers are 16-bit and 0 is not a
		// destination: to a listener it means "any free port", and to a dialler
		// it means nothing at all.
		if portNumber, portErr := strconv.Atoi(port); portErr != nil || portNumber < 1 || portNumber > 65535 {
			return nil, fmt.Errorf("%s: %q in %q is not a port number between 1 and 65535 — the transport "+
				"dials this address, and nothing before the dial would notice", key, port, entry)
		}

		// DNS names are case-insensitive, and every consumer of this map already
		// compares against a lowered hostname — the rewrite transport lowers the
		// handle before matching, indigo normalises before checking
		// SkipDNSDomainSuffixes. A key that kept its case would match nothing at
		// all, and would do it silently, with a correct-looking value sitting in
		// the env file.
		suffix = strings.ToLower(suffix)

		if _, duplicate := hosts[suffix]; duplicate {
			return nil, fmt.Errorf("%s: suffix %q appears more than once; map assignment keeps whichever "+
				"entry was parsed last and drops the other without a word", key, suffix)
		}
		// Overlap is checked against the entries ALREADY ACCEPTED, in input
		// order, so the pair named is the same on every run — map iteration is
		// not ordered, and an error message that changes between boots is one an
		// operator cannot search for. Both suffixes are named because an overlap
		// is a relationship: with six entries configured, a message naming one of
		// them has not said which pair to fix.
		for _, seen := range order {
			if strings.HasSuffix(suffix, seen) || strings.HasSuffix(seen, suffix) {
				return nil, fmt.Errorf("%s: suffixes %q and %q overlap — a handle under the longer one "+
					"matches both, so which host answers for it turns on a precedence rule that is not "+
					"visible anywhere in this value", key, seen, suffix)
			}
		}

		hosts[suffix] = host
		order = append(order, suffix)
	}
	return hosts, nil
}

func (c *Config) loadOAuth() error {
	sealSecret := lookup("OAUTH_SEAL_SECRET")
	generated := false
	if sealSecret == "" && c.IsDevEnv {
		// Dev convenience only. Validate rejects an empty secret in
		// production, where a per-boot random key would sign every user out
		// on each deploy.
		randomBytes := make([]byte, 32)
		if _, err := rand.Read(randomBytes); err != nil {
			return fmt.Errorf("generating dev OAuth seal secret: %w", err)
		}
		sealSecret = base64.StdEncoding.EncodeToString(randomBytes)
		generated = true
	}

	c.OAuth = OAuthConfig{
		PublicURL:                 stringVar("APPVIEW_PUBLIC_URL", "http://localhost:8080"),
		SealSecret:                sealSecret,
		SealSecretGenerated:       generated,
		ClientPrivateKeyMultibase: lookup("OAUTH_CLIENT_PRIVATE_KEY"),
		ClientKeyID:               lookup("OAUTH_CLIENT_KEY_ID"),
	}
	return nil
}

func (c *Config) loadInstance() error {
	skipDIDWeb, err := boolVar("SKIP_DID_WEB_VERIFICATION", false)
	if err != nil {
		return err
	}
	bridgedVotePollInterval, err := durationVar("BRIDGED_VOTE_POLL_INTERVAL", 5*time.Minute)
	if err != nil {
		return err
	}
	bridgedVotePollLookback, err := durationVar("BRIDGED_VOTE_POLL_LOOKBACK", 0)
	if err != nil {
		return err
	}
	bridgedVotePollSweepCap, err := intVar("BRIDGED_VOTE_POLL_SWEEP_CAP", 0)
	if err != nil {
		return err
	}

	atprotoPublicKey := renamedVar("SERVER_ATPROTO_PUBLIC_KEY", "INSTANCE_ATPROTO_PUBLIC_KEY")
	if atprotoPublicKey != "" {
		if _, err := atcrypto.ParsePublicMultibase(atprotoPublicKey); err != nil {
			return fmt.Errorf("SERVER_ATPROTO_PUBLIC_KEY must be a public key multibase: %w", err)
		}
	}

	did := renamedVar("SERVER_DID", "INSTANCE_DID")
	if did == "" {
		did = "did:web:coves.social"
	}

	// For did:web the DID *is* the domain claim, so deriving the domain from
	// it keeps the two from drifting apart. Only non-web DIDs (did:plc) need
	// SERVER_DOMAIN, and then it is required.
	var domain string
	if suffix, ok := strings.CutPrefix(did, "did:web:"); ok {
		domain = suffix
	} else {
		domain = renamedVar("SERVER_DOMAIN", "INSTANCE_DOMAIN")
	}

	communityCreation := communities.CreationPolicy(lookup("COMMUNITY_CREATION"))
	if communityCreation == "" {
		communityCreation = communities.CreationInstanceAdmins
	}
	creationLimitPerAccount, err := intVar("COMMUNITY_CREATION_LIMIT_PER_ACCOUNT_WEEK", 4)
	if err != nil {
		return err
	}
	if creationLimitPerAccount <= 0 {
		return fmt.Errorf("COMMUNITY_CREATION_LIMIT_PER_ACCOUNT_WEEK must be greater than 0 (got %d)", creationLimitPerAccount)
	}
	creationLimitInstance, err := intVar("COMMUNITY_CREATION_LIMIT_INSTANCE_HOUR", 100)
	if err != nil {
		return err
	}
	if creationLimitInstance <= 0 {
		return fmt.Errorf("COMMUNITY_CREATION_LIMIT_INSTANCE_HOUR must be greater than 0 (got %d)", creationLimitInstance)
	}

	c.Instance = InstanceConfig{
		DID:                     did,
		Domain:                  domain,
		CommunityCreation:       communityCreation,
		CommunityCreationLimits: communities.CreationLimits{PerAccountPerWeek: creationLimitPerAccount, InstancePerHour: creationLimitInstance},
		TrustedBridgePDSHosts:   csvVar("TRUSTED_BRIDGE_PDS_HOSTS"),
		SkipDIDWebVerification:  skipDIDWeb,
		BridgedVotePollInterval: bridgedVotePollInterval,
		BridgedVotePollLookback: bridgedVotePollLookback,
		BridgedVotePollSweepCap: bridgedVotePollSweepCap,
		AtprotoPublicKey:        atprotoPublicKey,

		HostedCommunityVoteBridgeHost: lookup("HOSTED_COMMUNITY_VOTE_BRIDGE_HOST"),
	}
	return nil
}

func (c *Config) loadJetstream() error {
	for _, legacy := range legacyJetstreamVars {
		if lookup(legacy) != "" {
			return fmt.Errorf("%s is no longer supported: configure feeds via JETSTREAM_FEEDS "+
				"(e.g. \"bsky=wss://jetstream2.us-east.bsky.network;self=ws://tidepool-prod-jetstream:8080\") "+
				"and remove the legacy variable", legacy)
		}
	}

	feedsSpec := lookup("JETSTREAM_FEEDS")
	if feedsSpec == "" && c.IsDevEnv {
		// Dev default: the local dev-stack Jetstream only. Production must
		// always be explicit — see Validate.
		feedsSpec = "self=ws://localhost:6008"
	}

	redriveInterval, err := durationVar("REDRIVE_INTERVAL", defaultRedriveInterval)
	if err != nil {
		return err
	}
	// Rejected HERE rather than in Validate — the only part of this rule that is
	// about placement; why zero is rejected at all is on the
	// JetstreamConfig.RedriveInterval field doc. Validate reads a Config that
	// callers also assemble by hand, where an unset field means "this test is not
	// about the redriver"; only a value that came from the environment can be
	// held to this.
	if redriveInterval <= 0 {
		return fmt.Errorf("REDRIVE_INTERVAL must be greater than 0 (got %s); "+
			"the dead letter redriver cannot be disabled", redriveInterval)
	}
	if redriveInterval <= c.Identity.NegativeCacheTTL {
		return fmt.Errorf("REDRIVE_INTERVAL (%s) must be greater than IDENTITY_NEGATIVE_CACHE_TTL (%s); "+
			"each unresolved redrive must reach the identity network", redriveInterval, c.Identity.NegativeCacheTTL)
	}

	c.Jetstream = JetstreamConfig{
		FeedsSpec:       feedsSpec,
		RedriveInterval: redriveInterval,
	}
	return nil
}

// Default submission quotas. They apply in every environment, dev and
// production alike, because the alternative — requiring the variables in
// production — makes an omission fail closed on the wrong side: the process
// refuses to boot over an abuse limit rather than running with a conservative
// one. The bounds are deliberately generous enough that no ordinary author
// meets them and tight enough to make scripted flooding expensive, and every
// instance can move them.
const (
	defaultMaxSubmissionsPerCommunity = 10
	defaultSubmissionWindow           = time.Hour
	defaultSubmissionDedupeWindow     = time.Hour

	// defaultAcceptanceQueueInterval is the backlog pass's cadence. A minute is
	// the compromise the two failure modes point at from opposite directions:
	// the pass is the only thing that reaches a subject nothing else will
	// retry, so a long interval is a long wait for an author whose post got
	// stuck, while a short one repeatedly scans a backlog that is usually empty.
	defaultAcceptanceQueueInterval = time.Minute

	// defaultAcceptanceQueueBatch is how many subjects one pass takes. Small
	// enough that a pass fits comfortably inside its own interval even when
	// every subject needs a PDS round trip, since the backlog is drained across
	// passes rather than in one.
	defaultAcceptanceQueueBatch = 50
)

func (c *Config) loadSubmissions() error {
	maxPerCommunity, err := intVar("POST_SUBMISSIONS_MAX_PER_COMMUNITY", defaultMaxSubmissionsPerCommunity)
	if err != nil {
		return err
	}
	window, err := durationVar("POST_SUBMISSIONS_WINDOW", defaultSubmissionWindow)
	if err != nil {
		return err
	}
	dedupeWindow, err := durationVar("POST_SUBMISSIONS_DEDUPE_WINDOW", defaultSubmissionDedupeWindow)
	if err != nil {
		return err
	}

	queueInterval, err := durationVar("ACCEPTANCE_QUEUE_INTERVAL", defaultAcceptanceQueueInterval)
	if err != nil {
		return err
	}
	queueBatch, err := intVar("ACCEPTANCE_QUEUE_BATCH_SIZE", defaultAcceptanceQueueBatch)
	if err != nil {
		return err
	}

	c.Submissions = SubmissionsConfig{
		MaxPerAuthorPerCommunity: maxPerCommunity,
		Window:                   window,
		DedupeWindow:             dedupeWindow,
		AcceptanceQueueInterval:  queueInterval,
		AcceptanceQueueBatchSize: queueBatch,
	}
	return nil
}

func (c *Config) loadModeration() error {
	retention, err := durationVar("MODERATION_IDEMPOTENCY_RETENTION", 24*time.Hour)
	if err != nil {
		return err
	}
	if retention <= 0 {
		return fmt.Errorf("MODERATION_IDEMPOTENCY_RETENTION must be greater than 0 (got %s)", retention)
	}
	maxKeys, err := intVar("MODERATION_IDEMPOTENCY_MAX_LIVE_KEYS", 1000)
	if err != nil {
		return err
	}
	if maxKeys <= 0 {
		return fmt.Errorf("MODERATION_IDEMPOTENCY_MAX_LIVE_KEYS must be greater than 0 (got %d)", maxKeys)
	}
	perModerator, err := intVar("COMMUNITY_REMOVALS_PER_MODERATOR_PER_HOUR", 60)
	if err != nil {
		return err
	}
	if perModerator <= 0 {
		return fmt.Errorf("COMMUNITY_REMOVALS_PER_MODERATOR_PER_HOUR must be greater than 0 (got %d)", perModerator)
	}
	perCommunity, err := intVar("COMMUNITY_REMOVALS_PER_COMMUNITY_PER_HOUR", 300)
	if err != nil {
		return err
	}
	if perCommunity <= 0 {
		return fmt.Errorf("COMMUNITY_REMOVALS_PER_COMMUNITY_PER_HOUR must be greater than 0 (got %d)", perCommunity)
	}
	bansPerModerator, err := intVar("COMMUNITY_BANS_PER_MODERATOR_PER_HOUR", 60)
	if err != nil {
		return err
	}
	if bansPerModerator <= 0 {
		return fmt.Errorf("COMMUNITY_BANS_PER_MODERATOR_PER_HOUR must be greater than 0 (got %d)", bansPerModerator)
	}
	bansPerCommunity, err := intVar("COMMUNITY_BANS_PER_COMMUNITY_PER_HOUR", 300)
	if err != nil {
		return err
	}
	if bansPerCommunity <= 0 {
		return fmt.Errorf("COMMUNITY_BANS_PER_COMMUNITY_PER_HOUR must be greater than 0 (got %d)", bansPerCommunity)
	}
	labelsPerModerator, err := intVar("COMMUNITY_LABELS_PER_MODERATOR_PER_HOUR", 60)
	if err != nil {
		return err
	}
	if labelsPerModerator <= 0 {
		return fmt.Errorf("COMMUNITY_LABELS_PER_MODERATOR_PER_HOUR must be greater than 0 (got %d)", labelsPerModerator)
	}
	labelsPerCommunity, err := intVar("COMMUNITY_LABELS_PER_COMMUNITY_PER_HOUR", 300)
	if err != nil {
		return err
	}
	if labelsPerCommunity <= 0 {
		return fmt.Errorf("COMMUNITY_LABELS_PER_COMMUNITY_PER_HOUR must be greater than 0 (got %d)", labelsPerCommunity)
	}
	c.Moderation = ModerationConfig{
		Admins:                        csvVar("MODERATION_ADMINS"),
		IdempotencyRetention:          retention,
		MaxLiveIdempotencyKeys:        maxKeys,
		CommunityRemovalsPerModerator: perModerator,
		CommunityRemovalsPerCommunity: perCommunity,
		CommunityBansPerModerator:     bansPerModerator,
		CommunityBansPerCommunity:     bansPerCommunity,
		CommunityLabelsPerModerator:   labelsPerModerator,
		CommunityLabelsPerCommunity:   labelsPerCommunity,
	}
	return nil
}

// loadClassifier reads the content classifier settings. The Cloudflare
// credentials are required only when the classifier is enabled. Errors name
// the variable and never echo the token.
func (c *Config) loadClassifier() error {
	enabled, err := boolVar("CLASSIFIER_ENABLED", false)
	if err != nil {
		return err
	}
	classifier := ClassifierConfig{
		Enabled:      enabled,
		AccountID:    lookup("CLOUDFLARE_ACCOUNT_ID"),
		APIToken:     lookup("CLOUDFLARE_WORKERS_AI_API_TOKEN"),
		TextModelID:  stringVar("CLASSIFIER_TEXT_MODEL_ID", "@cf/cloudflare/clef-flash"),
		ImageModelID: stringVar("CLASSIFIER_IMAGE_MODEL_ID", "@cf/cloudflare/clef"),
		ScoreAlerts:  stringVar("CLASSIFIER_SCORE_ALERTS", "sexual_minors:0.3"),
		PolicyFile:   stringVar("CLASSIFIER_POLICY_FILE", ""),
	}
	if classifier.DailyRequestCap, err = intVar("CLASSIFIER_DAILY_REQUEST_CAP", 5000); err != nil {
		return err
	}
	if classifier.WorkerInterval, err = durationVar("CLASSIFIER_WORKER_INTERVAL", 30*time.Second); err != nil {
		return err
	}
	if classifier.Concurrency, err = intVar("CLASSIFIER_CONCURRENCY", 2); err != nil {
		return err
	}
	if classifier.TextCharLimit, err = intVar("CLASSIFIER_TEXT_CHAR_LIMIT", 8000); err != nil {
		return err
	}
	if classifier.AttemptLimit, err = intVar("CLASSIFIER_ATTEMPT_LIMIT", 5); err != nil {
		return err
	}
	if classifier.RetryBaseDelay, err = durationVar("CLASSIFIER_RETRY_BASE_DELAY", time.Minute); err != nil {
		return err
	}
	if classifier.PendingDeferral, err = durationVar("CLASSIFIER_PENDING_DEFERRAL", 10*time.Minute); err != nil {
		return err
	}
	if classifier.ScoreAlertAttemptLimit, err = intVar("CLASSIFIER_SCORE_ALERT_ATTEMPT_LIMIT", 8); err != nil {
		return err
	}
	if classifier.ScoreAlertRetryBaseDelay, err = durationVar("CLASSIFIER_SCORE_ALERT_RETRY_BASE_DELAY", time.Minute); err != nil {
		return err
	}
	if classifier.ScoreAlertSweepInterval, err = durationVar("CLASSIFIER_SCORE_ALERT_SWEEP_INTERVAL", 5*time.Minute); err != nil {
		return err
	}
	if classifier.TextMaxAgeDays, err = intVar("CLASSIFIER_TEXT_MAX_AGE_DAYS", 7); err != nil {
		return err
	}
	if classifier.ImageMaxAgeDays, err = intVar("CLASSIFIER_IMAGE_MAX_AGE_DAYS", 0); err != nil {
		return err
	}
	if classifier.AutoLabelEnabled, err = boolVar("CLASSIFIER_AUTO_LABEL_ENABLED", false); err != nil {
		return err
	}
	// loadLabels has run, so the signing key is already read.
	if classifier.AutoLabelEnabled && c.Labels.SigningKey == nil {
		return ErrAutoLabelRequiresSigningKey
	}
	if classifier.ClosedJobRetentionDays, err = intVar("CLASSIFIER_CLOSED_JOB_RETENTION_DAYS", 30); err != nil {
		return err
	}
	// A larger value overflows the retention Duration, whose cutoff would
	// then reach recent rows.
	if classifier.ClosedJobRetentionDays > maxClosedJobRetentionDays {
		return fmt.Errorf("CLASSIFIER_CLOSED_JOB_RETENTION_DAYS: %d exceeds the maximum of %d", classifier.ClosedJobRetentionDays, maxClosedJobRetentionDays)
	}

	if enabled {
		if classifier.AccountID == "" {
			return fmt.Errorf("CLOUDFLARE_ACCOUNT_ID is required when CLASSIFIER_ENABLED is true")
		}
		if classifier.APIToken == "" {
			return fmt.Errorf("CLOUDFLARE_WORKERS_AI_API_TOKEN is required when CLASSIFIER_ENABLED is true")
		}
		for _, setting := range []struct {
			name  string
			value int64
		}{
			{"CLASSIFIER_WORKER_INTERVAL", int64(classifier.WorkerInterval)},
			{"CLASSIFIER_CONCURRENCY", int64(classifier.Concurrency)},
			{"CLASSIFIER_TEXT_CHAR_LIMIT", int64(classifier.TextCharLimit)},
			{"CLASSIFIER_ATTEMPT_LIMIT", int64(classifier.AttemptLimit)},
			{"CLASSIFIER_DAILY_REQUEST_CAP", int64(classifier.DailyRequestCap)},
			{"CLASSIFIER_RETRY_BASE_DELAY", int64(classifier.RetryBaseDelay)},
			{"CLASSIFIER_PENDING_DEFERRAL", int64(classifier.PendingDeferral)},
			{"CLASSIFIER_SCORE_ALERT_ATTEMPT_LIMIT", int64(classifier.ScoreAlertAttemptLimit)},
			{"CLASSIFIER_SCORE_ALERT_RETRY_BASE_DELAY", int64(classifier.ScoreAlertRetryBaseDelay)},
			{"CLASSIFIER_SCORE_ALERT_SWEEP_INTERVAL", int64(classifier.ScoreAlertSweepInterval)},
		} {
			if setting.value == 0 {
				return fmt.Errorf("%s must be greater than 0 when CLASSIFIER_ENABLED is true", setting.name)
			}
		}
	}

	c.Classifier = classifier
	return nil
}

// loadLabels reads the label publication settings. It runs after loadInstance
// because the server's #atproto key must differ from the label key.
//
// Errors name the variable and never echo a private key's value.
func (c *Config) loadLabels() error {
	var labelsConfig LabelsConfig

	if rawSigningKey := lookup("LABEL_SIGNING_KEY"); rawSigningKey != "" {
		signingKey, err := atcrypto.ParsePrivateMultibase(rawSigningKey)
		if err != nil {
			return errors.New("LABEL_SIGNING_KEY must be a K-256 or P-256 private key multibase")
		}
		labelsConfig.SigningKey = signingKey
	}

	if retiringKey := lookup("LABEL_SIGNING_KEY_RETIRING"); retiringKey != "" {
		if labelsConfig.SigningKey == nil {
			return errors.New("LABEL_SIGNING_KEY_RETIRING is only valid with LABEL_SIGNING_KEY, " +
				"which names the key that replaces it")
		}
		if _, err := atcrypto.ParsePublicMultibase(retiringKey); err != nil {
			return fmt.Errorf("LABEL_SIGNING_KEY_RETIRING must be a public key multibase: %w", err)
		}
		labelsConfig.RetiringKey = retiringKey
	}

	if labelsConfig.SigningKey != nil {
		if c.Instance.AtprotoPublicKey == "" {
			return errors.New("SERVER_ATPROTO_PUBLIC_KEY is required with LABEL_SIGNING_KEY; " +
				"the server's DID document lists it as #atproto beside the #atproto_label key")
		}
		labelPublicKey, err := labelsConfig.SigningKey.PublicKey()
		if err != nil {
			return errors.New("LABEL_SIGNING_KEY: deriving the public key failed")
		}
		atprotoPublicKey, err := atcrypto.ParsePublicMultibase(c.Instance.AtprotoPublicKey)
		if err != nil {
			return fmt.Errorf("SERVER_ATPROTO_PUBLIC_KEY must be a public key multibase: %w", err)
		}
		if atprotoPublicKey.Multibase() == labelPublicKey.Multibase() {
			return errors.New("SERVER_ATPROTO_PUBLIC_KEY must differ from the LABEL_SIGNING_KEY public key; " +
				"the label key is a separate #atproto_label key")
		}
	}

	c.Labels = labelsConfig
	return nil
}

// Validate enforces the constraints that Load's defaults cannot express,
// notably the ones that differ between dev and production. It returns every
// problem at once so a misconfigured deployment can be fixed in a single pass
// instead of one restart per mistake.
func (c *Config) Validate() error {
	var problems []string
	zoneID := c.Media.CDNPurge.ZoneID
	apiToken := c.Media.CDNPurge.APIToken
	switch {
	case zoneID != "" && apiToken == "":
		problems = append(problems, "CLOUDFLARE_CACHE_PURGE_API_TOKEN is required when CLOUDFLARE_CACHE_PURGE_ZONE_ID is set")
	case zoneID == "" && apiToken != "":
		problems = append(problems, "CLOUDFLARE_CACHE_PURGE_ZONE_ID is required when CLOUDFLARE_CACHE_PURGE_API_TOKEN is set")
	case zoneID != "" && apiToken != "":
		if !c.Media.ImageProxy.Enabled {
			problems = append(problems, "IMAGE_PROXY_ENABLED must be true when CDN purge is configured")
		}
		if !absoluteHTTPURL(c.Media.ImageProxy.BaseURL) {
			problems = append(problems, "IMAGE_PROXY_BASE_URL must be an absolute http(s) URL when CDN purge is configured")
		}
		if cdn := c.Media.ImageProxy.CDNURL; cdn != "" && !absoluteHTTPURL(cdn) {
			problems = append(problems, "IMAGE_PROXY_CDN_URL must be an absolute http(s) URL when CDN purge is configured")
		}
	}
	// Load maps an unset COMMUNITY_CREATION to instance-admins; the zero value
	// is accepted here because the create handler already fails closed on it.
	switch c.Instance.CommunityCreation {
	case "", communities.CreationAnyone, communities.CreationInstanceAdmins:
	default:
		problems = append(problems, fmt.Sprintf("COMMUNITY_CREATION must be %q or %q (got %q)",
			communities.CreationAnyone, communities.CreationInstanceAdmins, c.Instance.CommunityCreation))
	}
	for _, did := range c.Moderation.Admins {
		if _, err := syntax.ParseDID(did); err != nil {
			problems = append(problems, "MODERATION_ADMINS must contain only valid DIDs")
			break
		}
	}

	if c.Database.URL == "" {
		problems = append(problems, "DATABASE_URL is required")
	}
	if c.Database.MaxOpenConns == 0 {
		problems = append(problems, "DB_MAX_OPEN_CONNS must be greater than 0 "+
			"(an unbounded pool can exhaust PostgreSQL's max_connections)")
	}
	if c.Database.SessionCoordinationMaxOpenConns == 0 {
		problems = append(problems, "DB_SESSION_COORDINATION_MAX_OPEN_CONNS must be greater than 0 "+
			"(an unbounded pool can exhaust PostgreSQL's max_connections)")
	}
	if c.Database.CommunityActionMaxOpenConns == 0 {
		problems = append(problems, "DB_COMMUNITY_ACTION_MAX_OPEN_CONNS must be greater than 0 "+
			"(an unbounded pool can exhaust PostgreSQL's max_connections)")
	}
	if c.Database.MaxIdleConns > c.Database.MaxOpenConns {
		problems = append(problems, fmt.Sprintf(
			"DB_MAX_IDLE_CONNS (%d) must not exceed DB_MAX_OPEN_CONNS (%d)",
			c.Database.MaxIdleConns, c.Database.MaxOpenConns,
		))
	}
	if c.Server.Port == "" {
		problems = append(problems, "PORT must not be empty")
	}

	// Every listener timeout must be positive. net/http reads zero as "no
	// deadline", so an explicit HTTP_READ_TIMEOUT=0s silently restores the
	// unbounded-connection exposure these settings exist to close — and
	// HTTP_SHUTDOWN_TIMEOUT=0s yields an already-expired context, so nothing
	// ever drains. Checking only ReadHeaderTimeout left four ways back in.
	for _, timeout := range []struct {
		name  string
		value time.Duration
		why   string
	}{
		{
			"HTTP_READ_HEADER_TIMEOUT", c.Server.ReadHeaderTimeout,
			"zero leaves the server open to slowloris connections",
		},
		{
			"HTTP_READ_TIMEOUT", c.Server.ReadTimeout,
			"zero lets a client hold a connection open indefinitely while sending a body",
		},
		{
			"HTTP_WRITE_TIMEOUT", c.Server.WriteTimeout,
			"zero lets a slow consumer hold a response open indefinitely",
		},
		{
			"HTTP_IDLE_TIMEOUT", c.Server.IdleTimeout,
			"zero lets idle keep-alive connections accumulate without bound",
		},
		{
			"HTTP_SHUTDOWN_TIMEOUT", c.Server.ShutdownTimeout,
			"zero expires the shutdown deadline immediately, so nothing drains and " +
				"Jetstream cursors are never flushed",
		},
	} {
		if timeout.value <= 0 {
			problems = append(problems, fmt.Sprintf("%s must be greater than 0 (%s)",
				timeout.name, timeout.why))
		}
	}

	// A ReadTimeout below ReadHeaderTimeout makes the latter unreachable: the
	// whole-request deadline fires first, so the slowloris guard never applies.
	if c.Server.ReadTimeout > 0 && c.Server.ReadHeaderTimeout > c.Server.ReadTimeout {
		problems = append(problems, fmt.Sprintf(
			"HTTP_READ_HEADER_TIMEOUT (%s) must not exceed HTTP_READ_TIMEOUT (%s)",
			c.Server.ReadHeaderTimeout, c.Server.ReadTimeout,
		))
	}

	if c.Instance.Domain == "" {
		problems = append(problems,
			"SERVER_DOMAIN is required when SERVER_DID is not a did:web DID")
	}
	if !strings.HasPrefix(c.Instance.DID, "did:") {
		// This becomes the audience every aggregator service JWT is validated
		// against, so a non-DID value fails every aggregator request at
		// runtime rather than at startup.
		problems = append(problems, fmt.Sprintf(
			"SERVER_DID must be a DID (got %q)", c.Instance.DID,
		))
	}

	// The submission quotas, in every environment. §8's limits exist because
	// anyone can write unlimited records naming any community, so "unset" must
	// not be readable as "unlimited" — and a zero is worse than unlimited: a
	// limit check written as `count > limit` refuses every post, one written the
	// other way admits every post, and either way the behaviour was decided by
	// an omission. Load supplies defaults, so reaching any of these means an
	// operator set the variable to something that is not a quota.
	if c.Submissions.MaxPerAuthorPerCommunity <= 0 {
		problems = append(problems, fmt.Sprintf(
			"POST_SUBMISSIONS_MAX_PER_COMMUNITY must be greater than 0 (got %d); "+
				"a non-positive per-author quota disables or inverts the abuse limit rather than relaxing it",
			c.Submissions.MaxPerAuthorPerCommunity,
		))
	}
	if c.Submissions.Window <= 0 {
		problems = append(problems, fmt.Sprintf(
			"POST_SUBMISSIONS_WINDOW must be greater than 0 (got %s); "+
				"the quota is counted over a rolling window, and a zero-width one counts nothing",
			c.Submissions.Window,
		))
	}
	if c.Submissions.DedupeWindow <= 0 {
		problems = append(problems, fmt.Sprintf(
			"POST_SUBMISSIONS_DEDUPE_WINDOW must be greater than 0 (got %s); "+
				"it scopes the ledger's uniqueness bucket, and without a width every repost collides with the original forever",
			c.Submissions.DedupeWindow,
		))
	}
	// The interval is checked for being NEGATIVE rather than non-positive,
	// unlike the three above: zero is the documented way to disable the driver
	// on an instance that hosts no communities, while a negative one is a
	// time.Ticker panic waiting for the first boot after a typo.
	if c.Submissions.AcceptanceQueueInterval < 0 {
		problems = append(problems, fmt.Sprintf(
			"ACCEPTANCE_QUEUE_INTERVAL cannot be negative (got %s); use 0 to disable the acceptance queue driver",
			c.Submissions.AcceptanceQueueInterval,
		))
	}
	// The bridged-vote poller. Trusted hosts are validated whether or not the
	// poller will run, because the same list is BridgeTrust's provenance gate
	// for record-stamped bridgedStats: a value BridgeTrust would tolerate but
	// the poller would refuse must fail here, where it reads as a config
	// error, not inside wiring where it reads as a crash.
	for _, host := range c.Instance.TrustedBridgePDSHosts {
		if _, err := bridgedvotes.ParseTrustedHost(host); err != nil {
			problems = append(problems, fmt.Sprintf(
				"TRUSTED_BRIDGE_PDS_HOSTS: %v (scheme + host only, e.g. https://tdpl.io)", err,
			))
		}
	}
	if host := c.Instance.HostedCommunityVoteBridgeHost; host != "" {
		if _, err := bridgedvotes.ParseTrustedHost(host); err != nil {
			problems = append(problems, fmt.Sprintf(
				"HOSTED_COMMUNITY_VOTE_BRIDGE_HOST: %v (scheme + host only, e.g. https://tdpl.io)", err,
			))
		}
	}
	// The interval is held to its rule only when the poller will actually run.
	// A hand-assembled Config with neither poller setting has no poller to
	// misconfigure, and Load always supplies the 5-minute default, so reaching
	// this with either setting means an operator wrote a value that is not an
	// interval.
	pollerConfigured := len(c.Instance.TrustedBridgePDSHosts) > 0 || c.Instance.HostedCommunityVoteBridgeHost != ""
	if pollerConfigured && c.Instance.BridgedVotePollInterval <= 0 {
		problems = append(problems, fmt.Sprintf(
			"BRIDGED_VOTE_POLL_INTERVAL must be greater than 0 (got %s); "+
				"the poller has no disabled state — leave TRUSTED_BRIDGE_PDS_HOSTS and "+
				"HOSTED_COMMUNITY_VOTE_BRIDGE_HOST unset to run without it",
			c.Instance.BridgedVotePollInterval,
		))
	}
	if c.Instance.BridgedVotePollLookback < 0 {
		problems = append(problems, fmt.Sprintf(
			"BRIDGED_VOTE_POLL_LOOKBACK cannot be negative (got %s); use 0 for the poller's default",
			c.Instance.BridgedVotePollLookback,
		))
	}
	if c.Instance.BridgedVotePollSweepCap < 0 {
		problems = append(problems, fmt.Sprintf(
			"BRIDGED_VOTE_POLL_SWEEP_CAP cannot be negative (got %d); use 0 for the poller's default",
			c.Instance.BridgedVotePollSweepCap,
		))
	}
	// REDRIVE_INTERVAL is checked in loadJetstream instead of here; see the note
	// there for why the environment's value and a hand-assembled Config cannot be
	// held to the same rule.
	// The batch size is deliberately NOT validated, unlike every quota above.
	// The quotas fail open when unset — an absent limit is no limit — so an
	// omission there has to stop the boot. A batch size does not: the backlog
	// query substitutes its own page for a non-positive limit and clamps an
	// over-large one, so the bound exists whatever this value is, and the worst
	// an omission costs is a different page size.

	switch {
	case c.EncryptionKey == "" && !c.IsDevEnv:
		problems = append(problems, "ENCRYPTION_KEY is required in production")
	case c.EncryptionKey == "":
		// An unset key is allowed only in a hand-assembled dev Config. Load
		// generates one before validation.
	case !c.IsDevEnv && isPlaceholder(c.EncryptionKey):
		problems = append(problems, "ENCRYPTION_KEY is still set to a documented "+
			"placeholder value; generate one with: openssl rand -base64 32")
	default:
		decoded, err := base64.StdEncoding.DecodeString(c.EncryptionKey)
		if err != nil {
			problems = append(problems, "ENCRYPTION_KEY must be base64: "+err.Error())
		} else if len(decoded) != encryptionKeyBytes {
			problems = append(problems, fmt.Sprintf(
				"ENCRYPTION_KEY must decode to %d bytes, got %d; "+
					"generate one with: openssl rand -base64 %d",
				encryptionKeyBytes, len(decoded), encryptionKeyBytes,
			))
		} else if !c.IsDevEnv && isCommittedSecret(decoded) {
			problems = append(problems, "ENCRYPTION_KEY is set to a value published in the "+
				"repository's env files; generate one with: openssl rand -base64 32")
		}
	}

	if !c.IsDevEnv {
		switch {
		case c.OAuth.SealSecret == "":
			problems = append(problems, "OAUTH_SEAL_SECRET is required in production")
		case isPlaceholder(c.OAuth.SealSecret):
			problems = append(problems, "OAUTH_SEAL_SECRET is still set to a documented "+
				"placeholder value; generate one with: openssl rand -base64 32")
		default:
			// Checked here rather than left to oauth.NewOAuthClient, which
			// runs after schema migrations have already been applied. A
			// config error should stop the process before it changes
			// anything.
			decoded, err := base64.StdEncoding.DecodeString(c.OAuth.SealSecret)
			if err != nil {
				problems = append(problems, "OAUTH_SEAL_SECRET must be base64: "+err.Error())
			} else if len(decoded) != sealSecretBytes {
				problems = append(problems, fmt.Sprintf(
					"OAUTH_SEAL_SECRET must decode to %d bytes, got %d; "+
						"generate one with: openssl rand -base64 %d",
					sealSecretBytes, len(decoded), sealSecretBytes,
				))
			} else if isCommittedSecret(decoded) {
				problems = append(problems, "OAUTH_SEAL_SECRET is set to a value published in the "+
					"repository's env files; generate one with: openssl rand -base64 32")
			}
		}

		switch {
		case c.CursorSecret == devCursorSecret:
			problems = append(problems, "CURSOR_SECRET is required in production "+
				"(the dev placeholder is public, so anyone could forge pagination cursors)")
		case isPlaceholder(c.CursorSecret):
			// The shipped .env.prod.example carries CHANGE_ME_CURSOR_SECRET,
			// which is every bit as public as the dev constant. Rejecting
			// only the latter left the documented placeholder usable.
			problems = append(problems, "CURSOR_SECRET is still set to a documented "+
				"placeholder value; generate one with: openssl rand -base64 32")
		case len(c.CursorSecret) < minSecretLength:
			problems = append(problems, fmt.Sprintf(
				"CURSOR_SECRET must be at least %d characters to be a usable HMAC key",
				minSecretLength,
			))
		}

		if turnstileTestSecrets[c.Signup.TurnstileSecretKey] {
			problems = append(problems, "TURNSTILE_SECRET_KEY is set to one of Cloudflare's "+
				"published test secrets, which make the sign-up captcha always pass or always fail; "+
				"use the secret key from the Turnstile dashboard, or leave it unset to disable sign-up")
		}

		if c.Jetstream.FeedsSpec == "" {
			problems = append(problems, "JETSTREAM_FEEDS is required in production "+
				"(the localhost default is dev-only): set semicolon-separated <feedKey>=<baseURL> "+
				"entries, e.g. \"bsky=wss://jetstream2.us-east.bsky.network;self=ws://tidepool-prod-jetstream:8080\"")
		}
		if c.Instance.SkipDIDWebVerification {
			problems = append(problems, "SKIP_DID_WEB_VERIFICATION must not be enabled in production "+
				"(it lets a community claim a hostedBy domain it does not control)")
		}

		// The localhost defaults exist for dev. Reaching production with one
		// still in place used to boot cleanly and then fail at first use, in
		// somebody else's logs: an unset APPVIEW_PUBLIC_URL puts
		// http://localhost:8080 into the OAuth client metadata and redirect
		// URI, so every login is rejected by the authorization server.
		if err := requirePublicHost("APPVIEW_PUBLIC_URL", c.OAuth.PublicURL); err != nil {
			problems = append(problems, err.Error())
		}
		if err := requirePublicHost("PDS_URL", c.PDS.URL); err != nil {
			problems = append(problems, err.Error())
		}
		for _, additional := range c.PDS.AdditionalURLs {
			if err := requirePublicHost("PDS_ADDITIONAL_URLS", additional); err != nil {
				problems = append(problems, err.Error())
				continue
			}
			if _, ok := pdsOrigin(additional); !ok || !strings.HasPrefix(additional, "https://") {
				problems = append(problems, fmt.Sprintf("PDS_ADDITIONAL_URLS entries must be https "+
					"scheme-and-host URLs with no path or query in production (got %q)", additional))
			}
		}

		problems = append(problems, c.mediaProblems()...)
	}

	if len(problems) == 0 {
		return nil
	}
	return errors.New("invalid configuration:\n  - " + strings.Join(problems, "\n  - "))
}

// mediaProblems enforces the production media-serving invariant: every image
// URL the AppView hands a client must point at the image proxy.
//
// The proxy is the choke point that makes upstream CSAM scanning possible —
// one hostname, CDN-fronted, through which all media flows. Disabling it does
// not break anything visibly; URL generation quietly falls back to direct
// com.atproto.sync.getBlob URLs and images keep rendering, so the failure mode
// is a production deployment that looks healthy while serving unscanned media
// past its own CSP. That is worth refusing to start over.
//
// Only called for non-dev configurations. Operators who genuinely intend to
// serve media straight from PDS blob endpoints set ALLOW_UNPROXIED_MEDIA=true.
func (c *Config) mediaProblems() []string {
	var problems []string

	if !c.Media.ImageProxy.Enabled {
		if !c.Media.AllowUnproxiedMedia {
			problems = append(problems, "IMAGE_PROXY_ENABLED must be true in production: "+
				"with the proxy off the AppView emits direct PDS com.atproto.sync.getBlob URLs, "+
				"which bypass the CDN that scans served media and are blocked by the site CSP. "+
				"To serve media directly on purpose (self-hosting without a scanning CDN), "+
				"set ALLOW_UNPROXIED_MEDIA=true — and widen the Caddyfile img-src, which the "+
				"shipped policy pins to the media hostname")
		} else {
			// Not a problem — the operator asked for this — but the CSP half of
			// it is easy to miss, and the symptom (every image blocked, only in
			// the browser console) points nowhere near this setting.
			slog.Warn("[MEDIA] serving unproxied media: image URLs will address PDS blob endpoints directly",
				"reason", "ALLOW_UNPROXIED_MEDIA=true",
				"action_required", "widen the Caddyfile Content-Security-Policy img-src to cover your PDS hosts, "+
					"or the web client will block every image",
			)
		}
		return problems
	}

	// With the proxy on, a relative URL ("/img/...") is what an empty base URL
	// produces. That resolves correctly for a browser on the AppView origin and
	// not at all for the mobile app or any other cross-origin consumer, both of
	// which receive these URLs verbatim.
	baseURL := c.Media.ImageProxy.CDNURL
	name := "IMAGE_PROXY_CDN_URL"
	if baseURL == "" {
		baseURL = c.Media.ImageProxy.BaseURL
		name = "IMAGE_PROXY_BASE_URL"
	}
	if baseURL == "" {
		problems = append(problems, "IMAGE_PROXY_BASE_URL (or IMAGE_PROXY_CDN_URL) is required "+
			"in production: without one the AppView emits relative image URLs, which "+
			"non-browser clients cannot resolve")
		return problems
	}
	if err := requirePublicHost(name, baseURL); err != nil {
		problems = append(problems, err.Error())
	}

	// Clients load these image URLs directly, so a cleartext scheme would serve
	// media over http to every client. Checked for each variable that is set,
	// including a base URL shadowed by the CDN override. A scheme-less value is
	// left alone here: requirePublicHost already rejects one in effect, and a
	// relative base shadowed by the CDN override is never emitted.
	for _, setting := range []struct{ name, value string }{
		{"IMAGE_PROXY_BASE_URL", c.Media.ImageProxy.BaseURL},
		{"IMAGE_PROXY_CDN_URL", c.Media.ImageProxy.CDNURL},
	} {
		if setting.value == "" {
			continue
		}
		if parsed, err := url.Parse(setting.value); err != nil || (parsed.Scheme != "" && parsed.Scheme != "https") {
			problems = append(problems, fmt.Sprintf("%s must use https in production (got %q)",
				setting.name, setting.value))
		}
	}

	if err := c.Media.ImageProxy.Validate(); err != nil {
		problems = append(problems, "image proxy configuration: "+err.Error())
	}

	return problems
}

// absoluteHTTPURL accepts only complete HTTP(S) origins, in both dev and production.
func absoluteHTTPURL(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Hostname() != ""
}

// CDNPurgeConfig holds optional Cloudflare zone credentials and image origins.
type CDNPurgeConfig struct {
	ZoneID   string
	APIToken string `json:"-"`
	BaseURLs []string
}

// Enabled reports whether both required Cloudflare credentials are present.
func (c CDNPurgeConfig) Enabled() bool { return c.ZoneID != "" && c.APIToken != "" }

// String redacts the credential when a Config is formatted with %v or %+v.
// GoString covers %#v, and the json:"-" tag on APIToken covers JSON encoding.
func (c CDNPurgeConfig) String() string {
	return fmt.Sprintf("{ZoneID:%q APIToken:[REDACTED] BaseURLs:%v}", c.ZoneID, c.BaseURLs)
}

// GoString redacts the credential when a Config is formatted with %#v.
func (c CDNPurgeConfig) GoString() string { return c.String() }
