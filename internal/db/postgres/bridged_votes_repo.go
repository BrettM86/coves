package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"Coves/internal/core/bridgedvotes"
	"Coves/internal/core/notifications"

	"github.com/lib/pq"
	"golang.org/x/net/publicsuffix"
)

// BridgedVotesRepository implements bridgedvotes.Store over posts, comments and
// communities.
type BridgedVotesRepository struct {
	db               *sql.DB
	notificationRepo notifications.Repository
	bridgeHosts      notifications.BridgeHostChecker
	authorHosts      []string
	// instanceDID is the instance authority for hosted candidate selection:
	// its community removals and its account restrictions (account bans) hide
	// hosted-community content. SelectHostedCandidates refuses to run without
	// it.
	instanceDID string
}

// BridgedVotesRepositoryOption configures a BridgedVotesRepository.
type BridgedVotesRepositoryOption func(*BridgedVotesRepository)

// WithBridgedVoteAuthorHosts classifies authors against all trusted bridges,
// including those without a local community. It does not affect poll routing.
func WithBridgedVoteAuthorHosts(hosts []string) BridgedVotesRepositoryOption {
	return func(r *BridgedVotesRepository) {
		r.authorHosts = slices.Clone(hosts)
	}
}

// WithBridgedVoteNotifications wires upvote-group fan-out into aggregate writes.
// A nil repository leaves notifications unwired.
func WithBridgedVoteNotifications(repo notifications.Repository, bridgeHosts notifications.BridgeHostChecker) BridgedVotesRepositoryOption {
	return func(r *BridgedVotesRepository) {
		r.notificationRepo = repo
		r.bridgeHosts = bridgeHosts
	}
}

// WithBridgedVoteInstanceAuthority supplies the instance DID whose community
// removals and account restrictions (account bans) hide hosted-community
// content from vote polling. SelectHostedCandidates returns an error when it
// is not supplied.
func WithBridgedVoteInstanceAuthority(instanceDID string) BridgedVotesRepositoryOption {
	return func(r *BridgedVotesRepository) {
		r.instanceDID = instanceDID
	}
}

// NewBridgedVotesRepository builds the postgres-backed bridgedvotes.Store.
func NewBridgedVotesRepository(db *sql.DB, options ...BridgedVotesRepositoryOption) *BridgedVotesRepository {
	r := &BridgedVotesRepository{db: db}
	for _, option := range options {
		option(r)
	}
	return r
}

// NotificationWiring returns the notification repository and bridge checker
// supplied to this store, or nil values if they were not configured.
func (r *BridgedVotesRepository) NotificationWiring() (notifications.Repository, notifications.BridgeHostChecker) {
	return r.notificationRepo, r.bridgeHosts
}

