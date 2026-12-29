package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"Coves/internal/atproto/embedblobs"
	"Coves/internal/core/communities"
	"Coves/internal/crypto/credentialcipher"
	"Coves/internal/validation"

	"github.com/lib/pq"
)

// The served `postCount` is a LIVE count over the read-path visibility
// predicate, not the stored `communities.post_count` column.
//
// The column is a leftover of the community-repo write path: its only
// incrementer (IncrementPostCount, community_repo_memberships.go) lost its
// caller when posts became author-owned, so every community served postCount 0
// and `sort=active` ordered by a uniformly zero key. Rehabilitating a stored
// counter means advancing it on the accept transition and decrementing it on
// removal, re-acceptance drift, rejection and author tombstone — five chances to
// disagree with what the feed will render. The subquery cannot disagree, because
// it runs the same predicate the feed runs. See visiblePostCountSubquery.
//
// Two spellings only because the queries differ in whether `communities` carries
// an alias. Both come from the one predicate builder. authorityParam is the
// query's bind parameter for the repository's account-ban authority DID.
func communityPostCountUnqualified(authorityParam int) string {
	return visiblePostCountSubquery("communities.did", fmt.Sprintf("$%d", authorityParam))
}

func communityPostCountAliasedC(authorityParam int) string {
	return visiblePostCountSubquery("c.did", fmt.Sprintf("$%d", authorityParam))
}

var _ communities.NameHolderLookup = (*postgresCommunityRepo)(nil)

type postgresCommunityRepo struct {
	db     *sql.DB
	cipher *credentialcipher.Cipher
	accountRestriction
}

func communityProfileSubjectURI(did string) string {
	return "at://" + did + "/social.coves.community.profile/self"
}

// NewCommunityRepository creates a new PostgreSQL community repository. The
// served postCount leaves out the posts of accounts restricted by the
// WithAccountRestrictionAuthority option's instance.
func NewCommunityRepository(db *sql.DB, cipher *credentialcipher.Cipher, options ...AccountRestrictionOption) communities.Repository {
	if cipher == nil {
		panic("NewCommunityRepository: credential cipher is required")
	}
	return &postgresCommunityRepo{db: db, cipher: cipher, accountRestriction: newAccountRestriction(options)}
}

// accountActivitySQL is the SQL boolean "the DID didExpr has account activity":
// an account-sourced users row, or an authored post, comment or vote.
// communityRepo.Create refuses a new community on it and AccountSubjectFacts
// reports it, so a ban and a community index always agree on what an account is.
//
// A users row with index_source 'author_hydration' does not count. Such a row
// is only ever written after the DID authored a post, and that post counts on
// its own. The row outlives the post, though: when a community is deleted its
// posts cascade away, and counting the leftover hydrated author row would then
// refuse the deleted community's re-creation as an account.
func accountActivitySQL(didExpr string) string {
	return `(EXISTS (SELECT 1 FROM users WHERE did = ` + didExpr + ` AND index_source = 'account')
	     OR EXISTS (SELECT 1 FROM posts WHERE author_did = ` + didExpr + `)
	     OR EXISTS (SELECT 1 FROM comments WHERE commenter_did = ` + didExpr + `)
	     OR EXISTS (SELECT 1 FROM votes WHERE voter_did = ` + didExpr + `))`
}

// Create inserts a new community into the communities table
func (r *postgresCommunityRepo) Create(ctx context.Context, community *communities.Community, options ...communities.CreateOption) (*communities.Community, error) {
	// Validate that handle is always provided (constructed by consumer)
	if community.Handle == "" {
		return nil, fmt.Errorf("handle is required (should be constructed by consumer before insert)")
	}

	// subscriber_count is deliberately absent: it is derived from indexed
	// subscription relationships and every newly materialized community starts
	// at the database default of zero.
	passwordCiphertext, err := encryptOptionalCredential(
		r.cipher, community.PDSPassword, communityPDSPasswordCredentialContext(community.DID))
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt community PDS password: %w", err)
	}
	accessTokenCiphertext, err := encryptOptionalCredential(
		r.cipher, community.PDSAccessToken, communityPDSAccessTokenCredentialContext(community.DID))
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt community PDS access token: %w", err)
	}
	refreshTokenCiphertext, err := encryptOptionalCredential(
		r.cipher, community.PDSRefreshToken, communityPDSRefreshTokenCredentialContext(community.DID))
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt community PDS refresh token: %w", err)
	}
	avatarCID, _ := embedblobs.CanonicalBlobCID(community.AvatarCID)
	bannerCID, _ := embedblobs.CanonicalBlobCID(community.BannerCID)

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to start community create transaction: %w", err)
	}
	defer tx.Rollback()
	// The ban subject lock on the DID, which user creation and the firehose
	// post, comment and vote consumers hold while they write the DID's account
	// activity: such a users row or authored record commits either before the
	// check below sees it or after this community commits. cmd/reindex-votes and
	// the repository-level post, comment and vote Create methods do not take it.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(`+communities.BanSubjectLockKeySQL+`)`, community.DID); err != nil {
		return nil, fmt.Errorf("failed to lock community DID: %w", err)
	}
	// A DID with account activity is an account: indexing it as a community
	// as well would make its moderation subject ambiguous. Only a trusted
	// bridge's community, whose posts and author row can precede its profile,
	// is exempt. An existing community skips the check and is refused as a
	// duplicate below.
	if !slices.Contains(options, communities.AllowAccountActivityForTrustedBridge) {
		var hasAccountActivity bool
		if err := tx.QueryRowContext(ctx, `
			SELECT NOT EXISTS (SELECT 1 FROM communities WHERE did = $1)
			   AND `+accountActivitySQL("$1"), community.DID).Scan(&hasAccountActivity); err != nil {
			return nil, fmt.Errorf("failed to check community DID for account activity: %w", err)
		}
		if hasAccountActivity {
			return nil, communities.ErrDIDHasAccountActivity
		}
	}

	query := `
		INSERT INTO communities (
			did, handle, name, display_name, description, description_facets,
			avatar_cid, banner_cid, owner_did, created_by_did, hosted_by_did,
			pds_email, pds_password_encrypted,
			pds_access_token_encrypted, pds_refresh_token_encrypted, pds_url,
			visibility, allow_external_discovery, moderation_type, content_warnings,
			member_count, post_count,
			federated_from, federated_id, created_at, updated_at,
			record_uri, record_cid, origin, origin_url, origin_software, handle_domain
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
			$12, $13, $14, $15, $16,
			$17, $18, $19, $20,
			$21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31, $32
		)
		RETURNING id, subscriber_count, created_at, updated_at,
			COALESCE(origin_url, ''), COALESCE(origin_software, '')`

	// Handle JSONB field - use sql.NullString with valid JSON or NULL
	var descFacets interface{}
	if len(community.DescriptionFacets) > 0 {
		descFacets = community.DescriptionFacets
	} else {
		descFacets = nil
	}

	err = tx.QueryRowContext(ctx, query,
		community.DID,
		community.Handle, // Always non-empty - constructed by AppView consumer
		community.Name,
		nullString(community.DisplayName),
		nullString(community.Description),
		descFacets,
		nullString(avatarCID),
		nullString(bannerCID),
		community.OwnerDID,
		community.CreatedByDID,
		community.HostedByDID,
		// V2.0: PDS credentials for community account (encrypted at rest)
		nullString(community.PDSEmail),
		passwordCiphertext,
		accessTokenCiphertext,
		refreshTokenCiphertext,
		nullString(community.PDSURL),
		// V2.0: No key columns - PDS manages all keys
		community.Visibility,
		community.AllowExternalDiscovery,
		nullString(community.ModerationType),
		pq.Array(community.ContentWarnings),
		community.MemberCount,
		community.PostCount,
		nullString(community.FederatedFrom),
		nullString(community.FederatedID),
		community.CreatedAt,
		community.UpdatedAt,
		nullString(community.RecordURI),
		nullString(community.RecordCID),
		nullString(community.Origin),
		nullString(community.OriginURL),
		nullString(community.OriginSoftware),
		validation.HandleDomain(strings.ToLower(community.Handle)),
	).Scan(&community.ID, &community.SubscriberCount, &community.CreatedAt, &community.UpdatedAt,
		&community.OriginURL, &community.OriginSoftware)
	if err != nil {
		// Check for unique constraint violations
		if strings.Contains(err.Error(), "duplicate key") {
			if strings.Contains(err.Error(), "communities_did_key") {
				return nil, communities.ErrCommunityAlreadyExists
			}
			if strings.Contains(err.Error(), "communities_handle_key") {
				return nil, communities.ErrHandleTaken
			}
		}
		return nil, fmt.Errorf("failed to create community: %w", err)
	}
	if err := NewBlobReferenceRepository(r.db).ReplaceSubjectTx(ctx, tx, community.DID,
		communityProfileSubjectURI(community.DID), embedblobs.ProfileReferences(avatarCID, bannerCID)); err != nil {
		return nil, fmt.Errorf("failed to replace community profile blob references: %w", err)
	}
	// A community first indexed with the nsfw warning records a false->true
	// flag event in this transaction.
	if err := r.recordFlagChangeTx(ctx, tx, community.DID, community.Origin, nil, community.ContentWarnings); err != nil {
		return nil, err
	}
	if err := r.enqueueCommunityClassificationTx(ctx, tx, community.DID, community.RecordCID, true); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit community create transaction: %w", err)
	}
	community.AvatarCID = avatarCID
	community.BannerCID = bannerCID

	return community, nil
}

