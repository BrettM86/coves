package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"Coves/internal/atproto/embedblobs"
	"Coves/internal/core/emailverification"
	"Coves/internal/core/imageproxy"
	"Coves/internal/core/users"
	"Coves/internal/validation"

	"github.com/lib/pq"
)

type postgresUserRepo struct {
	db *sql.DB
}

// NewUserRepository creates a new PostgreSQL user repository
func NewUserRepository(db *sql.DB) users.UserRepository {
	return &postgresUserRepo{db: db}
}

// PromoteHydratedAuthor cannot insert a missing row. A profile is an account
// signal even without a verified replacement pair. Neither change should date
// the profile before the consumer has actually applied it.
func (r *postgresUserRepo) PromoteHydratedAuthor(ctx context.Context, did, handle, pdsURL string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin author promotion: %w", err)
	}
	defer tx.Rollback()
	a, err := lockAccount(ctx, tx, did, false)
	if err != nil {
		return err
	}
	if a.Erased {
		return users.ErrLifetimeChanged
	}
	if a.stale || !a.observed {
		handle = ""
	}
	if handle != "" {
		if err := a.accept(ctx, tx, handle, pdsURL, true, true); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE users SET index_source = 'account',
		handle = CASE WHEN $2 = '' THEN handle ELSE $2 END,
		pds_url = CASE WHEN $2 = '' THEN pds_url ELSE $3 END
		WHERE did = $1 AND ($2 <> '' OR index_source = 'author_hydration')`, did, handle, pdsURL)
	if err != nil {
		if strings.Contains(err.Error(), "users_handle_key") {
			return users.ErrHandleAlreadyTaken
		}
		return fmt.Errorf("promote author: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count promoted authors: %w", err)
	}
	if handle != "" && n != 1 {
		return fmt.Errorf("project verified promotion: expected one user, updated %d", n)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit author promotion: %w", err)
	}
	return nil
}

// Create inserts a new user into the users table.
//
// IT LEAVES ANY MIGRATION-036 ERASURE MARKER STANDING. Un-erasing an account
// re-opens ingestion for content the AppView was asked to forget, so it is a
// decision a caller states — ReinstateAccount, in deleted_account_repo.go — and
// not something reachable by anything able to cause a row to be written.
//
// What that leaves is a state which reads oddly and is correct: a users row for
// a DID that still has a marker, whose content the ingestion gate goes on
// dropping, exactly as the erasure promised.
func (r *postgresUserRepo) Create(ctx context.Context, user *users.User) (*users.User, error) {
	source := user.IndexSource
	if source == "" {
		source = users.IndexSourceAccount
	}
	query := `
		INSERT INTO users (did, handle, pds_url, index_source)
		VALUES ($1, $2, $3, $4)
		RETURNING did, handle, pds_url, created_at, updated_at, origin, origin_username, origin_url, origin_software, index_source`

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to start user create transaction: %w", err)
	}
	defer tx.Rollback()
	a, err := lockAccount(ctx, tx, user.DID, false)
	if err != nil {
		return nil, err
	}
	if a.observed {
		if a.stale {
			if users.RequiresAccountIdentity(ctx) || a.Handle == "" || (!a.HasUser && !a.Paired) {
				return nil, users.ErrIdentityChanged
			}
			user.Handle, user.PDSURL = a.Handle, a.endpoint
		} else if err := a.accept(ctx, tx, user.Handle, user.PDSURL, true, true); err != nil {
			return nil, err
		}
		query = `INSERT INTO users(did,handle,pds_url,index_source) VALUES($1,$2,$3,$4)
		 ON CONFLICT(did) DO UPDATE SET handle=excluded.handle,pds_url=excluded.pds_url,
		 index_source=CASE WHEN users.index_source='account' THEN users.index_source ELSE excluded.index_source END,
		 updated_at=CASE WHEN (users.handle,users.pds_url) IS DISTINCT FROM (excluded.handle,excluded.pds_url) THEN now() ELSE users.updated_at END
		 RETURNING ` + accountColumns
		// The service uses the returned profile to decide whether to backfill.
		accepted, err := scanAccount(tx.QueryRowContext(ctx, query, user.DID, user.Handle, user.PDSURL, source))
		if err != nil {
			if strings.Contains(err.Error(), "users_handle_key") {
				return nil, users.ErrHandleAlreadyTaken
			}
			return nil, fmt.Errorf("project accepted account: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit account projection: %w", err)
		}
		return accepted, nil
	}

	// An account indexing a DID first seen only as an author makes the row an
	// account row. The upgrade never runs the other way: author hydration of a
	// DID already indexed as an account leaves the row as it is.
	if source == users.IndexSourceAccount {
		result, err := tx.ExecContext(ctx, `
			UPDATE users SET index_source = 'account'
			WHERE did = $1 AND index_source = 'author_hydration'
		`, user.DID)
		if err != nil {
			return nil, fmt.Errorf("failed to upgrade hydrated author row to an account: %w", err)
		}
		upgraded, err := result.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("failed to read hydrated author upgrade result: %w", err)
		}
		if upgraded > 0 {
			if err := tx.Commit(); err != nil {
				return nil, fmt.Errorf("failed to commit user create transaction: %w", err)
			}
			// The upgrade committed; the sentinel routes the caller into its existing-row read.
			return nil, users.ErrUserAlreadyExists
		}
	}

	if !a.Erased && !a.HasUser {
		if err := a.accept(ctx, tx, user.Handle, user.PDSURL, false, true); err != nil {
			return nil, err
		}
	}
	var origin, originUsername, originURL, originSoftware sql.NullString
	err = tx.QueryRowContext(ctx, query, user.DID, user.Handle, user.PDSURL, source).
		Scan(&user.DID, &user.Handle, &user.PDSURL, &user.CreatedAt, &user.UpdatedAt,
			&origin, &originUsername, &originURL, &originSoftware, &user.IndexSource)
	if err != nil {
		// Check for unique constraint violations
		if strings.Contains(err.Error(), "duplicate key") {
			if strings.Contains(err.Error(), "users_pkey") {
				return nil, users.ErrUserAlreadyExists
			}
			if strings.Contains(err.Error(), "users_handle_key") {
				return nil, users.ErrHandleAlreadyTaken
			}
		}
		return nil, fmt.Errorf("failed to create user: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit user create transaction: %w", err)
	}

	user.Origin, user.OriginUsername, user.OriginURL, user.OriginSoftware =
		origin.String, originUsername.String, originURL.String, originSoftware.String
	return user, nil
}

const (
	botBadgeSQL    = `users.origin_bot OR EXISTS(SELECT 1 FROM aggregators ag WHERE ag.did = users.did)`
	accountColumns = userUpdateReturnColumns + `, terms_version, terms_accepted_at, ` + botBadgeSQL
)

// GetByDID retrieves a user by their DID
func (r *postgresUserRepo) GetByDID(ctx context.Context, did string) (*users.User, error) {
	return scanAccount(r.db.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM users WHERE did=$1`, did))
}

func scanAccount(row *sql.Row) (*users.User, error) {
	user := &users.User{}
	var displayName, description, avatarCID, bannerCID, origin, originUsername, originURL, originSoftware, termsVersion sql.NullString
	var termsAcceptedAt sql.NullTime
	err := row.Scan(&user.DID, &user.Handle, &user.PDSURL, &user.CreatedAt, &user.UpdatedAt,
		&displayName, &description, &avatarCID, &bannerCID, &origin, &originUsername, &originURL, &originSoftware, &user.IndexSource,
		&termsVersion, &termsAcceptedAt, &user.Aggregator)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, users.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get user by DID: %w", err)
	}

	user.TermsVersion = termsVersion.String
	if termsAcceptedAt.Valid {
		acceptedAt := termsAcceptedAt.Time
		user.TermsAcceptedAt = &acceptedAt
	}
	user.DisplayName = displayName.String
	user.Description = description.String
	user.AvatarCID = avatarCID.String
	user.BannerCID = bannerCID.String
	user.Origin, user.OriginUsername, user.OriginURL, user.OriginSoftware =
		origin.String, originUsername.String, originURL.String, originSoftware.String

	return user, nil
}

