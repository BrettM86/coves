//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/posts"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

const (
	hostedVoteInstanceDID = "did:plc:hostedvoteinstance"
	hostedVoteAuthorDID   = "did:plc:hostedvoteauthor"
	hostedVoteCommenter   = "did:plc:hostedvotecommenter"

	hostedVotePublicCommunity   = "did:plc:hostedvotepublic"
	hostedVoteUnlistedCommunity = "did:plc:hostedvoteunlisted"
	hostedVotePrivateCommunity  = "did:plc:hostedvoteprivate"
	hostedVoteRemovedCommunity  = "did:plc:hostedvoteremoved"
	hostedVoteBridgedCommunity  = "did:plc:hostedvotebridged"
)

// seedHostedVoteCommunity inserts a community row. A hosted community is one
// whose PDS refresh token this instance stores; a bridged one stores none and
// names its bridge as pds_url.
func seedHostedVoteCommunity(t *testing.T, db *sql.DB, did, visibility, pdsURL string, hosted bool, createdAt time.Time) {
	t.Helper()
	var refreshToken []byte
	var federatedFrom sql.NullString
	if hosted {
		refreshToken = []byte{1, 'r', 'e', 'f', 'r', 'e', 's', 'h'}
	} else {
		federatedFrom = sql.NullString{String: "lemmy", Valid: true}
	}
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO communities
			(did, handle, name, owner_did, created_by_did, hosted_by_did, pds_url, visibility,
			 federated_from, pds_refresh_token_encrypted, created_at)
		VALUES ($1, $2, $3, $1, $1, $1, $4, $5, $6, $7, $8)
	`, did, did[len("did:plc:"):]+".community.test", did[len("did:plc:"):], pdsURL, visibility,
		federatedFrom, refreshToken, createdAt)
	require.NoErrorf(t, err, "seed community %s", did)
}

// seedHostedVoteComment inserts a live comment by hostedVoteCommenter whose
// declared thread root and parent are given separately, so a fixture can make
// root_uri and the parent chain disagree.
func seedHostedVoteComment(t *testing.T, db *sql.DB, rkey, rootURI, parentURI string, createdAt time.Time) string {
	t.Helper()
	uri := "at://" + hostedVoteCommenter + "/social.coves.community.comment/" + rkey
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO comments
			(uri, cid, rkey, commenter_did, root_uri, root_cid, parent_uri, parent_cid, content, created_at)
		VALUES ($1, $2, $3, $4, $5, 'bafyhostedvoteroot', $6, 'bafyhostedvoteparent', $7, $8)
	`, uri, "bafyhostedvotecomment"+rkey, rkey, hostedVoteCommenter, rootURI, parentURI, "comment "+rkey, createdAt)
	require.NoErrorf(t, err, "seed comment %s", rkey)
	return uri
}

// markHostedVoteDeleted soft-deletes one post or comment row.
func markHostedVoteDeleted(t *testing.T, db *sql.DB, table, uri string, deletedAt time.Time) {
	t.Helper()
	query := `UPDATE posts SET deleted_at = $2 WHERE uri = $1`
	if table == "comments" {
		query = `UPDATE comments SET deleted_at = $2 WHERE uri = $1`
	}
	result, err := db.ExecContext(context.Background(), query, uri, deletedAt)
	require.NoError(t, err)
	rows, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, rows, "soft-delete must hit exactly one %s row for %s", table, uri)
}

// seedAcceptedHostedVotePost seeds a postv2 by hostedVoteAuthorDID with an
// acceptance pinning its real CID, and checks the URI the fixture minted.
func seedAcceptedHostedVotePost(t *testing.T, db *sql.DB, communityDID, rkey, wantURI string, createdAt time.Time) string {
	t.Helper()
	uri := seedVisibilityPost(t, db, communityDID, hostedVoteAuthorDID, rkey, rkey, createdAt)
	require.Equal(t, wantURI, uri)
	seedVisibilityAdmission(t, db, communityDID, uri, posts.AdmissionStatusAccepted, "", "")
	return uri
}

func hostedVoteDBNow(t *testing.T, db *sql.DB) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, db.QueryRowContext(context.Background(), `SELECT NOW()`).Scan(&now))
	return now.UTC()
}