// GetByDID retrieves a community by its DID
// Note: PDS credentials are included (for internal service use only)
// Handlers MUST use json:"-" tags to prevent credential exposure in APIs
//
// V2.0: Key columns not included - PDS manages all keys
func (r *postgresCommunityRepo) GetByDID(ctx context.Context, did string) (*communities.Community, error) {
	community := &communities.Community{}
	query := `
		SELECT id, did, handle, name, display_name, description, description_facets,
			avatar_cid, banner_cid, owner_did, created_by_did, hosted_by_did,
			pds_email, pds_password_encrypted,
			pds_access_token_encrypted, pds_refresh_token_encrypted,
			pds_url,
			visibility, allow_external_discovery, moderation_type, content_warnings,
			member_count, subscriber_count, ` + communityPostCountUnqualified(2) + ` AS post_count,
			federated_from, federated_id, created_at, updated_at,
			record_uri, record_cid, origin,
			COALESCE(origin_url, ''), COALESCE(origin_software, ''),
			bridged_subscriber_count, bridged_post_count, bridged_comment_count, bridged_active_users_month, bridged_stats_as_of,
			` + communityRemovedSQL("did", "$2") + ` AS removed
		FROM communities
		WHERE did = $1`

	var displayName, description, avatarCID, bannerCID, moderationType sql.NullString
	var federatedFrom, federatedID, recordURI, recordCID sql.NullString
	var pdsEmail, pdsURL, origin sql.NullString
	var pdsPasswordCiphertext, pdsAccessTokenCiphertext, pdsRefreshTokenCiphertext []byte
	var descFacets []byte
	var contentWarnings []string
	var removed bool

	err := r.db.QueryRowContext(ctx, query, did, r.authorityDID).Scan(
		&community.ID, &community.DID, &community.Handle, &community.Name,
		&displayName, &description, &descFacets,
		&avatarCID, &bannerCID,
		&community.OwnerDID, &community.CreatedByDID, &community.HostedByDID,
		&pdsEmail, &pdsPasswordCiphertext, &pdsAccessTokenCiphertext, &pdsRefreshTokenCiphertext, &pdsURL,
		&community.Visibility, &community.AllowExternalDiscovery,
		&moderationType, pq.Array(&contentWarnings),
		&community.MemberCount, &community.SubscriberCount, &community.PostCount,
		&federatedFrom, &federatedID,
		&community.CreatedAt, &community.UpdatedAt,
		&recordURI, &recordCID, &origin,
		&community.OriginURL, &community.OriginSoftware,
		&community.BridgedSubscriberCount, &community.BridgedPostCount, &community.BridgedCommentCount,
		&community.BridgedActiveUsersMonth, &community.BridgedStatsAsOf, &removed,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, communities.ErrCommunityNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get community by DID: %w", err)
	}

	community.PDSPassword, err = decryptOptionalCredential(
		r.cipher, pdsPasswordCiphertext, communityPDSPasswordCredentialContext(community.DID))
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt community PDS password for DID %s: %w", community.DID, err)
	}
	community.PDSAccessToken, err = decryptOptionalCredential(
		r.cipher, pdsAccessTokenCiphertext, communityPDSAccessTokenCredentialContext(community.DID))
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt community PDS access token for DID %s: %w", community.DID, err)
	}
	community.PDSRefreshToken, err = decryptOptionalCredential(
		r.cipher, pdsRefreshTokenCiphertext, communityPDSRefreshTokenCredentialContext(community.DID))
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt community PDS refresh token for DID %s: %w", community.DID, err)
	}

	// Map nullable fields
	community.DisplayName = displayName.String
	community.Description = description.String
	community.AvatarCID = avatarCID.String
	community.BannerCID = bannerCID.String
	community.PDSEmail = pdsEmail.String
	community.PDSURL = pdsURL.String
	// V2.0: No key fields - PDS manages all keys
	community.RotationKeyPEM = "" // Empty - PDS-managed
	community.SigningKeyPEM = ""  // Empty - PDS-managed
	community.ModerationType = moderationType.String
	community.ContentWarnings = contentWarnings
	community.FederatedFrom = federatedFrom.String
	community.FederatedID = federatedID.String
	community.RecordURI = recordURI.String
	community.RecordCID = recordCID.String
	community.Origin = origin.String
	community.Status = communityStatus(removed)
	if descFacets != nil {
		community.DescriptionFacets = descFacets
	}

	return community, nil
}