// GetByHandle retrieves a user by their handle
func (r *postgresUserRepo) GetByHandle(ctx context.Context, handle string) (*users.User, error) {
	user := &users.User{}
	query := `SELECT did, handle, pds_url, created_at, updated_at, display_name, description, avatar_cid, banner_cid, origin, origin_username, origin_url, origin_software, index_source FROM users WHERE handle = $1`

	var displayName, description, avatarCID, bannerCID, origin, originUsername, originURL, originSoftware sql.NullString
	err := r.db.QueryRowContext(ctx, query, handle).
		Scan(&user.DID, &user.Handle, &user.PDSURL, &user.CreatedAt, &user.UpdatedAt,
			&displayName, &description, &avatarCID, &bannerCID, &origin, &originUsername, &originURL, &originSoftware, &user.IndexSource)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, users.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get user by handle: %w", err)
	}

	user.DisplayName = displayName.String
	user.Description = description.String
	user.AvatarCID = avatarCID.String
	user.BannerCID = bannerCID.String
	user.Origin, user.OriginUsername, user.OriginURL, user.OriginSoftware =
		origin.String, originUsername.String, originURL.String, originSoftware.String

	return user, nil
}

// GetDIDByOriginUsername resolves a bridged user's name@host address against
// the stored (origin_username, origin) pair.
//
// The pair is NOT unique: two bridged rows can carry it (or differ only in the
// username's case), so the lookup refuses rather than picks. An exact username
// match decides first; only when none exists does a case-insensitive match
// decide. More than one row at the deciding step is ErrAmbiguousUser, none at
// either step is ErrUserNotFound. The origin is compared in its normalised
// (lower-case) form, which is how it is stored. Both queries keep
// `origin IS NOT NULL` so the partial indexes from migration 059 serve them.
func (r *postgresUserRepo) GetDIDByOriginUsername(ctx context.Context, username, origin string) (string, error) {
	if username == "" {
		return "", users.ErrUserNotFound
	}
	normalizedOrigin, err := validation.NormalizeDomain(origin)
	if err != nil {
		return "", users.ErrUserNotFound
	}

	matches, err := r.queryOriginUsernameDIDs(ctx, `
		SELECT did FROM users
		WHERE origin_username = $1 AND origin = $2 AND origin IS NOT NULL
		LIMIT 2`, username, normalizedOrigin)
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		matches, err = r.queryOriginUsernameDIDs(ctx, `
			SELECT did FROM users
			WHERE lower(origin_username) = lower($1) AND origin = $2 AND origin IS NOT NULL
			LIMIT 2`, username, normalizedOrigin)
		if err != nil {
			return "", err
		}
	}

	switch len(matches) {
	case 0:
		return "", users.ErrUserNotFound
	case 1:
		return matches[0], nil
	default:
		return "", users.ErrAmbiguousUser
	}
}