// seedHostedVoteSelectionWorld seeds one database with every subject the
// hosted selection must include or exclude. Times are relative to the
// database clock; recent rows are one hour old and old rows 48 hours old.
func seedHostedVoteSelectionWorld(t *testing.T, db *sql.DB) {
	t.Helper()
	now := hostedVoteDBNow(t, db)
	recent := now.Add(-time.Hour)
	old := now.Add(-48 * time.Hour)
	localPDS := testkit.Endpoints().PDS.BaseURL

	seedHostedVoteCommunity(t, db, hostedVotePublicCommunity, "public", localPDS, true, old)
	seedHostedVoteCommunity(t, db, hostedVoteUnlistedCommunity, "unlisted", localPDS, true, old)
	seedHostedVoteCommunity(t, db, hostedVotePrivateCommunity, "private", localPDS, true, old)
	seedHostedVoteCommunity(t, db, hostedVoteRemovedCommunity, "public", localPDS, true, old)
	seedHostedVoteCommunity(t, db, hostedVoteBridgedCommunity, "public", bridgeAPDSURL, false, old)
	seedCommunityRemoval(t, db, hostedVoteInstanceDID, hostedVoteRemovedCommunity)

	// Posts in the public hosted community.
	legacy := seedLegacyPost(t, db, hostedVotePublicCommunity, hostedVoteAuthorDID, "legacy", "legacy", recent)
	require.Equal(t, "at://did:plc:hostedvotepublic/social.coves.community.post/legacy", legacy)
	accepted := seedAcceptedHostedVotePost(t, db, hostedVotePublicCommunity, "accepted",
		"at://did:plc:hostedvoteauthor/social.coves.community.postv2/accepted", recent)

	pending := seedVisibilityPost(t, db, hostedVotePublicCommunity, hostedVoteAuthorDID, "pending", "pending", recent)
	seedVisibilityAdmission(t, db, hostedVotePublicCommunity, pending, posts.AdmissionStatusPending, "", "")
	reaccept := seedVisibilityPost(t, db, hostedVotePublicCommunity, hostedVoteAuthorDID, "reaccept", "reaccept", recent)
	seedVisibilityAdmission(t, db, hostedVotePublicCommunity, reaccept, posts.AdmissionStatusPendingReacceptance, "", "")
	rejected := seedVisibilityPost(t, db, hostedVotePublicCommunity, hostedVoteAuthorDID, "rejected", "rejected", recent)
	seedVisibilityAdmission(t, db, hostedVotePublicCommunity, rejected, posts.AdmissionStatusRejected, "", "")
	seedVisibilityPost(t, db, hostedVotePublicCommunity, hostedVoteAuthorDID, "unadmitted", "unadmitted", recent)
	drifted := seedVisibilityPost(t, db, hostedVotePublicCommunity, hostedVoteAuthorDID, "drifted", "drifted", recent)
	seedVisibilityAdmissionDriftedCID(t, db, hostedVotePublicCommunity, drifted)
	rmAdmission := seedVisibilityPost(t, db, hostedVotePublicCommunity, hostedVoteAuthorDID, "rmadmission", "rmadmission", recent)
	seedVisibilityAdmission(t, db, hostedVotePublicCommunity, rmAdmission, posts.AdmissionStatusRemoved, "", "")
	rmCommunity := seedAcceptedHostedVotePost(t, db, hostedVotePublicCommunity, "rmcommunity",
		"at://did:plc:hostedvoteauthor/social.coves.community.postv2/rmcommunity", recent)
	seedModerationDecision(t, db, rmCommunity, "removal", hostedVotePublicCommunity, true)
	rmInstance := seedAcceptedHostedVotePost(t, db, hostedVotePublicCommunity, "rminstance",
		"at://did:plc:hostedvoteauthor/social.coves.community.postv2/rminstance", recent)
	seedPostInstanceRemoval(t, db, hostedVoteInstanceDID, rmInstance, "spam")
	deleted := seedAcceptedHostedVotePost(t, db, hostedVotePublicCommunity, "deleted",
		"at://did:plc:hostedvoteauthor/social.coves.community.postv2/deleted", recent)
	markHostedVoteDeleted(t, db, "posts", deleted, recent)
	seedAcceptedHostedVotePost(t, db, hostedVotePublicCommunity, "oldpost",
		"at://did:plc:hostedvoteauthor/social.coves.community.postv2/oldpost", old)

	// Accepted posts in communities that are not public hosted communities.
	seedAcceptedHostedVotePost(t, db, hostedVoteUnlistedCommunity, "unlisted",
		"at://did:plc:hostedvoteauthor/social.coves.community.postv2/unlisted", recent)
	private := seedAcceptedHostedVotePost(t, db, hostedVotePrivateCommunity, "private",
		"at://did:plc:hostedvoteauthor/social.coves.community.postv2/private", recent)
	seedAcceptedHostedVotePost(t, db, hostedVoteRemovedCommunity, "removedhome",
		"at://did:plc:hostedvoteauthor/social.coves.community.postv2/removedhome", recent)
	bridged := seedAcceptedHostedVotePost(t, db, hostedVoteBridgedCommunity, "bridged",
		"at://did:plc:hostedvoteauthor/social.coves.community.postv2/bridged", recent)

	// Comments.
	top := seedHostedVoteComment(t, db, "top", accepted, accepted, recent)
	seedHostedVoteComment(t, db, "reply", accepted, top, recent)
	seedHostedVoteComment(t, db, "rootmismatch", pending, legacy, recent)
	seedHostedVoteComment(t, db, "onpending", pending, pending, recent)
	seedHostedVoteComment(t, db, "onprivate", private, private, recent)
	seedHostedVoteComment(t, db, "ondeleted", deleted, deleted, recent)
	rmCommunityScope := seedHostedVoteComment(t, db, "rmcommunityscope", accepted, accepted, recent)
	seedCommunityCommentRemoval(t, db, hostedVotePublicCommunity, rmCommunityScope)
	rmInstanceScope := seedHostedVoteComment(t, db, "rminstancescope", accepted, accepted, recent)
	seedInstanceRemovalDecision(t, db, hostedVoteInstanceDID, rmInstanceScope,
		sql.NullString{String: "social.coves.community.comment", Valid: true}, sql.NullString{}, "spam")
	deletedComment := seedHostedVoteComment(t, db, "deletedcomment", accepted, accepted, recent)
	markHostedVoteDeleted(t, db, "comments", deletedComment, recent)
	seedHostedVoteComment(t, db, "chainelsewhere", accepted, bridged, recent)
	seedHostedVoteComment(t, db, "chaindangling", accepted,
		"at://did:plc:hostedvoteghost/social.coves.community.comment/unindexed", recent)
	seedHostedVoteComment(t, db, "onbridged", bridged, bridged, recent)
	seedHostedVoteComment(t, db, "oldcomment", accepted, accepted, old)
}