// SelectHostedCandidates implements bridgedvotes.Store for communities this
// instance hosts (it stores their PDS refresh token, the one fact that makes a
// community hosted; see community_hosted.go). It selects:
//
//   - posts in a public hosted community that are not deleted and that an
//     anonymous reader can see (visiblePostsPredicate, with the instance DID as
//     removal and account-ban authority);
//   - comments that are not deleted and carry no active removal, whose thread
//     root, reached through the parent chain, is such a post. root_uri is
//     commenter-chosen and never checked against the chain, so it is not used.
//
// Subjects are created within lookback and rotate oldest poll first, without
// author prioritization. No stored URL is returned: a hosted
// subject is dialled at the configured host only.
//
// It fails closed without an instance authority: an empty DID matches no
// instance removal or account restriction, so hidden content would be polled.
//
// Comments are found top-down: the recursion starts at every eligible post
// (not limited by lookback, since an old post can carry new comments) and
// follows parent_uri through comments, so only hosted threads are walked. A
// comment reaches an eligible post this way exactly when its parent chain,
// walked upward, does. Deleted or removed intermediate comments are still
// traversed; only the selected comment itself is filtered.
func (r *BridgedVotesRepository) SelectHostedCandidates(ctx context.Context, lookback time.Duration, limit int) ([]string, error) {
	if r.instanceDID == "" {
		return nil, errors.New("failed to select hosted community vote candidates: no instance authority DID configured")
	}

	// $1 is the lookback in seconds, $2 the instance authority DID, $3 the limit.
	visibleJoin, visibleWhere := visiblePostsPredicate(anonymousViewerSQL, "$2")
	eligibleRootPost := `
			JOIN communities co ON co.did = p.community_did` + visibleJoin + `
			WHERE co.pds_refresh_token_encrypted IS NOT NULL
				AND co.visibility = 'public'
				AND p.deleted_at IS NULL
				AND ` + visibleWhere

	query := `
		WITH RECURSIVE eligible_post AS MATERIALIZED (
			SELECT p.uri, p.bridged_polled_at, p.created_at
			FROM posts p` + eligibleRootPost + `
		), thread_comment (uri, bridged_polled_at, created_at, deleted_at) AS (
			SELECT reply.uri, reply.bridged_polled_at, reply.created_at, reply.deleted_at
			FROM eligible_post
			JOIN comments reply ON reply.parent_uri = eligible_post.uri
			UNION
			SELECT reply.uri, reply.bridged_polled_at, reply.created_at, reply.deleted_at
			FROM thread_comment
			JOIN comments reply ON reply.parent_uri = thread_comment.uri
		)
		SELECT uri
		FROM (
			SELECT eligible_post.uri, eligible_post.bridged_polled_at, eligible_post.created_at
			FROM eligible_post
			WHERE eligible_post.created_at > NOW() - make_interval(secs => $1)

			UNION ALL

			SELECT c.uri, c.bridged_polled_at, c.created_at
			FROM thread_comment c
			WHERE c.deleted_at IS NULL
				AND c.created_at > NOW() - make_interval(secs => $1)
				AND NOT EXISTS (
					SELECT 1 FROM moderation_decisions comment_removal
					WHERE comment_removal.subject_uri = c.uri
						AND comment_removal.kind = 'removal' AND comment_removal.active
				)
		) AS candidates
		ORDER BY bridged_polled_at ASC NULLS FIRST, created_at ASC, uri ASC
		LIMIT $3
	`

	rows, err := r.db.QueryContext(ctx, query, lookback.Seconds(), r.instanceDID, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to select hosted community vote candidates: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("failed to close hosted community vote candidate rows", "error", closeErr)
		}
	}()

	uris := make([]string, 0)
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			return nil, fmt.Errorf("failed to scan hosted community vote candidate: %w", err)
		}
		uris = append(uris, uri)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating hosted community vote candidates: %w", err)
	}

	return uris, nil
}

// Pair each accepted origin spelling with its own handle zone for SQL unnest.
func bridgedVoteAuthorZones(hosts []string) (origins, domains []string, err error) {
	for _, raw := range hosts {
		host := bridgedvotes.NormalizeHost(raw)
		u, err := url.Parse(host)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to parse vote author host: %w", err)
		}
		// Like Jetstream, single-label hosts use their own suffix. IPs have no zone.
		hostname := u.Hostname()
		domain, err := publicsuffix.EffectiveTLDPlusOne(hostname)
		if hostname != "" && !strings.ContainsAny(hostname, ".:") {
			domain = hostname
		} else if err != nil || net.ParseIP(hostname) != nil {
			continue
		}
		origins = append(origins, host)
		domains = append(domains, domain)
		if u.Port() == "" {
			port := ":443"
			if u.Scheme == "http" {
				port = ":80"
			}
			origins = append(origins, host+port)
			domains = append(domains, domain)
		}
	}
	return origins, domains, nil
}