// queryOriginUsernameDIDs runs one GetDIDByOriginUsername step and returns at
// most the two DIDs its LIMIT allows.
func (r *postgresUserRepo) queryOriginUsernameDIDs(ctx context.Context, query, username, origin string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, query, username, origin)
	if err != nil {
		return nil, fmt.Errorf("failed to get user DID by origin username: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var dids []string
	for rows.Next() {
		var did string
		if err := rows.Scan(&did); err != nil {
			return nil, fmt.Errorf("failed to scan user DID: %w", err)
		}
		dids = append(dids, did)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating user DIDs: %w", err)
	}
	return dids, nil
}

// UpdateHandle updates the handle for a user with the given DID
func (r *postgresUserRepo) UpdateHandle(ctx context.Context, did, newHandle string) (*users.User, error) {
	return r.updateReturningUser(ctx, did, newHandle, "")
}

// UpdateVerifiedIdentity sets the handle and PDS URL for a user with the given
// DID in one UPDATE, with UpdateHandle's ErrUserNotFound and
// ErrHandleAlreadyTaken mapping.
func (r *postgresUserRepo) UpdateVerifiedIdentity(ctx context.Context, did, handle, pdsURL string) (*users.User, error) {
	return r.updateReturningUser(ctx, did, handle, pdsURL)
}

// userUpdateReturnColumns is the RETURNING list updateReturningUser scans.
const userUpdateReturnColumns = `did, handle, pds_url, created_at, updated_at, display_name, description, avatar_cid, banner_cid, origin, origin_username, origin_url, origin_software, index_source`

// updateReturningUser runs a single-row users UPDATE that returns
// userUpdateReturnColumns. No row is ErrUserNotFound; a users_handle_key
// violation is ErrHandleAlreadyTaken.
func (r *postgresUserRepo) updateReturningUser(ctx context.Context, did, handle, endpoint string) (*users.User, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("start identity update: %w", err)
	}
	defer tx.Rollback()
	a, err := lockAccount(ctx, tx, did, false)
	if err != nil {
		return nil, err
	}
	paired := endpoint != ""
	if !paired {
		endpoint = a.endpoint
	}
	if err := a.accept(ctx, tx, handle, endpoint, paired, a.HasUser); err != nil {
		return nil, err
	}
	// An event can finish before account creation. It may establish the
	// pair, but cannot create a user or take another user's handle.
	if a.observed && !a.HasUser && paired {
		var taken bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM users WHERE handle=$1)`, handle).Scan(&taken); err != nil {
			return nil, fmt.Errorf("check account handle: %w", err)
		}
		if taken {
			return nil, users.ErrHandleAlreadyTaken
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit pre-account identity: %w", err)
		}
		return nil, nil
	}
	query := `UPDATE users SET handle=$2, pds_url=COALESCE(NULLIF($3,''),pds_url),
	 updated_at=CASE WHEN handle=$2 AND pds_url=$3 THEN updated_at ELSE NOW() END
	 WHERE did=$1 RETURNING ` + userUpdateReturnColumns
	user := &users.User{}
	var displayName, description, avatarCID, bannerCID, origin, originUsername, originURL, originSoftware sql.NullString
	err = tx.QueryRowContext(ctx, query, did, handle, endpoint).
		Scan(&user.DID, &user.Handle, &user.PDSURL, &user.CreatedAt, &user.UpdatedAt,
			&displayName, &description, &avatarCID, &bannerCID, &origin, &originUsername, &originURL, &originSoftware, &user.IndexSource)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, users.ErrUserNotFound
	}
	if err != nil {
		// Check for unique constraint violation on handle
		if strings.Contains(err.Error(), "duplicate key") && strings.Contains(err.Error(), "users_handle_key") {
			return nil, users.ErrHandleAlreadyTaken
		}
		return nil, fmt.Errorf("failed to update handle: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit identity update: %w", err)
	}

	user.DisplayName = displayName.String
	user.Description = description.String
	user.AvatarCID = avatarCID.String
	user.BannerCID = bannerCID.String
	user.Origin, user.OriginUsername, user.OriginURL, user.OriginSoftware =
		origin.String, originUsername.String, originURL.String, originSoftware.String

	return user, nil
}

const MaxBatchSize = 1000

// GetByDIDs retrieves multiple users by their DIDs in a single query
// Returns a map of DID -> User for efficient lookups
// Missing users are not included in the result map (no error for missing users)
func (r *postgresUserRepo) GetByDIDs(ctx context.Context, dids []string) (map[string]*users.User, error) {
	if len(dids) == 0 {
		return make(map[string]*users.User), nil
	}

	// Validate batch size to prevent excessive memory usage and query timeouts
	if len(dids) > MaxBatchSize {
		return nil, fmt.Errorf("batch size %d exceeds maximum %d", len(dids), MaxBatchSize)
	}

	// Validate DID format to prevent SQL injection and malformed queries
	// All atProto DIDs must start with "did:" prefix
	for _, did := range dids {
		if !strings.HasPrefix(did, "did:") {
			return nil, fmt.Errorf("invalid DID format: %s", did)
		}
	}

	// Build parameterized query with IN clause
	// Use ANY($1) for PostgreSQL array support with pq.Array() for type conversion
	query := `SELECT ` + userUpdateReturnColumns + `, ` + botBadgeSQL + ` FROM users WHERE did = ANY($1)`

	rows, err := r.db.QueryContext(ctx, query, pq.Array(dids))
	if err != nil {
		return nil, fmt.Errorf("failed to query users by DIDs: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("failed to close rows", slog.String("error", closeErr.Error()))
		}
	}()

	// Build map of results
	result := make(map[string]*users.User, len(dids))
	for rows.Next() {
		user := &users.User{}
		var displayName, description, avatarCID, bannerCID, origin, originUsername, originURL, originSoftware sql.NullString
		err := rows.Scan(&user.DID, &user.Handle, &user.PDSURL, &user.CreatedAt, &user.UpdatedAt,
			&displayName, &description, &avatarCID, &bannerCID, &origin, &originUsername, &originURL, &originSoftware, &user.IndexSource, &user.Aggregator)
		if err != nil {
			return nil, fmt.Errorf("failed to scan user row: %w", err)
		}
		user.DisplayName = displayName.String
		user.Description = description.String
		user.AvatarCID = avatarCID.String
		user.BannerCID = bannerCID.String
		user.Origin, user.OriginUsername, user.OriginURL, user.OriginSoftware =
			origin.String, originUsername.String, originURL.String, originSoftware.String
		result[user.DID] = user
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating user rows: %w", err)
	}

	return result, nil
}

// anonymousProfileViewer is the viewer bound into the profile's post_count.
//
// A profile's stats are a PUBLIC surface — the same numbers go to every caller,
// so there is no viewer to thread and the author self-view branches must not
// fire. Naming it rather than passing a bare "" at the call site is the point:
// an empty string in an argument list reads like an oversight, and this one is a
// decision.
const anonymousProfileViewer = ""

// GetProfileStats retrieves aggregated statistics for a user profile
// This performs a single query with scalar subqueries for efficiency
func (r *postgresUserRepo) GetProfileStats(ctx context.Context, did string) (*users.ProfileStats, error) {
	// Validate DID format
	if !strings.HasPrefix(did, "did:") {
		return nil, fmt.Errorf("invalid DID format: %s", did)
	}

	// Note: reputation sums ALL memberships (including banned) intentionally.
	// Reputation represents historical contributions, while membership_count
	// reflects current active community access. A banned user keeps their
	// earned reputation but loses the membership count.
	//
	// post_count counts VISIBLE posts only: a profile advertising posts no reader
	// can reach is a side channel onto non-accepted content (docs/POSTS.md §6.2). It runs
	// the read-path admission predicate (admittedPostsPredicate) rather than a copy
	// of it — an earlier revision inlined the rule here, and a reviewer showed three
	// mutations of that copy (dropping the collection check, the pinned-CID
	// equality, or the community half of the join key) that no test could catch,
	// because a count nobody cross-checks against a feed is unfalsifiable — plus
	// visiblePostsPredicate's active-removal exclusion. $2 is bound to the empty
	// viewer, which is exactly what makes this the PUBLIC count: the author
	// self-view branches turn on `p.author_did = $2`, and no DID is "".
	//
	// comment_count counts exactly what actor.getComments lists
	// (ListByCommenterWithCursor): the actor's undeleted comments, minus any
	// comment that is itself under an active instance removal or whose root is.
	// The exclusion is the same `IN (c.uri, c.root_uri)` predicate that query
	// runs, so the profile's headline number and the list it renders cannot
	// disagree. It does NOT follow the root's community admission state: a
	// comment under a pending or community-removed root is still the actor's own
	// public speech and is listed and counted. Only instance removals, which hide
	// the root from everyone, take its comments out of both.
	//
	// Neither count applies the account restriction (accountRestrictedSQL), which
	// is why post_count does not run visiblePostsPredicate itself: the restricted
	// account's own profile keeps its real counts, and the user service's
	// GetProfileForViewer zeroes every other viewer's (suspendedProfile).
	visJoin, visWhere := admittedPostsPredicate("$2")
	query := `
		SELECT
			(SELECT COUNT(*) FROM posts p` + visJoin + `
				WHERE p.author_did = $1 AND p.deleted_at IS NULL AND ` + visWhere + `
					AND NOT EXISTS (
						SELECT 1 FROM moderation_decisions d
						WHERE d.subject_uri = p.uri AND d.kind = 'removal' AND d.active
					)) as post_count,
			(SELECT COUNT(*) FROM comments c
				WHERE c.commenter_did = $1 AND c.deleted_at IS NULL AND c.hide_reason IS DISTINCT FROM 'account_ban'
					AND NOT EXISTS (
						SELECT 1 FROM moderation_decisions d
						WHERE d.subject_uri IN (c.uri, c.root_uri) AND d.kind = 'removal' AND d.active
					)) as comment_count,
			(SELECT COUNT(*) FROM community_subscriptions WHERE user_did = $1) as community_count,
			(SELECT COUNT(*) FROM community_memberships WHERE user_did = $1) as membership_count,
			(SELECT COALESCE(SUM(reputation_score), 0) FROM community_memberships WHERE user_did = $1) as reputation
	`

	stats := &users.ProfileStats{}
	err := r.db.QueryRowContext(ctx, query, did, anonymousProfileViewer).Scan(
		&stats.PostCount,
		&stats.CommentCount,
		&stats.CommunityCount,
		&stats.MembershipCount,
		&stats.Reputation,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get profile stats: %w", err)
	}

	return stats, nil
}

// Delete removes a user and all associated data from the AppView database.
// This performs a cascading delete across all tables that reference the user's DID.
// The operation is atomic - either all data is deleted or none.
//
// This ONLY deletes AppView indexed data, NOT the user's atProto identity on their PDS.
func (r *postgresUserRepo) Delete(ctx context.Context, did string) error {
	// Validate DID format
	if !strings.HasPrefix(did, "did:") {
		return &users.InvalidDIDError{DID: did, Reason: "must start with 'did:'"}
	}

	// Start transaction for atomic deletion
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("failed to start transaction for did=%s: %w", did, err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && err != sql.ErrTxDone {
			slog.Error("failed to rollback transaction",
				slog.String("did", did),
				slog.String("error", err.Error()),
			)
		}
	}()

	// Notification fan-out takes the shared erasure lock for actor_did before
	// checking deleted_accounts, since actors have no foreign key. Taking the
	// exclusive lock before the marker means fan-out either finishes before
	// erasure starts or sees the marker. Profile updates (UpdateProfile) also
	// take the shared lock before writing users or blob_references, so they
	// wait for the whole erasure rather than interleave with steps 10a-13.
	account, err := lockAccount(ctx, tx, did, true)
	if err != nil {
		return err
	}

	// 0. Record the erasure marker (migration 036).
	//
	// It is the first write after the lock and inside this transaction, both
	// deliberately. Inside, because a marker that survived a rolled-back deletion would name an
	// account that still exists — and the ingestion gate reads this table, so
	// that account's future posts would be dropped forever with no row
	// anywhere explaining it. First, because every statement below erases
	// content, and the marker is what stops the firehose putting it back: a
	// redriven post event or a replayed acceptance for this DID arrives long
	// after the sweep, and without a marker the consumer cannot tell an erased
	// account from a federated author it has simply never indexed (§5.3).
	//
	// deleted_rev is left NULL: an AppView-initiated deletion is a local
	// administrative act, not a repo commit, so there is no revision to record
	// and inventing one would put a fabricated watermark where real
	// comparisons happen. A re-delete refreshes the timestamp rather than
	// erroring, so the sweep stays idempotent.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO deleted_accounts (did, deleted_at) VALUES ($1, NOW())
		ON CONFLICT (did) DO UPDATE SET deleted_at = NOW()
	`, did); err != nil {
		return fmt.Errorf("failed to record deletion marker for did=%s: %w", did, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM account_identities WHERE did=$1`, did); err != nil {
		return fmt.Errorf("erase account evidence: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM account_discoveries WHERE did=$1`, did); err != nil {
		return fmt.Errorf("erase pending discoveries: %w", err)
	}

	// Delete in correct order to avoid foreign key violations
	// Tables without FK constraints on user_did are deleted first

	// 0a. Delete the private saves authorization rows (migration 135),
	// before the OAuth sessions and in the saves store's lock order (fences,
	// authorizations, their requests and grants, then the ordinary session),
	// so a callback, activation or cleanup holding them finishes first
	// instead of deadlocking with this transaction. Pending requests go by
	// account, or by authorization for any stored without one.
	for _, statement := range []struct{ query, what string }{
		// Snapshot the authorizations only after any in-flight activation commits.
		{`SELECT 1 FROM saves_enrollment_fences WHERE owner_did=$1 FOR UPDATE`, "saves enrollment locks"},
		{`WITH removed AS (DELETE FROM saves_enrollment_fences WHERE owner_did = $1 RETURNING *)
			INSERT INTO saves_erasures(owner_did, origin, incarnation, generation)
			SELECT owner_did, origin, incarnation, generation FROM removed f WHERE EXISTS (
				SELECT 1 FROM saves_authorizations a WHERE a.owner_did=f.owner_did AND a.origin=f.origin
				AND a.generation=f.generation AND (a.phase='active' OR a.lost_at IS NOT NULL))`, "saves_enrollment_fences"},
		{`DELETE FROM saves_session_fences WHERE owner_did = $1`, "saves_session_fences"},
		{`WITH removed AS (DELETE FROM saves_authorizations WHERE owner_did = $1 RETURNING state)
			DELETE FROM saves_auth_requests WHERE did = $1 OR state IN (SELECT state FROM removed)`, "saves_authorizations"},
		{`DELETE FROM saves_grant_sessions WHERE did = $1`, "saves_grant_sessions"},
	} {
		if _, err := tx.ExecContext(ctx, statement.query, did); err != nil {
			return fmt.Errorf("failed to delete %s for did=%s: %w", statement.what, did, err)
		}
	}

	// 1. Delete OAuth sessions (explicit DELETE)
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_sessions WHERE did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete oauth_sessions for did=%s: %w", did, err)
	}

	// 2. Delete OAuth requests (explicit DELETE)
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_requests WHERE did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete oauth_requests for did=%s: %w", did, err)
	}

	// 2a. Delete Coves email verification state (migration 114)
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_verifications WHERE did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete user_verifications for did=%s: %w", did, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM email_verification_codes WHERE did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete email_verification_codes for did=%s: %w", did, err)
	}

	// 3. Delete community subscriptions (explicit DELETE)
	//
	// The subscriber-count trigger updates one communities row per deleted
	// subscription, so this transaction ends up holding a row lock on every
	// community the account subscribed to. Two deletions of accounts that
	// share communities, or a deletion racing a subscribe on a busy
	// community, would otherwise acquire those rows in heap order and could
	// deadlock. Taking the locks up front in DID order serializes them.
	if _, err := tx.ExecContext(ctx, `
		SELECT 1 FROM communities
		WHERE did IN (SELECT community_did FROM community_subscriptions WHERE user_did = $1)
		ORDER BY did
		FOR NO KEY UPDATE`, did); err != nil {
		return fmt.Errorf("failed to lock subscribed communities for did=%s: %w", did, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_subscriptions WHERE user_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community_subscriptions for did=%s: %w", did, err)
	}

	// 4. Delete community memberships (explicit DELETE)
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_memberships WHERE user_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community_memberships for did=%s: %w", did, err)
	}

	// 5. Delete community blocks (explicit DELETE)
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_blocks WHERE user_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community_blocks for did=%s: %w", did, err)
	}

	// 6. Delete user blocks (both directions - blocks they created AND blocks against them)
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_blocks WHERE blocker_did = $1 OR blocked_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete user_blocks for did=%s: %w", did, err)
	}

	// 7a. Capture what this account's comments and live votes counted into, so
	// those counts can be rebuilt after the hard deletes below.
	commentRootURIs, err := queryStringColumn(ctx, tx,
		`SELECT DISTINCT root_uri FROM comments WHERE commenter_did = $1`, did)
	if err != nil {
		return fmt.Errorf("failed to collect comment root URIs for did=%s: %w", did, err)
	}
	commentParentURIs, err := queryStringColumn(ctx, tx,
		`SELECT DISTINCT parent_uri FROM comments WHERE commenter_did = $1`, did)
	if err != nil {
		return fmt.Errorf("failed to collect comment parent URIs for did=%s: %w", did, err)
	}
	voteSubjectURIs, err := queryStringColumn(ctx, tx,
		`SELECT DISTINCT subject_uri FROM votes WHERE voter_did = $1 AND deleted_at IS NULL`, did)
	if err != nil {
		return fmt.Errorf("failed to collect vote subject URIs for did=%s: %w", did, err)
	}

	// 7b. Lock every post and comment row this erasure will write: the
	// recount subjects and the account's own posts and comments, which steps 7
	// and 10 delete. Comments are locked before posts and each in URI order.
	// The comment consumer also locks comments before posts (parent comment,
	// then root post), BridgedVotesRepository.MarkPolled takes the same order,
	// and no earlier step here locks a post or comment row. Two erasures of accounts that voted on or replied to each
	// other's content therefore acquire their shared rows in one order and
	// cannot deadlock with each other.
	//
	// The lock is also what keeps the recounts in 8a correct. A vote or
	// comment writer that has updated a subject's counts holds that row until
	// it commits. Each recount is a separate READ COMMITTED statement after
	// this wait, so its snapshot includes that writer's row; an UPDATE that
	// waited instead would re-apply a tally from its earlier snapshot and drop
	// the writer's vote or comment.
	affectedURIs := append(append(append([]string{}, voteSubjectURIs...), commentRootURIs...), commentParentURIs...)
	if _, err := tx.ExecContext(ctx, `
		SELECT 1 FROM comments WHERE uri = ANY($1) OR commenter_did = $2 ORDER BY uri FOR NO KEY UPDATE`,
		pq.Array(affectedURIs), did); err != nil {
		return fmt.Errorf("failed to lock erasure comments for did=%s: %w", did, err)
	}
	if _, err := tx.ExecContext(ctx, `
		SELECT 1 FROM posts WHERE uri = ANY($1) OR author_did = $2 ORDER BY uri FOR NO KEY UPDATE`,
		pq.Array(affectedURIs), did); err != nil {
		return fmt.Errorf("failed to lock erasure posts for did=%s: %w", did, err)
	}

	// 7. Delete comments (explicit DELETE)
	if _, err := tx.ExecContext(ctx, `DELETE FROM comments WHERE commenter_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete comments for did=%s: %w", did, err)
	}

	// 8. Delete votes (explicit DELETE - FK constraint removed in migration 014)
	if _, err := tx.ExecContext(ctx, `DELETE FROM votes WHERE voter_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete votes for did=%s: %w", did, err)
	}

	// 8a. Recount the subjects of the deleted comments and votes. Their rows
	// were locked in 7b, so each recount takes its snapshot after any vote or
	// comment writer that held them has committed.
	if len(voteSubjectURIs) > 0 {
		// Same shape as migration 040: live votes only, bridged terms kept.
		for _, table := range []string{"posts", "comments"} {
			if _, err := tx.ExecContext(ctx, `
				UPDATE `+table+` AS s
				SET upvote_count = tally.upvotes,
				    downvote_count = tally.downvotes,
				    score = tally.upvotes - tally.downvotes + s.bridged_upvote_count - s.bridged_downvote_count
				FROM (
					SELECT t.uri,
					       COUNT(v.uri) FILTER (WHERE v.direction = 'up')   AS upvotes,
					       COUNT(v.uri) FILTER (WHERE v.direction = 'down') AS downvotes
					FROM `+table+` t
					LEFT JOIN votes v ON v.subject_uri = t.uri AND v.deleted_at IS NULL AND v.hide_reason IS NULL
					WHERE t.uri = ANY($1)
					GROUP BY t.uri
				) AS tally
				WHERE s.uri = tally.uri`, pq.Array(voteSubjectURIs)); err != nil {
				return fmt.Errorf("failed to recount %s votes for did=%s: %w", table, did, err)
			}
		}
	}
	// comment_count and reply_count include soft-deleted comments, matching the
	// post and comment consumers' reconcile.
	if len(commentRootURIs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE posts AS p
			SET comment_count = (SELECT COUNT(*) FROM comments c WHERE c.root_uri = p.uri AND c.count_exclusion IS NULL)
			WHERE p.uri = ANY($1)`, pq.Array(commentRootURIs)); err != nil {
			return fmt.Errorf("failed to recount post comment counts for did=%s: %w", did, err)
		}
	}
	if len(commentParentURIs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE comments AS p
			SET reply_count = (SELECT COUNT(*) FROM comments c WHERE c.parent_uri = p.uri AND c.count_exclusion IS NULL)
			WHERE p.uri = ANY($1)`, pq.Array(commentParentURIs)); err != nil {
			return fmt.Errorf("failed to recount comment reply counts for did=%s: %w", did, err)
		}
	}

	// 9. Delete the admission rows for this author's posts.
	//
	// Author-owned post URIs live in the author's own repo — at://<did>/... —
	// so a prefix match on the DID reaches every subject, INCLUDING admissions
	// whose post is not indexed here: an acceptance can arrive before the post
	// it is about, which is exactly why community_post_admissions deliberately
	// carries no foreign key to posts (migration 034). A subquery against
	// posts would miss those rows, and nothing but this statement removes
	// them — left behind, they would be admissions about a deleted account.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM community_post_admissions
		WHERE starts_with(post_uri, 'at://' || $1 || '/')
	`, did); err != nil {
		return fmt.Errorf("failed to delete community_post_admissions for did=%s: %w", did, err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM community_post_removal_records
		WHERE starts_with(post_uri, 'at://' || $1 || '/')
	`, did); err != nil {
		return fmt.Errorf("failed to delete community_post_removal_records for did=%s: %w", did, err)
	}
	// Community contentLabel records on the author's posts and comments,
	// including legacy posts, whose URI authority is the community: those are
	// found by their indexed author, so this runs before step 10 deletes the
	// posts. The moderation actions and decisions they made are history and
	// are kept.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM community_content_label_records
		WHERE starts_with(subject_uri, 'at://' || $1 || '/')
		   OR subject_uri IN (SELECT uri FROM posts WHERE author_did = $1)
	`, did); err != nil {
		return fmt.Errorf("failed to delete community_content_label_records for did=%s: %w", did, err)
	}

	// Refused versions can exist without an indexed post.
	if _, err := tx.ExecContext(ctx, "DELETE FROM server_refused_post_versions WHERE starts_with(post_uri, 'at://' || $1 || '/')", did); err != nil {
		return fmt.Errorf("delete refused post versions: %w", err)
	}
	// 10. Delete posts (explicit DELETE - fk_author CASCADE removed in migration 034)
	if _, err := tx.ExecContext(ctx, `DELETE FROM posts WHERE author_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete posts for did=%s: %w", did, err)
	}

	// 10a. Delete every blob reference the account owns (posts, comments,
	// avatar, banner). After the posts delete, matching the consumer's lock
	// order: posts row, then blob_references. Profile updates write the users
	// row before their blob_references, the opposite order to steps 10a and
	// 13; the shared erasure lock they take first keeps them out of this window.
	// Lock references before purge rows, retaining inactive references as well.
	// Close the result set before issuing the upserts on this transaction.
	rows, err := tx.QueryContext(ctx, `SELECT blob_cid FROM blob_references
		WHERE owner_did = $1 ORDER BY blob_cid, subject_uri, kind FOR UPDATE`, did)
	if err != nil {
		return fmt.Errorf("query erasure image references: %w", err)
	}
	defer rows.Close()
	var purgeTargets []imageproxy.BlockedBlob
	seen := make(map[string]bool)
	for rows.Next() {
		var blobCID string
		if err := rows.Scan(&blobCID); err != nil {
			return fmt.Errorf("scan erasure image reference: %w", err)
		}
		canonicalCID, err := imageproxy.CanonicalCID(blobCID)
		if err != nil || canonicalCID != blobCID || seen[blobCID] {
			continue
		}
		seen[blobCID] = true
		purgeTargets = append(purgeTargets, imageproxy.BlockedBlob{OwnerDID: did, CID: blobCID})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate erasure image references: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close erasure image references: %w", err)
	}
	if err := (&moderationTransaction{tx: tx}).RecordCDNPurgeTargets(ctx, purgeTargets); err != nil {
		return fmt.Errorf("record erasure CDN purge targets: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM blob_references WHERE owner_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete blob_references for did=%s: %w", did, err)
	}

	// 11. Delete the modlog content snapshots of this author's removed posts
	// and comments; their moderation actions stay. This must follow the
	// comments and posts deletes: an in-flight removal holds a share lock on
	// the post or comment row until it commits its snapshot, so those deletes
	// wait for it, and this statement then sees the committed snapshot.
	if _, err := tx.ExecContext(ctx, `DELETE FROM moderation_content_snapshots WHERE author_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete moderation content snapshots for did=%s: %w", did, err)
	}
	// The author's classification results and jobs go too. A worker storing
	// a result takes the author's shared erasure lock first, so it either
	// commits before this erasure holds the exclusive lock (and the deletes
	// remove what it stored) or waits for this commit, then finds no job and
	// stores nothing.
	if _, err := tx.ExecContext(ctx, `DELETE FROM classification_results WHERE author_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete classification results for did=%s: %w", did, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM classification_jobs WHERE author_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete classification jobs for did=%s: %w", did, err)
	}

	// 12. Delete notifications for this recipient or actor after content deletes.
	// A notification consumer locks the recipient's content row (count/reply_count
	// UPDATE) before upserting the notification. Deleting notifications first
	// could hold the notification row it needs while waiting for the content row
	// it holds, causing a deadlock. Upvote groups this user voted into have a
	// NULL actor_did and are deliberately left in place; read-time rules hide
	// groups that lose their last voter.
	if _, err := tx.ExecContext(ctx, `DELETE FROM notifications WHERE recipient_did = $1 OR actor_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete notifications for did=%s: %w", did, err)
	}
	// Other recipients' ban notifications keep their reason and expiry but no
	// longer name the erased moderator. The expression is served by migration
	// 116's partial expression index; keep the two identical.
	if _, err := tx.ExecContext(ctx, `UPDATE notifications SET moderation_detail = moderation_detail - 'moderatorDid'
		WHERE moderation_detail->>'moderatorDid' = $1`, did); err != nil {
		return fmt.Errorf("failed to strip moderator from notifications for did=%s: %w", did, err)
	}
	// The split_part expression is served by migration 055's expression index;
	// keep the two identical.
	if _, err := tx.ExecContext(ctx, `DELETE FROM notification_public_post_withdrawals
		WHERE split_part(post_uri, '/', 3) = $1`, did); err != nil {
		return fmt.Errorf("failed to delete notification public post withdrawals for did=%s: %w", did, err)
	}

	// 12a. Delete the reports the account filed, its name as the resolver of
	// reports it closed (those reports keep their status), and its community
	// report dismissal records. Report creation takes the shared erasure lock,
	// so no report by this account is stored after this transaction.
	if _, err := tx.ExecContext(ctx, `DELETE FROM admin_reports WHERE reporter_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete admin reports filed by did=%s: %w", did, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE admin_reports SET resolved_by = NULL WHERE resolved_by = $1`, did); err != nil {
		return fmt.Errorf("failed to clear admin report resolver did=%s: %w", did, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_report_dismissals WHERE dismissed_by_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community report dismissals by did=%s: %w", did, err)
	}

	// 12b. Delete the posts this account's clients reported as seen in feeds and its Discover Hot session.
	if _, err := tx.ExecContext(ctx, `DELETE FROM feed_seen_posts WHERE viewer_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete feed seen posts for did=%s: %w", did, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM discover_hot_viewer_sessions WHERE viewer_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete Discover Hot viewer session for did=%s: %w", did, err)
	}

	// 13. Delete notification state
	if _, err := tx.ExecContext(ctx, `DELETE FROM notification_state WHERE did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete notification_state for did=%s: %w", did, err)
	}

	// 13a. Delete the account's community roles and every invitation naming it.
	if err := eraseCommunityRoles(ctx, tx, did); err != nil {
		return err
	}

	// 14. Delete user
	result, err := tx.ExecContext(ctx, `DELETE FROM users WHERE did = $1`, did)
	if err != nil {
		return fmt.Errorf("failed to delete user did=%s: %w", did, err)
	}

	// Check if user was actually deleted
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to check rows affected for did=%s: %w", did, err)
	}
	if rowsAffected == 0 && (account.Version == 0 || account.HasUser) {
		return users.ErrUserNotFound
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction for did=%s: %w", did, err)
	}

	return nil
}