func TestBridgedVotesRepository_SelectHostedCandidates(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	seedHostedVoteSelectionWorld(t, db)

	got, err := NewBridgedVotesRepository(db, WithBridgedVoteInstanceAuthority(hostedVoteInstanceDID)).
		SelectHostedCandidates(ctx, 24*time.Hour, 100)
	require.NoError(t, err)

	rows := []struct {
		name     string
		uri      string
		selected bool
	}{
		{"legacy post in public hosted community", "at://did:plc:hostedvotepublic/social.coves.community.post/legacy", true},
		{"accepted postv2 in public hosted community", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/accepted", true},
		{"comment on eligible post", "at://did:plc:hostedvotecommenter/social.coves.community.comment/top", true},
		{"nested reply whose chain reaches eligible post", "at://did:plc:hostedvotecommenter/social.coves.community.comment/reply", true},
		{"comment whose chain reaches eligible post while root_uri names another post", "at://did:plc:hostedvotecommenter/social.coves.community.comment/rootmismatch", true},

		{"pending postv2", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/pending", false},
		{"pending re-acceptance postv2", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/reaccept", false},
		{"rejected postv2", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/rejected", false},
		{"postv2 with no admission row", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/unadmitted", false},
		{"postv2 whose acceptance pins another CID", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/drifted", false},
		{"postv2 removed by its community through admission", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/rmadmission", false},
		{"post under community-scope removal", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/rmcommunity", false},
		{"post under instance removal", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/rminstance", false},
		{"deleted post", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/deleted", false},
		{"post older than lookback", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/oldpost", false},
		{"post in unlisted hosted community", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/unlisted", false},
		{"post in private hosted community", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/private", false},
		{"post in instance-removed hosted community", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/removedhome", false},
		{"post in non-hosted bridged community", "at://did:plc:hostedvoteauthor/social.coves.community.postv2/bridged", false},

		{"comment under pending root", "at://did:plc:hostedvotecommenter/social.coves.community.comment/onpending", false},
		{"comment under root in non-public community", "at://did:plc:hostedvotecommenter/social.coves.community.comment/onprivate", false},
		{"comment under deleted root", "at://did:plc:hostedvotecommenter/social.coves.community.comment/ondeleted", false},
		{"comment under community-scope removal", "at://did:plc:hostedvotecommenter/social.coves.community.comment/rmcommunityscope", false},
		{"comment under instance removal", "at://did:plc:hostedvotecommenter/social.coves.community.comment/rminstancescope", false},
		{"deleted comment", "at://did:plc:hostedvotecommenter/social.coves.community.comment/deletedcomment", false},
		{"comment whose root_uri names hosted post but chain reaches bridged post", "at://did:plc:hostedvotecommenter/social.coves.community.comment/chainelsewhere", false},
		{"comment whose root_uri names hosted post but chain is unindexed", "at://did:plc:hostedvotecommenter/social.coves.community.comment/chaindangling", false},
		{"comment on post in non-hosted bridged community", "at://did:plc:hostedvotecommenter/social.coves.community.comment/onbridged", false},
		{"comment older than lookback", "at://did:plc:hostedvotecommenter/social.coves.community.comment/oldcomment", false},
	}

	wantSelected := make([]string, 0)
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if row.selected {
				require.Contains(t, got, row.uri)
				return
			}
			require.NotContains(t, got, row.uri)
		})
		if row.selected {
			wantSelected = append(wantSelected, row.uri)
		}
	}
	require.ElementsMatch(t, wantSelected, got, "hosted selection must be exactly the eligible subjects, each once")
}

// The hosted share rotates like the bridged one: never-polled subjects first
// by creation time, then the oldest watermark; the limit bounds the batch and
// MarkPolled moves a subject behind the others.
func TestBridgedVotesRepository_SelectHostedCandidatesRotationAndLimit(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	now := hostedVoteDBNow(t, db)
	seedHostedVoteCommunity(t, db, hostedVotePublicCommunity, "public", testkit.Endpoints().PDS.BaseURL, true, now.Add(-48*time.Hour))

	const (
		p1 = "at://did:plc:hostedvotepublic/social.coves.community.post/p1"
		p2 = "at://did:plc:hostedvotepublic/social.coves.community.post/p2"
		p3 = "at://did:plc:hostedvotepublic/social.coves.community.post/p3"
		c1 = "at://did:plc:hostedvotecommenter/social.coves.community.comment/c1"
	)
	require.Equal(t, p1, seedLegacyPost(t, db, hostedVotePublicCommunity, hostedVoteAuthorDID, "p1", "p1", now.Add(-3*time.Hour)))
	require.Equal(t, p2, seedLegacyPost(t, db, hostedVotePublicCommunity, hostedVoteAuthorDID, "p2", "p2", now.Add(-2*time.Hour)))
	require.Equal(t, p3, seedLegacyPost(t, db, hostedVotePublicCommunity, hostedVoteAuthorDID, "p3", "p3", now.Add(-30*time.Minute)))
	require.Equal(t, c1, seedHostedVoteComment(t, db, "c1", p1, p1, now.Add(-time.Hour)))
	_, err := db.ExecContext(ctx, `
		UPDATE posts SET bridged_polled_at = CASE uri
			WHEN $1 THEN $3::timestamptz
			WHEN $2 THEN $4::timestamptz
		END
		WHERE uri IN ($1, $2)
	`, p3, p2, now.Add(-2*time.Hour), now.Add(-10*time.Minute))
	require.NoError(t, err, "seed hosted rotation watermarks")

	repo := NewBridgedVotesRepository(db, WithBridgedVoteInstanceAuthority(hostedVoteInstanceDID))

	got, err := repo.SelectHostedCandidates(ctx, 24*time.Hour, 50)
	require.NoError(t, err)
	require.Equal(t, []string{p1, c1, p3, p2}, got, "never-polled by created_at, then oldest watermark")

	got, err = repo.SelectHostedCandidates(ctx, 24*time.Hour, 2)
	require.NoError(t, err)
	require.Equal(t, []string{p1, c1}, got, "limit bounds the hosted batch")

	require.NoError(t, repo.MarkPolled(ctx, []string{p1}))
	got, err = repo.SelectHostedCandidates(ctx, 24*time.Hour, 50)
	require.NoError(t, err)
	require.Equal(t, []string{c1, p3, p2, p1}, got, "a just-polled subject moves behind the others")
}