// SelectCandidates prioritizes known native authors, whose votes cannot arrive
// via bridge record stamps. All stored spellings belong to one poller share.
func (r *BridgedVotesRepository) SelectCandidates(ctx context.Context, storedHosts []string, lookback time.Duration, limit int) ([]bridgedvotes.Candidate, error) {
	if len(storedHosts) == 0 || limit == 0 {
		return []bridgedvotes.Candidate{}, nil
	}
	const reconciliationCap = 250
	authorHosts := r.authorHosts
	if len(authorHosts) == 0 {
		authorHosts = storedHosts[:1]
	}
	origins, domains, err := bridgedVoteAuthorZones(authorHosts)
	if err != nil {
		return nil, err
	}

	// Exact pds_url equality is deliberate here. The poller normalizes operator
	// config, matches it to stored community values, then passes those exact stored
	// strings back so this persistence layer never turns an untrusted URL into a dial
	// target.
	//
	// Comments carry no community column, so their community and PDS must be inherited
	// from an indexed root post. The inner join and root soft-delete gate also prevent a
	// dangling comment or a comment on removed content from entering the poll rotation.
	//
	// Limit each reconciliation arm so PostgreSQL can stop early on each poll
	// index. The merged top N can only contain rows in either arm's first N.
	// Native lookups use ANY(array) to allow scans by author index instead.
	query := `
		WITH native_author AS MATERIALIZED (
			SELECT did FROM users
			WHERE lower(btrim(handle)) NOT IN ('', 'handle.invalid')
				AND lower(btrim(pds_url)) ~ '^https?://([a-z0-9.-]+|\[[0-9a-f:.]+\])(:[0-9]+)?([/?#]|$)'
				AND NOT EXISTS (
					SELECT 1 FROM unnest($4::text[], $5::text[]) AS bridge(origin, zone)
					WHERE substring(lower(btrim(pds_url)) FROM '^https?://[^/?#]+') = bridge.origin
					AND (
						(strpos(bridge.zone, '.') > 0 AND lower(btrim(handle)) = bridge.zone)
						OR (right(lower(btrim(handle)), length(bridge.zone) + 1) = '.' || bridge.zone
							AND btrim(handle) NOT LIKE '.%' AND btrim(handle) NOT LIKE '%..%')
					)
				)
		), eligible_posts AS NOT MATERIALIZED (
			SELECT p.uri, co.pds_url, p.bridged_polled_at, p.created_at, p.author_did
			FROM posts p
			JOIN communities co ON co.did = p.community_did
			WHERE co.pds_url = ANY($1)
				AND p.deleted_at IS NULL
		), eligible_comments AS NOT MATERIALIZED (
			SELECT c.uri, co.pds_url, c.bridged_polled_at, c.created_at, c.commenter_did AS author_did
			FROM comments c
			JOIN posts p ON p.uri = c.root_uri AND p.deleted_at IS NULL
			JOIN communities co ON co.did = p.community_did
			WHERE co.pds_url = ANY($1)
				AND c.deleted_at IS NULL
		), reconciliation AS (
			(
				SELECT * FROM eligible_posts
				WHERE created_at > NOW() - make_interval(secs => $2)
					AND author_did NOT IN (SELECT did FROM native_author)
				ORDER BY bridged_polled_at ASC NULLS FIRST, created_at, uri
				LIMIT $6
			)
			UNION ALL
			(
				SELECT * FROM eligible_comments
				WHERE created_at > NOW() - make_interval(secs => $2)
					AND author_did NOT IN (SELECT did FROM native_author)
				ORDER BY bridged_polled_at ASC NULLS FIRST, created_at, uri
				LIMIT $6
			)
			ORDER BY bridged_polled_at ASC NULLS FIRST, created_at, uri
			LIMIT $6
		), native AS (
			SELECT * FROM eligible_posts
			WHERE author_did = ANY(ARRAY(SELECT did FROM native_author))
			UNION ALL
			SELECT * FROM eligible_comments
			WHERE author_did = ANY(ARRAY(SELECT did FROM native_author))
			ORDER BY bridged_polled_at ASC NULLS FIRST, created_at, uri
			LIMIT $3::bigint - LEAST(
				CASE WHEN $3 = 1 THEN 0 ELSE GREATEST(1, $3 / 4) END,
				(SELECT count(*) FROM reconciliation)
			)
		)
		SELECT uri, pds_url, priority FROM (
			SELECT true AS priority, * FROM native
			UNION ALL
			SELECT false AS priority, * FROM reconciliation
		) candidates
		ORDER BY ($3 > 1 AND priority) DESC, bridged_polled_at ASC NULLS FIRST, created_at, uri
		LIMIT $3
	`

	rows, err := r.db.QueryContext(ctx, query, pq.Array(storedHosts), lookback.Seconds(), limit,
		pq.Array(origins), pq.Array(domains), min(limit, reconciliationCap))
	if err != nil {
		return nil, fmt.Errorf("failed to select bridged vote candidates: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("failed to close bridged vote candidate rows", "error", closeErr)
		}
	}()

	candidates := make([]bridgedvotes.Candidate, 0)
	for rows.Next() {
		var candidate bridgedvotes.Candidate
		if err := rows.Scan(&candidate.URI, &candidate.StoredPDSURL, &candidate.Native); err != nil {
			return nil, fmt.Errorf("failed to scan bridged vote candidate: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating bridged vote candidates: %w", err)
	}

	return candidates, nil
}

// DistinctCommunityPDSURLs implements bridgedvotes.Store: it lists the stored community PDS values eligible for trust matching.
func (r *BridgedVotesRepository) DistinctCommunityPDSURLs(ctx context.Context) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT DISTINCT pds_url
		FROM communities
		WHERE pds_url IS NOT NULL AND pds_url <> ''
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to list distinct community PDS URLs: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("failed to close community PDS URL rows", "error", closeErr)
		}
	}()

	urls := make([]string, 0)
	for rows.Next() {
		var pdsURL string
		if err := rows.Scan(&pdsURL); err != nil {
			return nil, fmt.Errorf("failed to scan community PDS URL: %w", err)
		}
		urls = append(urls, pdsURL)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating community PDS URLs: %w", err)
	}

	return urls, nil
}