// eraseCommunityRoles removes, inside the erasure transaction, every
// community role invitation naming did as invitee or inviter (every state)
// and every community role row for did, and marks each record of an open
// create or update community write intent whose subject is did
// (community_write_intent_erasures), so its later completion never indexes
// it, even after did signs up again, and queues its repo delete instead. The
// marks are inserted from a plain read of the intents, taking no intent row
// lock. Each community that lost a role row
// advances its roster version once, hosted or not, and each lost role record
// in a community this AppView hosts gets a guarded repo delete queued with the
// row's CID. Every writer of a role row holds its subject's shared erasure
// gate, and every invitation writer the inviter's and the invitee's, taken
// before any of the rows, so erasure, holding did's exclusive gate, meets
// none of them in flight. The exceptions are a decline, which holds only the
// invitee's gate, and an invite superseding an earlier open invitation,
// which does not hold that invitation's inviter's (gateRoleSubjects): when
// did is that inviter, the delete below can wait on the invitation row until
// the writer commits, which takes no lock erasure holds. Invitations still go
// first, the order those writers lock them in.
func eraseCommunityRoles(ctx context.Context, tx *sql.Tx, did string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_role_invitations
		WHERE invitee_did = $1 OR inviter_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community role invitations for did=%s: %w", did, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO community_write_intent_erasures (intent_id, paired)
		SELECT id, false FROM community_write_intents
		WHERE state = 'open' AND op IN ('create', 'update') AND record->>'subject' = $1
		UNION ALL
		SELECT id, true FROM community_write_intents
		WHERE state = 'open' AND op IN ('create', 'update') AND paired_record->>'subject' = $1
		ON CONFLICT DO NOTHING`, did); err != nil {
		return fmt.Errorf("failed to mark open community write intents for did=%s: %w", did, err)
	}

	rows, err := tx.QueryContext(ctx, `
		WITH erased AS (
		    DELETE FROM community_roles WHERE subject_did = $1
		    RETURNING community_did, record_key, record_cid
		)
		SELECT erased.community_did, erased.record_key, erased.record_cid,
		    COALESCE(c.pds_refresh_token_encrypted IS NOT NULL, false)
		FROM erased LEFT JOIN communities c ON c.did = erased.community_did
		ORDER BY erased.community_did`, did)
	if err != nil {
		return fmt.Errorf("failed to delete community roles for did=%s: %w", did, err)
	}
	type erasedRole struct {
		community, recordKey, recordCID string
		hosted                          bool
	}
	var erased []erasedRole
	for rows.Next() {
		var role erasedRole
		if err := rows.Scan(&role.community, &role.recordKey, &role.recordCID, &role.hosted); err != nil {
			_ = rows.Close()
			return fmt.Errorf("failed to scan erased community role for did=%s: %w", did, err)
		}
		erased = append(erased, role)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("failed to delete community roles for did=%s: %w", did, err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to delete community roles for did=%s: %w", did, err)
	}

	// (community_did, subject_did) is the primary key, so each community
	// appears once and advances once.
	for _, role := range erased {
		if err := advanceCommunitySubjectVersion(ctx, tx, role.community, role.community); err != nil {
			return err
		}
	}
	for _, role := range erased {
		if !role.hosted {
			continue
		}
		if err := enqueueRoleRecordDelete(ctx, tx, role.community, role.recordKey, role.recordCID); err != nil {
			return err
		}
	}
	return nil
}

// queryStringColumn runs a single-column query with did as $1 and returns
// the values.
func queryStringColumn(ctx context.Context, tx *sql.Tx, query, did string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, did)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// UntouchedProfileSQL is shared by candidate selection and the conditional
// UPDATE. Before migration 128 even an empty string is evidence of a write;
// the record-seen and user update timestamps are not.
const UntouchedProfileSQL = `NOT EXISTS (SELECT FROM profile_applications WHERE did = users.did)
	AND display_name IS NULL AND description IS NULL AND avatar_cid IS NULL AND banner_cid IS NULL
	AND origin IS NULL AND origin_username IS NULL AND origin_url IS NULL AND origin_software IS NULL
	AND NOT origin_bot
	AND NOT EXISTS (SELECT FROM jetstream_record_revs g
		WHERE record_uri = 'at://' || users.did || '/` + users.ProfileCollection + `/self'
		AND NOT EXISTS (SELECT FROM account_reinstatements r JOIN profile_progress p USING(did)
			WHERE r.did = users.did AND (p.completed_rev IN ('', g.rev) OR p.origin_rev >= g.rev OR p.live_after_delete)))`

// UpdateProfile updates a user's profile fields (display name, description, avatar, banner, origin).
// Nil values in the input mean "don't change this field" - only non-nil values are updated.
// Empty string values will clear the field in the database.
// Returns the updated user with all fields populated.
// Returns ErrUserNotFound if the user does not exist.
func (r *postgresUserRepo) UpdateProfile(ctx context.Context, did string, input users.UpdateProfileInput) (*users.User, error) {
	// Validate DID format
	if !strings.HasPrefix(did, "did:") {
		return nil, &users.InvalidDIDError{DID: did, Reason: "must start with 'did:'"}
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("failed to start profile update transaction: %w", err)
	}
	defer tx.Rollback()
	setClauses := []string{"updated_at = NOW()"}
	args := []interface{}{}
	// Take the shared erasure lock before either users or blob references.
	// Origin admission also requires the current pair under the subject lock:
	// a verified but colliding handle did not become this account's handle.
	source, before, initializing := users.ProfileInitialization(ctx)
	condition := ""
	commit, ordered := users.PendingProfile(ctx)
	if ordered {
		project, err := claimProfile(ctx, tx, did, commit)
		if err != nil {
			return nil, err
		}
		if !project {
			if err := tx.Commit(); err != nil {
				return nil, fmt.Errorf("commit profile tombstone: %w", err)
			}
			return nil, nil
		}
		if commit.Delete {
			setClauses = append(setClauses, "coves_profile_record_seen_at = NULL")
		} else {
			setClauses = append(setClauses, "index_source = 'account'")
		}
		if proof, fresh := users.ProfileVerification(ctx); fresh {
			setClauses = append(setClauses, "handle = $1", "pds_url = $2")
			args = append(args, proof.Handle, proof.PDSURL)
		}
	} else if initializing {
		// Erasure → subject → DID state → profile condition → user/blobs.
		// getRecord has no revision to claim. Keep the predicate on UPDATE
		// so a row lock wait also rechecks a concurrent edit or clear.
		a, err := lockAccount(ctx, tx, did, false)
		if err != nil {
			return nil, err
		}
		if !a.observed || a.stale || !a.HasUser || a.endpoint != source {
			return nil, users.ErrIdentityChanged
		}
		// A retained delete can advance the bound while leaving every field empty.
		progress, err := readProfileProgress(ctx, tx, did)
		if err != nil {
			return nil, err
		}
		if progress != before {
			return nil, users.ErrProfileAlreadyApplied
		}
		condition = " AND " + UntouchedProfileSQL
	} else if users.RequiresAccountIdentity(ctx) {
		a, err := lockAccount(ctx, tx, did, false)
		if err != nil {
			return nil, err
		}
		if proof, fresh := users.ProfileVerification(ctx); fresh {
			if !a.observed || !a.HasUser || !users.MatchesAdmission(ctx, did, proof.Handle, proof.PDSURL) {
				return nil, users.ErrIdentityChanged
			}
			if err := a.accept(ctx, tx, proof.Handle, proof.PDSURL, true, true); err != nil {
				return nil, err
			}
			setClauses = append(setClauses, "handle = $1", "pds_url = $2")
			args = append(args, proof.Handle, proof.PDSURL)
		} else if !a.Paired || !users.MatchesAdmission(ctx, did, a.Handle, a.endpoint) {
			if a.observed {
				return nil, users.ErrIdentityChanged
			}
			empty := ""
			input.Origin, input.OriginUsername, input.OriginURL, input.OriginSoftware = &empty, &empty, &empty, &empty
			input.OriginBot = new(bool)
		}
	} else if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared("+ErasureLockKeySQL+")", did); err != nil {
		return nil, fmt.Errorf("failed to take shared erasure lock for profile update: %w", err)
	}

	// Build dynamic UPDATE query based on which fields are provided
	argNum := len(args) + 1

	if input.DisplayName != nil {
		setClauses = append(setClauses, fmt.Sprintf("display_name = $%d", argNum))
		args = append(args, *input.DisplayName)
		argNum++
	}
	if input.Description != nil {
		setClauses = append(setClauses, fmt.Sprintf("description = $%d", argNum))
		args = append(args, *input.Description)
		argNum++
	}
	if input.AvatarCID != nil {
		setClauses = append(setClauses, fmt.Sprintf("avatar_cid = $%d", argNum))
		args = append(args, *input.AvatarCID)
		argNum++
	}
	if input.BannerCID != nil {
		setClauses = append(setClauses, fmt.Sprintf("banner_cid = $%d", argNum))
		args = append(args, *input.BannerCID)
		argNum++
	}
	if input.Origin != nil {
		setClauses = append(setClauses, fmt.Sprintf("origin = $%d", argNum))
		args = append(args, *input.Origin)
		argNum++
	}
	if input.OriginUsername != nil {
		setClauses = append(setClauses, fmt.Sprintf("origin_username = $%d", argNum))
		args = append(args, *input.OriginUsername)
		argNum++
	}
	if input.OriginURL != nil {
		setClauses = append(setClauses, fmt.Sprintf("origin_url = $%d", argNum))
		args = append(args, *input.OriginURL)
		argNum++
	}
	if input.OriginSoftware != nil {
		setClauses = append(setClauses, fmt.Sprintf("origin_software = $%d", argNum))
		args = append(args, *input.OriginSoftware)
		argNum++
	}
	if input.OriginBot != nil {
		setClauses = append(setClauses, fmt.Sprintf("origin_bot = $%d", argNum))
		args = append(args, *input.OriginBot)
		argNum++
	}
	if input.CovesProfileRecordSeenAt != nil {
		setClauses = append(setClauses, fmt.Sprintf("coves_profile_record_seen_at = COALESCE(coves_profile_record_seen_at, $%d)", argNum))
		args = append(args, *input.CovesProfileRecordSeenAt)
		argNum++
	}

	// Add the DID as the final parameter for the WHERE clause
	args = append(args, did)

	query := fmt.Sprintf(`
		UPDATE users
		SET %s
		WHERE did = $%d%s
		RETURNING did, handle, pds_url, created_at, updated_at, display_name, description, avatar_cid, banner_cid, origin, origin_username, origin_url, origin_software, index_source`,
		strings.Join(setClauses, ", "), argNum, condition)

	user := &users.User{}
	var displayNameVal, descriptionVal, avatarCIDVal, bannerCIDVal, origin, originUsername, originURL, originSoftware sql.NullString

	err = tx.QueryRowContext(ctx, query, args...).
		Scan(&user.DID, &user.Handle, &user.PDSURL, &user.CreatedAt, &user.UpdatedAt,
			&displayNameVal, &descriptionVal, &avatarCIDVal, &bannerCIDVal, &origin, &originUsername, &originURL, &originSoftware, &user.IndexSource)

	if errors.Is(err, sql.ErrNoRows) {
		if initializing {
			return nil, users.ErrProfileAlreadyApplied
		}
		return nil, users.ErrUserNotFound
	}
	if err != nil {
		var violation *pq.Error
		if errors.As(err, &violation) && violation.Constraint == "users_handle_key" {
			return nil, users.ErrHandleAlreadyTaken
		}
		return nil, fmt.Errorf("failed to update profile: %w", err)
	}

	user.DisplayName = displayNameVal.String
	user.Description = descriptionVal.String
	user.AvatarCID = avatarCIDVal.String
	user.BannerCID = bannerCIDVal.String
	user.Origin, user.OriginUsername, user.OriginURL, user.OriginSoftware =
		origin.String, originUsername.String, originURL.String, originSoftware.String

	// Serialize application metadata behind the users row. A concurrent
	// writer's metadata may not have been visible to the UPDATE snapshot,
	// so a conflicting initialization must still roll the transaction back.
	if initializing {
		var applied string
		err := tx.QueryRowContext(ctx, `INSERT INTO profile_applications(did, source) VALUES ($1, 'backfill')
			ON CONFLICT (did) DO NOTHING RETURNING did`, did).Scan(&applied)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, users.ErrProfileAlreadyApplied
		}
		if err != nil {
			return nil, fmt.Errorf("record profile initialization: %w", err)
		}
	} else if input.DisplayName != nil || input.Description != nil || input.AvatarCID != nil || input.BannerCID != nil ||
		input.Origin != nil || input.OriginUsername != nil || input.OriginURL != nil || input.OriginSoftware != nil || input.OriginBot != nil {
		if err := recordProfileApplication(ctx, tx, did, commit, ordered); err != nil {
			return nil, err
		}
	}

	if !commit.OriginOnly {
		subjectURI := "at://" + did + "/" + users.ProfileCollection + "/self"
		if err := NewBlobReferenceRepository(r.db).ReplaceSubjectTx(ctx, tx, did, subjectURI,
			embedblobs.ProfileReferences(user.AvatarCID, user.BannerCID)); err != nil {
			return nil, fmt.Errorf("failed to replace profile blob references: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit profile update transaction: %w", err)
	}

	return user, nil
}

// CreateAccountWithTerms writes a hosted account's users row with its
// accepted terms version and time.
//
// The row and both terms columns are written by one upsert, so a row never
// exists without the acceptance: a new DID is inserted as an account row, and
// an existing row for the DID (indexed from the firehose first, or seen only
// as an author) becomes an account row with the new handle, PDS URL and terms.
// When emailVerified, the same transaction records the email verification at
// acceptedAt, unless the DID has been erased.
//
// The erasure gate (shared erasure lock) is taken first, before the ban
// subject lock and the users upsert: taking it after the upsert would hold
// the users row while waiting on a Delete that holds the exclusive erasure
// lock and waits on that row.
func (r *postgresUserRepo) CreateAccountWithTerms(ctx context.Context, user *users.User, termsVersion string, acceptedAt time.Time, emailVerified bool) (*users.User, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("failed to start account create transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	a, err := lockAccount(ctx, tx, user.DID, false)
	if err != nil {
		return nil, err
	}
	handle, endpoint := user.Handle, user.PDSURL
	if a.stale || (!a.observed && a.Version != 0) {
		if a.Handle == "" || (!a.HasUser && !a.Paired) || users.RequiresAccountIdentity(ctx) {
			return nil, users.ErrIdentityChanged
		}
		handle, endpoint = a.Handle, a.endpoint
	} else if !a.Erased {
		if err := a.accept(ctx, tx, handle, endpoint, a.observed, true); err != nil {
			return nil, err
		}
	}

	created := &users.User{}
	var storedTermsVersion sql.NullString
	var storedAcceptedAt sql.NullTime
	err = tx.QueryRowContext(ctx, `
		INSERT INTO users (did, handle, pds_url, index_source, terms_version, terms_accepted_at)
		VALUES ($1, $2, $3, 'account', $4, $5)
		ON CONFLICT (did) DO UPDATE SET
			handle = EXCLUDED.handle,
			pds_url = EXCLUDED.pds_url,
			index_source = 'account',
			terms_version = EXCLUDED.terms_version,
			terms_accepted_at = EXCLUDED.terms_accepted_at,
			updated_at = NOW()
		RETURNING did, handle, pds_url, created_at, updated_at, index_source, terms_version, terms_accepted_at`,
		user.DID, handle, endpoint, termsVersion, acceptedAt.UTC().Truncate(time.Microsecond)).
		Scan(&created.DID, &created.Handle, &created.PDSURL, &created.CreatedAt, &created.UpdatedAt,
			&created.IndexSource, &storedTermsVersion, &storedAcceptedAt)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" && pqErr.Constraint == "users_handle_key" {
			return nil, users.ErrHandleAlreadyTaken
		}
		return nil, fmt.Errorf("failed to write account row with terms: %w", err)
	}
	if emailVerified && !a.Erased {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO user_verifications (did, method, verified_at)
			VALUES ($1, $2, $3)
			ON CONFLICT (did, method) DO NOTHING`,
			user.DID, emailverification.MethodEmail, acceptedAt.UTC()); err != nil {
			return nil, fmt.Errorf("failed to record email verification: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit account create transaction: %w", err)
	}

	created.TermsVersion = storedTermsVersion.String
	if storedAcceptedAt.Valid {
		stored := storedAcceptedAt.Time
		created.TermsAcceptedAt = &stored
	}
	return created, nil
}