var _ communities.BridgedStatsRepository = (*postgresCommunityRepo)(nil)

// SetBridgedStats implements communities.BridgedStatsRepository.
func (r *postgresCommunityRepo) SetBridgedStats(ctx context.Context, did string, stats communities.BridgedStatsRecord) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE communities SET
			bridged_subscriber_count = $2,
			bridged_post_count = $3,
			bridged_comment_count = $4,
			bridged_active_users_month = $5,
			bridged_stats_as_of = $6
		WHERE did = $1`,
		did, stats.Subscribers, stats.Posts, stats.Comments, stats.ActiveUsersMonth, stats.AsOf)
	if err != nil {
		return fmt.Errorf("failed to set bridged stats for community %s: %w", did, err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to read bridged stats update result for community %s: %w", did, err)
	}
	if updated == 0 {
		return communities.ErrCommunityNotFound
	}
	return nil
}

// ClearBridgedStats implements communities.BridgedStatsRepository.
func (r *postgresCommunityRepo) ClearBridgedStats(ctx context.Context, did string) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE communities SET
			bridged_subscriber_count = 0,
			bridged_post_count = NULL,
			bridged_comment_count = NULL,
			bridged_active_users_month = NULL,
			bridged_stats_as_of = NULL
		WHERE did = $1`, did)
	if err != nil {
		return fmt.Errorf("failed to clear bridged stats for community %s: %w", did, err)
	}
	return nil
}