// ApplyAggregate implements bridgedvotes.Store: it applies a non-regressing
// bridged tally and its upvote-group intent in one transaction. The subject
// lock precedes the group write and any recipient foreign-key check.
func (r *BridgedVotesRepository) ApplyAggregate(ctx context.Context, agg bridgedvotes.Aggregate) (bool, error) {
	if agg.AsOf.IsZero() {
		// The client never produces one (ParseAsOf rejects the zero time), so
		// this is a caller bug, and a silent success would let counts land
		// without the sampling instant the >= guard depends on.
		return false, fmt.Errorf("apply bridged vote aggregate to %q: %w", agg.URI, bridgedvotes.ErrMissingAsOf)
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin bridged vote aggregate transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			slog.Warn("failed to roll back bridged vote aggregate transaction", "error", rollbackErr)
		}
	}()

	// The subject lock precedes the group row and users FK, as in erasure
	// and native vote writes. The poller has no actor, so it takes no erasure
	// advisory lock.
	subject, found, err := lockBridgedAggregateSubject(ctx, tx, agg.URI)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}

	// Jetstream record stamps and this poller race through the same bridged columns.
	// Keeping the >= guard, count replacement, and score recomputation in one UPDATE
	// prevents a read-then-write race from letting an older aggregate overwrite a newer
	// one or recomputing score from counts that did not win the guard.
	//
	// The same UPDATE raises bridged_upvote_peak. bridged_upvote_count is inside
	// GREATEST because the record channel can write a count without raising the
	// peak, so the pre-update stored count is absorbed into the peak here.
	//
	// The guard truncates both sides to milliseconds. The bridge serializes the
	// aggregate channel's updatedAt to milliseconds and its record stamps to
	// microseconds, so the same sampling instant arrives here up to 999 µs
	// "older" than what the record channel stored. Comparing at the coarser
	// precision keeps an equal instant idempotent across both channels, which
	// is the contract; a genuinely older aggregate still loses.
	result, err := tx.ExecContext(ctx, `
			UPDATE `+subject.table+`
			SET bridged_upvote_count = $2,
				bridged_upvote_peak = GREATEST(bridged_upvote_peak, bridged_upvote_count, $2),
				bridged_downvote_count = $3,
				bridged_stats_as_of = $4,
				score = (upvote_count + $2) - (downvote_count + $3)
			WHERE uri = $1
				AND deleted_at IS NULL
				AND (bridged_stats_as_of IS NULL
					OR date_trunc('milliseconds', $4::timestamptz) >= date_trunc('milliseconds', bridged_stats_as_of))
		`, agg.URI, agg.Upvotes, agg.Downvotes, agg.AsOf)
	if err != nil {
		return false, fmt.Errorf("failed to apply bridged vote aggregate to %s: %w", subject.table, err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("failed to check bridged vote %s aggregate result: %w", subject.table, err)
	}
	if rowsAffected == 0 {
		// The record channel may already have applied a newer sample.
		slog.Debug("bridged vote aggregate matched no writable subject",
			"uri", agg.URI, "incoming_as_of", agg.AsOf)
		return false, nil
	}
	if r.notificationRepo != nil {
		intent, err := notifications.FanoutBridgedUpvoteChange(ctx, r.notificationRepo.LookupsTx(tx), r.bridgeHosts,
			notifications.BridgedUpvoteChange{
				SubjectURI: agg.URI, SubjectRootURI: subject.rootURI,
				PreviousUpvotes: subject.previousUpvotes, Upvotes: agg.Upvotes, PeakUpvotes: subject.peakUpvotes,
			})
		if err != nil {
			return false, fmt.Errorf("fan out bridged vote aggregate notifications: %w", err)
		}
		if err := r.notificationRepo.ApplyUpvoteGroupTx(ctx, tx, intent); err != nil {
			return false, fmt.Errorf("apply bridged vote aggregate upvote group: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit bridged vote aggregate transaction: %w", err)
	}
	return true, nil
}

type bridgedAggregateSubject struct {
	table           string
	rootURI         string
	previousUpvotes int
	peakUpvotes     int
}

// lockBridgedAggregateSubject reads the previous tally and peak under the
// subject row lock, trying posts before comments and excluding deleted subjects.
func lockBridgedAggregateSubject(ctx context.Context, tx *sql.Tx, uri string) (bridgedAggregateSubject, bool, error) {
	var subject bridgedAggregateSubject
	err := tx.QueryRowContext(ctx,
		`SELECT bridged_upvote_count, bridged_upvote_peak FROM posts WHERE uri = $1 AND deleted_at IS NULL FOR UPDATE`, uri).Scan(&subject.previousUpvotes, &subject.peakUpvotes)
	if err == nil {
		subject.table = "posts"
		return subject, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return bridgedAggregateSubject{}, false, fmt.Errorf("lock bridged vote aggregate subject in posts: %w", err)
	}
	err = tx.QueryRowContext(ctx,
		`SELECT bridged_upvote_count, bridged_upvote_peak, root_uri FROM comments WHERE uri = $1 AND deleted_at IS NULL FOR UPDATE`, uri).Scan(&subject.previousUpvotes, &subject.peakUpvotes, &subject.rootURI)
	if err == nil {
		subject.table = "comments"
		return subject, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return bridgedAggregateSubject{}, false, fmt.Errorf("lock bridged vote aggregate subject in comments: %w", err)
	}
	return bridgedAggregateSubject{}, false, nil
}

// MarkPolled implements bridgedvotes.Store: it advances rotation watermarks for every attempted subject.
func (r *BridgedVotesRepository) MarkPolled(ctx context.Context, uris []string) error {
	if len(uris) == 0 {
		return nil
	}

	// Every attempted candidate advances even when the bridge omitted it from its
	// response, otherwise permanently absent aggregates would monopolize the oldest
	// rotation slots. Unknown or concurrently removed URIs therefore deliberately
	// affect zero rows without turning the sweep into an error. Both tables move
	// in one transaction so a batch is never left half-advanced, with its posts
	// out of the oldest slot and its comments still in it.
	//
	// Lock order matches account erasure (postgresUserRepo.Delete): comments
	// before posts, each in URI order. Erasure locks every subject the account
	// voted or commented on, which includes the recent bridged subjects this
	// sweep marks, so the opposite order would deadlock and abort one side.
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin bridged vote mark transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			slog.Warn("failed to roll back bridged vote mark transaction", "error", rollbackErr)
		}
	}()

	if _, err := tx.ExecContext(ctx, `
		UPDATE comments
		SET bridged_polled_at = NOW()
		WHERE uri IN (
			SELECT uri FROM comments WHERE uri = ANY($1) ORDER BY uri FOR NO KEY UPDATE
		)
	`, pq.Array(uris)); err != nil {
		return fmt.Errorf("failed to mark bridged vote comments polled: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE posts
		SET bridged_polled_at = NOW()
		WHERE uri IN (
			SELECT uri FROM posts WHERE uri = ANY($1) ORDER BY uri FOR NO KEY UPDATE
		)
	`, pq.Array(uris)); err != nil {
		return fmt.Errorf("failed to mark bridged vote posts polled: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit bridged vote mark transaction: %w", err)
	}
	return nil
}