// SetBlueskyProfileImportDismissed sets bluesky_profile_import_dismissed_at to
// now() when it is null.
// It returns ErrUserNotFound when no row has the DID.
func (r *postgresUserRepo) SetBlueskyProfileImportDismissed(ctx context.Context, did string) error {
	if !strings.HasPrefix(did, "did:") {
		return &users.InvalidDIDError{DID: did, Reason: "must start with 'did:'"}
	}

	// COALESCE keeps an existing dismissal, and still matches the row so a
	// missing user is distinguishable from an already-dismissed one.
	result, err := r.db.ExecContext(ctx, `
		UPDATE users
		SET bluesky_profile_import_dismissed_at = COALESCE(bluesky_profile_import_dismissed_at, NOW())
		WHERE did = $1`, did)
	if err != nil {
		return fmt.Errorf("failed to set Bluesky profile import dismissal for did=%s: %w", did, err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to check Bluesky profile import dismissal for did=%s: %w", did, err)
	}
	if rowsAffected == 0 {
		return users.ErrUserNotFound
	}
	return nil
}

// GetBlueskyProfileImportDismissedAt reads bluesky_profile_import_dismissed_at
// for one DID: nil when unset, ErrUserNotFound when no row has the DID.
func (r *postgresUserRepo) GetBlueskyProfileImportDismissedAt(ctx context.Context, did string) (*time.Time, error) {
	var dismissedAt sql.NullTime
	err := r.db.QueryRowContext(ctx,
		`SELECT bluesky_profile_import_dismissed_at FROM users WHERE did = $1`, did).Scan(&dismissedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, users.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get Bluesky profile import dismissal for did=%s: %w", did, err)
	}
	if !dismissedAt.Valid {
		return nil, nil
	}
	return &dismissedAt.Time, nil
}

// GetFirstSignInState reads the first-sign-in columns for one DID.
// It returns ErrUserNotFound when no row has the DID.
func (r *postgresUserRepo) GetFirstSignInState(ctx context.Context, did string) (users.FirstSignInState, error) {
	if !strings.HasPrefix(did, "did:") {
		return users.FirstSignInState{}, &users.InvalidDIDError{DID: did, Reason: "must start with 'did:'"}
	}

	var eligible bool
	var completedAt sql.NullTime
	err := r.db.QueryRowContext(ctx,
		`SELECT first_sign_in_eligible, first_sign_in_completed_at FROM users WHERE did = $1`, did).
		Scan(&eligible, &completedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return users.FirstSignInState{}, users.ErrUserNotFound
	}
	if err != nil {
		return users.FirstSignInState{}, fmt.Errorf("failed to get first-sign-in state for did=%s: %w", did, err)
	}
	state := users.FirstSignInState{Eligible: eligible}
	if completedAt.Valid {
		state.CompletedAt = &completedAt.Time
	}
	return state, nil
}

// SetFirstSignInCompleted sets first_sign_in_completed_at to now() when it is
// null. It returns ErrUserNotFound when no row has the DID.
func (r *postgresUserRepo) SetFirstSignInCompleted(ctx context.Context, did string) error {
	if !strings.HasPrefix(did, "did:") {
		return &users.InvalidDIDError{DID: did, Reason: "must start with 'did:'"}
	}

	// COALESCE keeps an existing completion, and still matches the row so a
	// missing user is distinguishable from an already-completed one.
	result, err := r.db.ExecContext(ctx, `
		UPDATE users
		SET first_sign_in_completed_at = COALESCE(first_sign_in_completed_at, NOW())
		WHERE did = $1`, did)
	if err != nil {
		return fmt.Errorf("failed to set first-sign-in completion for did=%s: %w", did, err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to check first-sign-in completion for did=%s: %w", did, err)
	}
	if rowsAffected == 0 {
		return users.ErrUserNotFound
	}
	return nil
}