// ExistsByDID reports whether a community with this DID is indexed. See
// communities.Repository: it reads only the key, never the post count.
func (r *postgresCommunityRepo) ExistsByDID(ctx context.Context, did string) (bool, error) {
	var exists bool
	if err := r.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM communities WHERE did = $1)`, did).Scan(&exists); err != nil {
		return false, fmt.Errorf("failed to check community existence by DID: %w", err)
	}
	return exists, nil
}

// GetDIDByHandle is GetByHandle's key-only counterpart for identifier
// resolution. Like GetByHandle it skips unhosted communities.
func (r *postgresCommunityRepo) GetDIDByHandle(ctx context.Context, handle string) (string, error) {
	return r.getDIDByHandle(ctx, handle, "AND unhosted_at IS NULL")
}

// GetDIDByHandleIncludingUnhosted is GetDIDByHandle counting unhosted
// communities too: an unhosted community still holds its handle.
func (r *postgresCommunityRepo) GetDIDByHandleIncludingUnhosted(ctx context.Context, handle string) (string, error) {
	return r.getDIDByHandle(ctx, handle, "")
}

// getDIDByHandle looks a handle up with extraCondition, a fixed SQL fragment,
// appended to its WHERE clause.
func (r *postgresCommunityRepo) getDIDByHandle(ctx context.Context, handle, extraCondition string) (string, error) {
	var did string
	err := r.db.QueryRowContext(ctx, `SELECT did FROM communities WHERE handle = $1 `+extraCondition, handle).Scan(&did)
	if errors.Is(err, sql.ErrNoRows) {
		return "", communities.ErrCommunityNotFound
	}
	if err != nil {
		return "", fmt.Errorf("failed to get community DID by handle: %w", err)
	}
	return did, nil
}

// GetDIDByNameAndOrigin is GetByNameAndOrigin's key-only counterpart for
// identifier resolution, with the same refusal when two rows share the pair.
// Like GetByNameAndOrigin it skips unhosted communities.
func (r *postgresCommunityRepo) GetDIDByNameAndOrigin(ctx context.Context, name, origin string) (string, error) {
	return r.getDIDByNameAndOrigin(ctx, name, origin, "AND unhosted_at IS NULL")
}

// GetDIDByNameAndOriginIncludingUnhosted is GetDIDByNameAndOrigin counting
// unhosted communities too: an unhosted community still holds its name.
func (r *postgresCommunityRepo) GetDIDByNameAndOriginIncludingUnhosted(ctx context.Context, name, origin string) (string, error) {
	return r.getDIDByNameAndOrigin(ctx, name, origin, "")
}

// getDIDByNameAndOrigin looks the pair up with extraCondition, a fixed SQL
// fragment, appended to its WHERE clause.
func (r *postgresCommunityRepo) getDIDByNameAndOrigin(ctx context.Context, name, origin, extraCondition string) (string, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT did FROM communities
		WHERE lower(name) = lower($1) AND origin = $2 `+extraCondition+`
		LIMIT 2`, name, origin)
	if err != nil {
		return "", fmt.Errorf("failed to get community DID by name and origin: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var matches []string
	for rows.Next() {
		var did string
		if err := rows.Scan(&did); err != nil {
			return "", fmt.Errorf("failed to scan community DID: %w", err)
		}
		matches = append(matches, did)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("error iterating community DIDs: %w", err)
	}

	switch len(matches) {
	case 0:
		return "", communities.ErrCommunityNotFound
	case 1:
		return matches[0], nil
	default:
		return "", communities.ErrAmbiguousCommunity
	}
}

// GetByHandle retrieves a community by its scoped handle
func (r *postgresCommunityRepo) GetByHandle(ctx context.Context, handle string) (*communities.Community, error) {
	community := &communities.Community{}
	query := `
		SELECT id, did, handle, name, display_name, description, description_facets,
			avatar_cid, banner_cid, owner_did, created_by_did, hosted_by_did,
			visibility, allow_external_discovery, moderation_type, content_warnings,
			member_count, subscriber_count, ` + communityPostCountUnqualified(2) + ` AS post_count,
			federated_from, federated_id, created_at, updated_at,
			record_uri, record_cid, origin,
			COALESCE(origin_url, ''), COALESCE(origin_software, ''),
			bridged_subscriber_count, bridged_post_count, bridged_comment_count, bridged_active_users_month, bridged_stats_as_of,
			` + communityRemovedSQL("did", "$2") + ` AS removed
		FROM communities
		WHERE handle = $1 AND unhosted_at IS NULL`

	var displayName, description, avatarCID, bannerCID, moderationType sql.NullString
	var federatedFrom, federatedID, recordURI, recordCID, origin sql.NullString
	var descFacets []byte
	var contentWarnings []string
	var removed bool

	err := r.db.QueryRowContext(ctx, query, handle, r.authorityDID).Scan(
		&community.ID, &community.DID, &community.Handle, &community.Name,
		&displayName, &description, &descFacets,
		&avatarCID, &bannerCID,
		&community.OwnerDID, &community.CreatedByDID, &community.HostedByDID,
		&community.Visibility, &community.AllowExternalDiscovery,
		&moderationType, pq.Array(&contentWarnings),
		&community.MemberCount, &community.SubscriberCount, &community.PostCount,
		&federatedFrom, &federatedID,
		&community.CreatedAt, &community.UpdatedAt,
		&recordURI, &recordCID, &origin,
		&community.OriginURL, &community.OriginSoftware,
		&community.BridgedSubscriberCount, &community.BridgedPostCount, &community.BridgedCommentCount,
		&community.BridgedActiveUsersMonth, &community.BridgedStatsAsOf, &removed,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, communities.ErrCommunityNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get community by handle: %w", err)
	}

	// Map nullable fields
	community.DisplayName = displayName.String
	community.Description = description.String
	community.AvatarCID = avatarCID.String
	community.BannerCID = bannerCID.String
	community.ModerationType = moderationType.String
	community.ContentWarnings = contentWarnings
	community.FederatedFrom = federatedFrom.String
	community.FederatedID = federatedID.String
	community.RecordURI = recordURI.String
	community.RecordCID = recordCID.String
	community.Origin = origin.String
	community.Status = communityStatus(removed)
	if descFacets != nil {
		community.DescriptionFacets = descFacets
	}

	return community, nil
}

// GetByNameAndOrigin resolves the name@origin form against the stored pair.
//
// (name, origin) is deliberately NOT unique: the origin is self-asserted by
// the community record and only validated against the bridge's trust, so two
// bridged rows can legitimately carry the same pair (Tidepool suffixes
// colliding handle labels with -2). Fetching two rows and refusing when the
// second exists is what turns that into an explicit error instead of an
// arbitrary pick.
func (r *postgresCommunityRepo) GetByNameAndOrigin(ctx context.Context, name, origin string) (*communities.Community, error) {
	query := `
		SELECT id, did, handle, name, display_name, description, description_facets,
			avatar_cid, banner_cid, owner_did, created_by_did, hosted_by_did,
			visibility, allow_external_discovery, moderation_type, content_warnings,
			member_count, subscriber_count, ` + communityPostCountUnqualified(3) + ` AS post_count,
			federated_from, federated_id, created_at, updated_at,
			record_uri, record_cid, origin,
			COALESCE(origin_url, ''), COALESCE(origin_software, ''),
			bridged_subscriber_count, bridged_post_count, bridged_comment_count, bridged_active_users_month, bridged_stats_as_of,
			` + communityRemovedSQL("did", "$3") + ` AS removed
		FROM communities
		WHERE lower(name) = lower($1) AND origin = $2 AND unhosted_at IS NULL
		LIMIT 2`

	rows, err := r.db.QueryContext(ctx, query, name, origin, r.authorityDID)
	if err != nil {
		return nil, fmt.Errorf("failed to get community by name and origin: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var matches []*communities.Community
	for rows.Next() {
		community := &communities.Community{}
		var displayName, description, avatarCID, bannerCID, moderationType sql.NullString
		var federatedFrom, federatedID, recordURI, recordCID, rowOrigin sql.NullString
		var descFacets []byte
		var contentWarnings []string
		var removed bool

		if err := rows.Scan(
			&community.ID, &community.DID, &community.Handle, &community.Name,
			&displayName, &description, &descFacets,
			&avatarCID, &bannerCID,
			&community.OwnerDID, &community.CreatedByDID, &community.HostedByDID,
			&community.Visibility, &community.AllowExternalDiscovery,
			&moderationType, pq.Array(&contentWarnings),
			&community.MemberCount, &community.SubscriberCount, &community.PostCount,
			&federatedFrom, &federatedID,
			&community.CreatedAt, &community.UpdatedAt,
			&recordURI, &recordCID, &rowOrigin,
			&community.OriginURL, &community.OriginSoftware,
			&community.BridgedSubscriberCount, &community.BridgedPostCount, &community.BridgedCommentCount,
			&community.BridgedActiveUsersMonth, &community.BridgedStatsAsOf, &removed,
		); err != nil {
			return nil, fmt.Errorf("failed to scan community by name and origin: %w", err)
		}

		community.DisplayName = displayName.String
		community.Description = description.String
		community.AvatarCID = avatarCID.String
		community.BannerCID = bannerCID.String
		community.ModerationType = moderationType.String
		community.ContentWarnings = contentWarnings
		community.FederatedFrom = federatedFrom.String
		community.FederatedID = federatedID.String
		community.RecordURI = recordURI.String
		community.RecordCID = recordCID.String
		community.Origin = rowOrigin.String
		community.Status = communityStatus(removed)
		if descFacets != nil {
			community.DescriptionFacets = descFacets
		}
		matches = append(matches, community)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read communities by name and origin: %w", err)
	}

	switch len(matches) {
	case 0:
		return nil, communities.ErrCommunityNotFound
	case 1:
		return matches[0], nil
	default:
		return nil, communities.ErrAmbiguousCommunity
	}
}

// UpdateHandle sets the stored handle of the community with did. It writes
// handle and updated_at, and origin only when the row has none, its old handle
// is a legacy c-{name}.{domain} one and the new handle is that same handle
// without the prefix: such rows (indexed before the origin column) derive
// their origin from the c- handle, which the rename to the bare form would
// otherwise take away. Any other handle change (a move to another domain, a
// bridged group's new handle) leaves origin as it is. The same derivation as
// communities.OriginFromHandle, done against the pre-update handle.
func (r *postgresCommunityRepo) UpdateHandle(ctx context.Context, did, handle string) error {
	var returnedDID string
	err := r.db.QueryRowContext(ctx,
		`UPDATE communities
		    SET handle = $2, handle_domain = $3,
		        origin = CASE
		            WHEN origin IS NULL AND handle LIKE 'c-%.%'
		                 AND $2 = substring(handle FROM 3)
		                 AND position('.' IN substring(handle FROM 3)) > 1
		            THEN NULLIF(substring(substring(handle FROM 3) FROM position('.' IN substring(handle FROM 3)) + 1), '')
		            ELSE origin
		        END,
		        updated_at = NOW()
		  WHERE did = $1
		RETURNING did`,
		did, handle, validation.HandleDomain(strings.ToLower(handle))).Scan(&returnedDID)
	if errors.Is(err, sql.ErrNoRows) {
		return communities.ErrCommunityNotFound
	}
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") && strings.Contains(err.Error(), "communities_handle_key") {
			return communities.ErrHandleTaken
		}
		return fmt.Errorf("failed to update community handle: %w", err)
	}
	return nil
}

// Update modifies an existing community's metadata
func (r *postgresCommunityRepo) Update(ctx context.Context, community *communities.Community) (*communities.Community, error) {
	avatarCID, _ := embedblobs.CanonicalBlobCID(community.AvatarCID)
	bannerCID, _ := embedblobs.CanonicalBlobCID(community.BannerCID)
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to start community update transaction: %w", err)
	}
	defer tx.Rollback()

	// Lock the row and read the stored warnings and the mutable classified
	// fields first, so the flag event and the classification job below compare
	// against the version this update replaces even when another update of the
	// same community runs concurrently. The name is immutable, so Update
	// neither writes nor compares it.
	var (
		storedWarnings                       []string
		storedDisplayName, storedDescription string
		storedAvatarCID, storedBannerCID     string
	)
	err = tx.QueryRowContext(ctx, `
		SELECT content_warnings, COALESCE(display_name, ''), COALESCE(description, ''),
		       COALESCE(avatar_cid, ''), COALESCE(banner_cid, '')
		FROM communities WHERE did = $1 FOR UPDATE`,
		community.DID).Scan(pq.Array(&storedWarnings), &storedDisplayName, &storedDescription,
		&storedAvatarCID, &storedBannerCID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, communities.ErrCommunityNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to lock community for update: %w", err)
	}

	query := `
		UPDATE communities
		SET display_name = $2, description = $3, description_facets = $4,
			avatar_cid = $5, banner_cid = $6,
			visibility = $7, allow_external_discovery = $8,
			moderation_type = $9, content_warnings = $10,
			updated_at = NOW(),
			record_uri = $11, record_cid = $12,
			pds_url = COALESCE(NULLIF($13, ''), pds_url),
			origin = $14,
			origin_url = $15, origin_software = $16
		WHERE did = $1
		RETURNING updated_at`

	// Handle JSONB field - use sql.NullString with valid JSON or NULL
	var descFacets interface{}
	if len(community.DescriptionFacets) > 0 {
		descFacets = community.DescriptionFacets
	} else {
		descFacets = nil
	}

	err = tx.QueryRowContext(ctx, query,
		community.DID,
		nullString(community.DisplayName),
		nullString(community.Description),
		descFacets,
		nullString(avatarCID),
		nullString(bannerCID),
		community.Visibility,
		community.AllowExternalDiscovery,
		nullString(community.ModerationType),
		pq.Array(community.ContentWarnings),
		nullString(community.RecordURI),
		nullString(community.RecordCID),
		// Empty keeps the stored value (COALESCE above): most Update callers
		// don't carry a PDS host; the firehose consumer sets it when it
		// resolved one (BridgeTrust needs it for bridgedStats provenance).
		community.PDSURL,
		// Written as-is (NULL when empty): the consumer replaces the stored
		// origin wholesale from the record on every profile update, so a
		// record that dropped (or had its untrusted) origin clears the column.
		nullString(community.Origin),
		// Replaced on every update like origin: the consumer sets both from
		// the record each time, so an empty value clears the stored one.
		nullString(community.OriginURL),
		nullString(community.OriginSoftware),
	).Scan(&community.UpdatedAt)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, communities.ErrCommunityNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to update community: %w", err)
	}
	if err := NewBlobReferenceRepository(r.db).ReplaceSubjectTx(ctx, tx, community.DID,
		communityProfileSubjectURI(community.DID), embedblobs.ProfileReferences(avatarCID, bannerCID)); err != nil {
		return nil, fmt.Errorf("failed to replace community profile blob references: %w", err)
	}
	if err := r.recordFlagChangeTx(ctx, tx, community.DID, community.Origin, storedWarnings, community.ContentWarnings); err != nil {
		return nil, err
	}
	classifiedFieldsChanged := storedDisplayName != community.DisplayName ||
		storedDescription != community.Description ||
		storedAvatarCID != avatarCID ||
		storedBannerCID != bannerCID
	if err := r.enqueueCommunityClassificationTx(ctx, tx, community.DID, community.RecordCID, classifiedFieldsChanged); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit community update transaction: %w", err)
	}
	community.AvatarCID = avatarCID
	community.BannerCID = bannerCID

	return community, nil
}

