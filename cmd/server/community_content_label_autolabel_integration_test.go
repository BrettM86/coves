//go:build integration

package main

import (
	"crypto/sha256"
	"encoding/base32"
	"strings"
	"testing"
	"time"

	"Coves/internal/config"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	communityMarkAutoLabelInstanceDID = "did:web:community-mark-autolabel.test"
	communityMarkAutoLabelPostCID     = "bafyreig5lpa3u32eicvnk5yueem2r4u6fwtg3fmdxnfcyrvisprktt3x6e"
)

// B18 (PRD Q6): a community's nsfw mark does not suppress the classifier's
// automatic instance label. The moderation service is the one the application
// builds, with its production pre-checks, over the real Postgres store.
func TestBuildModerationAutoLabelsAPostItsCommunityMarked(t *testing.T) {
	db := testkit.DB(t)
	ctx := t.Context()
	communityDID, err := fixtures.Community(ctx, db, testkit.UniqueIDWithPrefix(t, "markautolabel"), "markautolabelowner")
	require.NoError(t, err)
	const authorDID = "did:plc:markautolabelauthor"
	fixtures.User(t, db, "markautolabelauthor.test", authorDID)
	rkey := testkit.TID()
	postURI := "at://" + authorDID + "/" + moderation.PostV2Collection + "/" + rkey
	_, err = db.ExecContext(ctx, `
		INSERT INTO posts (uri, cid, rkey, author_did, community_did, title, content, created_at)
		VALUES ($1, $2, $3, $4, $5, 'a post its community marked', 'body', NOW())
	`, postURI, communityMarkAutoLabelPostCID, rkey, authorDID, communityDID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO community_post_admissions
			(community_did, post_uri, status, accepted_cid, evaluated_cid, last_community_rev, last_community_op_rank, created_at, updated_at)
		VALUES ($1, $2, 'accepted', $3, $3, '3lqqqqqqqqqq2', 1, NOW(), NOW())
	`, communityDID, postURI, communityMarkAutoLabelPostCID)
	require.NoError(t, err)

	// The community's mark, as the post consumer hands its record to the store.
	sum := sha256.Sum256([]byte(postURI + "#nsfw"))
	outcome, err := postgres.NewCommunityContentLabelRepository(db, fixtures.ModerationOutcomeGates(t)).RecordContentLabel(ctx, moderation.CommunityContentLabel{
		RepositoryDID: communityDID, RecordKey: strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])),
		RecordCID: "bafyreihmifmlb5dqh76ngzm72fswsrc5ygjllv6jjafpnbla25jha5jxfm", Rev: "3mcclautolab2",
		SubjectURI: postURI, SubjectCID: communityMarkAutoLabelPostCID, Value: "nsfw",
		RecordCreatedAt: time.Date(2026, 11, 30, 12, 34, 56, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Equal(t, moderation.CommunityContentLabelApplied, outcome, "precondition: the community mark is active")

	cfg := &config.Config{
		Instance:   config.InstanceConfig{DID: communityMarkAutoLabelInstanceDID},
		Moderation: config.ModerationConfig{IdempotencyRetention: time.Hour, MaxLiveIdempotencyKeys: 10},
	}
	gates, err := notifications.NewModerationOutcomeGates(communityMarkAutoLabelInstanceDID, notifications.TrustNoBridgeHosts{})
	require.NoError(t, err)
	service, _, err := buildModeration(cfg, moderationDependencies{
		subjectReader: moderation.NewRepositorySubjectReader(postgres.NewPostRepository(db), postgres.NewCommentRepository(db)),
		store:         postgres.NewModerationRepository(db, gates),
	})
	require.NoError(t, err)

	result, err := service.AutoLabelContent(ctx, moderation.AutoLabelRequest{
		Subject:  moderation.StrongRef{URI: postURI, CID: communityMarkAutoLabelPostCID},
		ResultID: 4242, ModelID: "@cf/cloudflare/clef", PolicyVersion: "v3",
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, moderation.OutcomeApplied, result.Outcome, "the classifier's positive result labels the marked post")

	activeLabels := func(scopeKind, authorityDID string) int {
		t.Helper()
		var count int
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM moderation_decisions
			WHERE subject_uri = $1 AND kind = 'label' AND value = 'nsfw' AND active
			  AND scope_kind = $2 AND authority_did = $3`, postURI, scopeKind, authorityDID).Scan(&count))
		return count
	}
	assert.Equal(t, 1, activeLabels("instance", communityMarkAutoLabelInstanceDID), "the automatic instance label is active")
	assert.Equal(t, 1, activeLabels("community", communityDID), "the community mark stays active beside it")
}