// UpdateCredentials atomically updates community's PDS access and refresh tokens
// CRITICAL: Both tokens must be updated together because refresh tokens are single-use
// After a successful token refresh, the old refresh token is immediately revoked by the PDS
func (r *postgresCommunityRepo) UpdateCredentials(ctx context.Context, did, accessToken, refreshToken string) error {
	accessTokenCiphertext, err := r.cipher.Encrypt(accessToken, communityPDSAccessTokenCredentialContext(did))
	if err != nil {
		return fmt.Errorf("failed to encrypt community PDS access token: %w", err)
	}
	refreshTokenCiphertext, err := r.cipher.Encrypt(refreshToken, communityPDSRefreshTokenCredentialContext(did))
	if err != nil {
		return fmt.Errorf("failed to encrypt community PDS refresh token: %w", err)
	}

	query := `
		UPDATE communities
		SET
			pds_access_token_encrypted = $2,
			pds_refresh_token_encrypted = $3,
			updated_at = NOW()
		WHERE did = $1
		RETURNING did`

	var returnedDID string
	err = r.db.QueryRowContext(ctx, query, did, accessTokenCiphertext, refreshTokenCiphertext).Scan(&returnedDID)

	if errors.Is(err, sql.ErrNoRows) {
		return communities.ErrCommunityNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to update credentials: %w", err)
	}

	return nil
}

// Delete removes a community from the database
func (r *postgresCommunityRepo) Delete(ctx context.Context, did string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to start community delete transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared("+ErasureLockKeySQL+")", did); err != nil {
		return fmt.Errorf("failed to take shared erasure lock for community delete: %w", err)
	}
	var lockedDID string
	if err := tx.QueryRowContext(ctx, `SELECT did FROM communities WHERE did = $1 FOR UPDATE`, did).Scan(&lockedDID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return communities.ErrCommunityNotFound
		}
		return fmt.Errorf("failed to lock community for delete: %w", err)
	}

	// The community row prevents new post inserts through its foreign key.
	// Coordinate every current root before taking any comment or post row lock.
	rootRows, err := tx.QueryContext(ctx, `SELECT uri FROM posts WHERE community_did = $1`, did)
	if err != nil {
		return fmt.Errorf("read community roots for delete: %w", err)
	}
	var rootURIs []string
	for rootRows.Next() {
		var rootURI string
		if err := rootRows.Scan(&rootURI); err != nil {
			rootRows.Close()
			return fmt.Errorf("scan community root for delete: %w", err)
		}
		rootURIs = append(rootURIs, rootURI)
	}
	if err := rootRows.Err(); err != nil {
		rootRows.Close()
		return fmt.Errorf("iterate community roots for delete: %w", err)
	}
	if err := rootRows.Close(); err != nil {
		return fmt.Errorf("close community roots for delete: %w", err)
	}
	if err := LockPostRootLifecyclesTx(ctx, tx, rootURIs, false); err != nil {
		return err
	}

	// Lock content before its references, with comments before posts as in
	// account erasure and comment indexing's parent-count updates.
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM comments
		WHERE root_uri IN (SELECT uri FROM posts WHERE community_did = $1)
		ORDER BY uri FOR UPDATE`, did); err != nil {
		return fmt.Errorf("failed to lock community comments for delete: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM posts
		WHERE community_did = $1 ORDER BY uri FOR UPDATE`, did); err != nil {
		return fmt.Errorf("failed to lock community posts for delete: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO deleted_community_post_roots (root_uri)
		SELECT uri FROM posts WHERE community_did = $1
		ON CONFLICT (root_uri) DO NOTHING`, did); err != nil {
		return fmt.Errorf("record deleted community roots: %w", err)
	}

	// The cascade removes posts, so collect both post and comment subjects
	// while their community association is still present.
	if _, err := tx.ExecContext(ctx, `UPDATE blob_references
		SET active = false, updated_at = NOW()
		WHERE active AND subject_uri IN (
			SELECT uri FROM posts WHERE community_did = $1
			UNION
			SELECT comments.uri FROM comments
			JOIN posts ON posts.uri = comments.root_uri
			WHERE posts.community_did = $1
		)`, did); err != nil {
		return fmt.Errorf("failed to deactivate community content blob references: %w", err)
	}

	// community_roles, community_subject_versions, community_write_intents
	// (and their community_write_intent_erasures and attempts),
	// community_role_invitations, community_role_record_deletes and
	// community_post_removal_records and community_content_label_records (by
	// repository_did) have no foreign key to communities, so
	// remove the community's rows here or they outlive it.
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_roles WHERE community_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community roles: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_subject_versions WHERE community_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community subject versions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_write_intent_erasures
		WHERE intent_id IN (SELECT id FROM community_write_intents WHERE community_did = $1)`, did); err != nil {
		return fmt.Errorf("failed to delete community write intent erasures: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_write_intent_attempts
		WHERE intent_id IN (SELECT id FROM community_write_intents WHERE community_did = $1)`, did); err != nil {
		return fmt.Errorf("failed to delete community write intent attempts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_write_intents WHERE community_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community write intents: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_role_invitations WHERE community_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community role invitations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_role_record_deletes WHERE community_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community role record deletes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_post_removal_records WHERE community_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community post removal records: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_content_label_records WHERE repository_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community content label records: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_report_dismissals WHERE community_did = $1`, did); err != nil {
		return fmt.Errorf("failed to delete community report dismissals: %w", err)
	}

	query := `DELETE FROM communities WHERE did = $1`

	result, err := tx.ExecContext(ctx, query, did)
	if err != nil {
		return fmt.Errorf("failed to delete community: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to check delete result: %w", err)
	}

	if rowsAffected == 0 {
		return communities.ErrCommunityNotFound
	}
	if err := NewBlobReferenceRepository(r.db).DeactivateSubjectTx(ctx, tx, communityProfileSubjectURI(did)); err != nil {
		return fmt.Errorf("failed to deactivate community profile blob references: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit community delete transaction: %w", err)
	}

	return nil
}

// RebuildProfileBlobReferences restores references from the stored community profile.
func (r *postgresCommunityRepo) RebuildProfileBlobReferences(ctx context.Context, did string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to start community profile rebuild transaction: %w", err)
	}
	defer tx.Rollback()

	var avatarCID, bannerCID sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT avatar_cid, banner_cid FROM communities WHERE did = $1 FOR UPDATE`, did).
		Scan(&avatarCID, &bannerCID)
	if errors.Is(err, sql.ErrNoRows) {
		return communities.ErrCommunityNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to read community profile for rebuild: %w", err)
	}
	if err := NewBlobReferenceRepository(r.db).ReplaceSubjectTx(ctx, tx, did,
		communityProfileSubjectURI(did), embedblobs.ProfileReferences(avatarCID.String, bannerCID.String)); err != nil {
		return fmt.Errorf("failed to rebuild community profile blob references: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit community profile rebuild transaction: %w", err)
	}
	return nil
}

// List retrieves communities with filtering and pagination
func (r *postgresCommunityRepo) List(ctx context.Context, req communities.ListCommunitiesRequest) ([]*communities.Community, error) {
	// Build query with filters
	whereClauses := []string{}
	args := []interface{}{}
	argCount := 1

	// Build JOIN clause for subscribed filter
	joinClause := ""
	if req.SubscriberDID != "" {
		joinClause = fmt.Sprintf("INNER JOIN community_subscriptions cs ON c.did = cs.community_did AND cs.user_did = $%d", argCount)
		args = append(args, req.SubscriberDID)
		argCount++
	}

	if req.Visibility != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("c.visibility = $%d", argCount))
		args = append(args, req.Visibility)
		argCount++
	}

	// A removed or unhosted community is not listed.
	whereClauses = append(whereClauses, "c.unhosted_at IS NULL")
	whereClauses = append(whereClauses, "NOT "+communityRemovedSQL("c.did", fmt.Sprintf("$%d", argCount)))
	args = append(args, r.authorityDID)
	argCount++

	// TODO: Add category filter when DB schema supports it
	// if req.Category != "" { ... }

	// TODO: Add language filter when DB schema supports it
	// if req.Language != "" { ... }

	whereClause := ""
	if len(whereClauses) > 0 {
		whereClause = "WHERE " + strings.Join(whereClauses, " AND ")
	}

	// Build the ORDER BY from a fixed clause per sort; nothing here is built
	// from input. c.id ASC ends every clause so OFFSET pages never overlap or
	// skip tied rows.
	//
	// popular (and the fallback) orders by combined subscribers (native
	// subscriber_count plus bridged_subscriber_count, cast to bigint first so two
	// large INTEGER counters cannot overflow), then the home instance's stored
	// bridged_post_count (NULL as 0). Coves-native posts are not a sort key: a
	// live visibility-gated count per row is too slow on the full list.
	popularOrder := `(c.subscriber_count::bigint + c.bridged_subscriber_count) DESC,
			COALESCE(c.bridged_post_count, 0) DESC,
			c.id ASC`
	var orderBy string

	switch req.Sort {
	case "popular":
		orderBy = popularOrder
	case "active":
		// Most posts/activity. This is the OUTPUT column named post_count — the
		// live visibility-gated subquery aliased in the SELECT list below — not
		// the stored c.post_count it replaced, which is uniformly zero and made
		// this sort a no-op. PostgreSQL resolves a bare name in ORDER BY to an
		// output column in preference to an input column, and the SELECT list
		// emits exactly one column by this name, so the binding is unambiguous;
		// it is spelled without the `c.` qualifier precisely because a qualified
		// name would bind to the stale table column instead.
		orderBy = "post_count DESC, c.id ASC"
	case "new":
		// Recently created
		orderBy = "c.created_at DESC, c.id ASC"
	case "alphabetical":
		// Sorted by name A-Z
		orderBy = "c.name ASC, c.id ASC"
	default:
		// Fallback to popular if empty or invalid (should be validated in handler)
		orderBy = popularOrder
	}

	// Get communities with pagination.
	query := fmt.Sprintf(`
		SELECT c.id, c.did, c.handle, c.name, c.display_name, c.description, c.description_facets,
			c.avatar_cid, c.banner_cid, c.owner_did, c.created_by_did, c.hosted_by_did,
			c.visibility, c.allow_external_discovery, c.moderation_type, c.content_warnings,
			c.member_count, c.subscriber_count, `+communityPostCountAliasedC(argCount+2)+` AS post_count,
			c.federated_from, c.federated_id, c.created_at, c.updated_at,
			c.record_uri, c.record_cid, c.pds_url, c.origin,
			COALESCE(c.origin_url, ''), COALESCE(c.origin_software, ''),
			c.bridged_subscriber_count, c.bridged_post_count, c.bridged_comment_count, c.bridged_active_users_month, c.bridged_stats_as_of
		FROM communities c
		%s
		%s
		ORDER BY %s
		LIMIT $%d OFFSET $%d`,
		joinClause, whereClause, orderBy, argCount, argCount+1)

	args = append(args, req.Limit, req.Offset, r.authorityDID)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list communities: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			log.Printf("Failed to close rows: %v", closeErr)
		}
	}()

	result := []*communities.Community{}
	for rows.Next() {
		community := &communities.Community{}
		var displayName, description, avatarCID, bannerCID, moderationType sql.NullString
		var federatedFrom, federatedID, recordURI, recordCID, pdsURL, origin sql.NullString
		var descFacets []byte
		var contentWarnings []string

		scanErr := rows.Scan(
			&community.ID, &community.DID, &community.Handle, &community.Name,
			&displayName, &description, &descFacets,
			&avatarCID, &bannerCID,
			&community.OwnerDID, &community.CreatedByDID, &community.HostedByDID,
			&community.Visibility, &community.AllowExternalDiscovery,
			&moderationType, pq.Array(&contentWarnings),
			&community.MemberCount, &community.SubscriberCount, &community.PostCount,
			&federatedFrom, &federatedID,
			&community.CreatedAt, &community.UpdatedAt,
			&recordURI, &recordCID, &pdsURL, &origin,
			&community.OriginURL, &community.OriginSoftware,
			&community.BridgedSubscriberCount, &community.BridgedPostCount, &community.BridgedCommentCount,
			&community.BridgedActiveUsersMonth, &community.BridgedStatsAsOf,
		)
		if scanErr != nil {
			return nil, fmt.Errorf("failed to scan community: %w", scanErr)
		}

		// Map nullable fields
		community.DisplayName = displayName.String
		community.Description = description.String
		community.AvatarCID = avatarCID.String
		community.BannerCID = bannerCID.String
		community.ModerationType = moderationType.String
		community.ContentWarnings = contentWarnings
		community.FederatedFrom = federatedFrom.String
		community.FederatedID = federatedID.String
		community.RecordURI = recordURI.String
		community.RecordCID = recordCID.String
		community.PDSURL = pdsURL.String
		community.Origin = origin.String
		if descFacets != nil {
			community.DescriptionFacets = descFacets
		}

		result = append(result, community)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating communities: %w", err)
	}

	return result, nil
}

// Search finds communities whose name, display name or description contains
// the query (case-insensitive), ranked so the community the user is most
// likely typing comes first.
//
// Every substring match is a result. The page query used to also require
// pg_trgm similarity > 0.2, which silently dropped real matches: a short
// query against a long name or display name ("dungeons" in "Advanced
// Dungeons & Dragons 2nd Edition", "blood" in "BloodontheClocktower") scores
// low similarity, so those communities were unfindable by search while the
// total still counted them. Similarity now only orders results.
func (r *postgresCommunityRepo) Search(ctx context.Context, req communities.SearchCommunitiesRequest) ([]*communities.Community, int, error) {
	// $1 is a LIKE pattern with %, _ and \ escaped, so "50%" or "dnd_5e"
	// match literally and a bare "%" is not a match-everything query. No
	// COALESCE in the WHERE: NULL ILIKE is NULL, which OR treats as false, and
	// the bare columns keep the name and description trigram indexes usable.
	escaped := escapeLikePattern(req.Query)
	whereClauses := []string{
		"(name ILIKE $1 OR display_name ILIKE $1 OR description ILIKE $1)",
	}
	args := []interface{}{"%" + escaped + "%"}
	argCount := 2

	if req.Visibility != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("visibility = $%d", argCount))
		args = append(args, req.Visibility)
		argCount++
	}

	// A removed or unhosted community is neither a result nor counted in the total.
	whereClauses = append(whereClauses, "unhosted_at IS NULL")
	whereClauses = append(whereClauses, "NOT "+communityRemovedSQL("did", fmt.Sprintf("$%d", argCount)))
	args = append(args, r.authorityDID)
	argCount++

	whereClause := "WHERE " + strings.Join(whereClauses, " AND ")

	// The count shares the page query's WHERE clause exactly, so the total is
	// the number of rows pagination can reach.
	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM communities %s", whereClause)
	var totalCount int
	err := r.db.QueryRowContext(ctx, countQuery, args...).Scan(&totalCount)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count search results: %w", err)
	}

	// After the WHERE args: limit, offset, the post-count authority, then the
	// raw query (similarity and exact match) and, under relevance only, the
	// escaped prefix pattern. Popular never reads the prefix pattern, and an
	// unused parameter has no type Postgres can infer, so it is not passed.
	limitArg, offsetArg, queryArg, prefixArg := argCount, argCount+1, argCount+3, argCount+4
	args = append(args, req.Limit, req.Offset, r.authorityDID, req.Query)

	// The ORDER BY is one of two fixed clauses, never built from input.
	// relevance, most significant first: exact name or display name, then a
	// name or display name that starts with the query, then one that contains
	// it (a description-only match ranks below all of those); inside a tier,
	// combined subscribers (native subscriber_count plus
	// bridged_subscriber_count), then bridged posts (bridged_post_count, NULL
	// as 0), then trigram similarity, then member_count. popular: combined
	// subscribers, bridged posts, then member_count, for every match. id last
	// keeps OFFSET pages stable under both. The subscriber sum is cast to
	// bigint so large counters cannot overflow. Coves-native posts are not a
	// sort key: a live visibility-gated count per row is too slow.
	combinedOrder := `(subscriber_count::bigint + bridged_subscriber_count) DESC,
			COALESCE(bridged_post_count, 0) DESC`
	var orderBy string
	if req.Sort == communities.SearchSortPopular {
		orderBy = combinedOrder + ", member_count DESC, id ASC"
	} else {
		orderBy = fmt.Sprintf(`(lower(name) = lower($%[1]d) OR lower(COALESCE(display_name, '')) = lower($%[1]d)) DESC,
			(name ILIKE $%[2]d OR COALESCE(display_name, '') ILIKE $%[2]d) DESC,
			(name ILIKE $1 OR COALESCE(display_name, '') ILIKE $1) DESC,
			%[3]s, relevance DESC, member_count DESC, id ASC`, queryArg, prefixArg, combinedOrder)
		args = append(args, escaped+"%")
	}

	query := fmt.Sprintf(`
		SELECT id, did, handle, name, display_name, description, description_facets,
			avatar_cid, banner_cid, owner_did, created_by_did, hosted_by_did,
			visibility, allow_external_discovery, moderation_type, content_warnings,
			member_count, subscriber_count, `+communityPostCountUnqualified(argCount+2)+` AS post_count,
			federated_from, federated_id, created_at, updated_at,
			record_uri, record_cid, pds_url, origin,
			COALESCE(origin_url, ''), COALESCE(origin_software, ''),
			bridged_subscriber_count, bridged_post_count, bridged_comment_count, bridged_active_users_month, bridged_stats_as_of,
			GREATEST(similarity(name, $%[2]d), similarity(COALESCE(display_name, ''), $%[2]d))
				+ similarity(COALESCE(description, ''), $%[2]d) AS relevance
		FROM communities
		%[1]s
		ORDER BY %[3]s
		LIMIT $%[4]d OFFSET $%[5]d`,
		whereClause, queryArg, orderBy, limitArg, offsetArg)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to search communities: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			log.Printf("Failed to close rows: %v", closeErr)
		}
	}()

	result := []*communities.Community{}
	for rows.Next() {
		community := &communities.Community{}
		var displayName, description, avatarCID, bannerCID, moderationType sql.NullString
		var federatedFrom, federatedID, recordURI, recordCID, pdsURL, origin sql.NullString
		var descFacets []byte
		var contentWarnings []string
		var relevance float64

		scanErr := rows.Scan(
			&community.ID, &community.DID, &community.Handle, &community.Name,
			&displayName, &description, &descFacets,
			&avatarCID, &bannerCID,
			&community.OwnerDID, &community.CreatedByDID, &community.HostedByDID,
			&community.Visibility, &community.AllowExternalDiscovery,
			&moderationType, pq.Array(&contentWarnings),
			&community.MemberCount, &community.SubscriberCount, &community.PostCount,
			&federatedFrom, &federatedID,
			&community.CreatedAt, &community.UpdatedAt,
			&recordURI, &recordCID, &pdsURL, &origin,
			&community.OriginURL, &community.OriginSoftware,
			&community.BridgedSubscriberCount, &community.BridgedPostCount, &community.BridgedCommentCount,
			&community.BridgedActiveUsersMonth, &community.BridgedStatsAsOf,
			&relevance,
		)
		if scanErr != nil {
			return nil, 0, fmt.Errorf("failed to scan community: %w", scanErr)
		}

		// Map nullable fields
		community.DisplayName = displayName.String
		community.Description = description.String
		community.AvatarCID = avatarCID.String
		community.BannerCID = bannerCID.String
		community.ModerationType = moderationType.String
		community.ContentWarnings = contentWarnings
		community.FederatedFrom = federatedFrom.String
		community.FederatedID = federatedID.String
		community.RecordURI = recordURI.String
		community.RecordCID = recordCID.String
		community.PDSURL = pdsURL.String
		community.Origin = origin.String
		if descFacets != nil {
			community.DescriptionFacets = descFacets
		}

		result = append(result, community)
	}

	if err = rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("error iterating search results: %w", err)
	}

	return result, totalCount, nil
}

// Helper functions
func nullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}
