//go:build integration

package routes_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"Coves/internal/api/routes"
	"Coves/internal/core/communities"
	"Coves/internal/core/moderation"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A community marks a post or comment NSFW with a
// social.coves.community.contentLabel record in its own repo. These tests
// drive the mark through the real content label store, exactly as the post
// consumer would hand it a record, and read the served views over HTTP: the
// mark is one more label source beside the author's self-label and the
// instance label, each served, retracted and acted on independently.

const (
	// Increasing revs of the community's repo for one record: create, then delete.
	communityMarkCreateRev = "3mcclroute2aa"
	communityMarkDeleteRev = "3mcclroute2ab"
	communityMarkRecordCID = "bafyreihmifmlb5dqh76ngzm72fswsrc5ygjllv6jjafpnbla25jha5jxfm"
	communityMarkPrecheck  = "precondition: the community mark is active"
)

// communityMarkRecordKey derives a contentLabel record key independently of
// the code under test: unpadded lowercase base32 of SHA-256 over
// "<subjectURI>#<value>".
func communityMarkRecordKey(subjectURI, value string) string {
	sum := sha256.Sum256([]byte(subjectURI + "#" + value))
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))
}

// markByCommunity indexes an nsfw contentLabel record from the fixture
// community's repo on subjectURI and requires that it applied. It returns the
// record key.
func (f contentLabelRouteFixture) markByCommunity(t *testing.T, subjectURI, subjectCID string) string {
	t.Helper()
	rkey := communityMarkRecordKey(subjectURI, moderation.CommunityContentLabelValueNSFW)
	outcome, err := postgres.NewCommunityContentLabelRepository(f.db, fixtures.ModerationOutcomeGates(t)).RecordContentLabel(t.Context(), moderation.CommunityContentLabel{
		RepositoryDID: f.communityDID, RecordKey: rkey, RecordCID: communityMarkRecordCID, Rev: communityMarkCreateRev,
		SubjectURI: subjectURI, SubjectCID: subjectCID, Value: moderation.CommunityContentLabelValueNSFW,
		RecordCreatedAt: time.Date(2026, 11, 30, 12, 34, 56, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Equal(t, moderation.CommunityContentLabelApplied, outcome, communityMarkPrecheck)
	return rkey
}

// retractCommunityMark indexes the delete of the fixture community's record rkey.
func (f contentLabelRouteFixture) retractCommunityMark(t *testing.T, rkey string) {
	t.Helper()
	_, err := postgres.NewCommunityContentLabelRepository(f.db, fixtures.ModerationOutcomeGates(t)).DeleteContentLabel(t.Context(), f.communityDID, rkey, communityMarkDeleteRev)
	require.NoError(t, err)
}

// instanceVersion is the subject's instance moderation version from
// getSubjectState, the expectedVersion an admin mutation needs.
func (f contentLabelRouteFixture) instanceVersion(t *testing.T, subjectURI string) string {
	t.Helper()
	version, ok := f.snapshot(t, subjectURI).version.(string)
	require.True(t, ok, "getSubjectState must serve a string version")
	return version
}

// labelByInstance applies the instance nsfw label at the subject's current
// version and returns its action id.
func (f contentLabelRouteFixture) labelByInstance(t *testing.T, postURI string) string {
	t.Helper()
	actionID, _ := f.label(t, postURI, f.instanceVersion(t, postURI), "")
	return actionID
}

// retractInstanceLabel retracts the instance label actionID through the
// admin route and requires that it applied.
func (f contentLabelRouteFixture) retractInstanceLabel(t *testing.T, postURI, actionID string) {
	t.Helper()
	result := moderationAcceptanceBody(t, f.post(t, contentLabelRouteRetractPath, f.adminToken, map[string]any{
		"actionId": actionID, "expectedVersion": f.instanceVersion(t, postURI),
		"idempotencyKey":  testkit.UniqueIDWithPrefix(t, "retract"),
		"reviewedSubject": map[string]string{"uri": postURI, "cid": f.postCID},
	}))
	require.Equal(t, "applied", result["outcome"], "the instance retraction applies")
}

// communityVersion is the subject's community moderation version, 0 when it
// has none.
func (f contentLabelRouteFixture) communityVersion(t *testing.T, subjectURI string) int64 {
	t.Helper()
	var version int64
	err := f.db.QueryRowContext(t.Context(), `
		SELECT version FROM community_subject_versions WHERE community_did = $1 AND subject = $2`,
		f.communityDID, subjectURI).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0
	}
	require.NoError(t, err)
	return version
}

// activeCommunityMarks counts the fixture community's active nsfw label
// decisions on the subject.
func (f contentLabelRouteFixture) activeCommunityMarks(t *testing.T, subjectURI string) int {
	t.Helper()
	var count int
	require.NoError(t, f.db.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM moderation_decisions
		WHERE subject_uri = $1 AND kind = 'label' AND value = 'nsfw' AND active
		  AND scope_kind = 'community' AND scope_community_did = $2 AND authority_did = $2`,
		subjectURI, f.communityDID).Scan(&count))
	return count
}

// hostedRoleAuthorizer makes the fixture community hosted the way the
// authorizer checks it (this instance stores its PDS credentials) and builds
// the role authorizer as cmd/server wiring.go does.
func (f contentLabelRouteFixture) hostedRoleAuthorizer(t *testing.T) (communities.RoleAuthorizer, *postgres.CommunityRoleRepository) {
	t.Helper()
	ctx := t.Context()
	communityRepo := postgres.NewCommunityRepository(f.db, credentialciphertest.Fixed())
	require.NoError(t, communityRepo.UpdateCredentials(ctx, f.communityDID, "community-access-token", "community-refresh-token"))
	hosted := postgres.NewHostedCommunityQuery(f.db)
	isHosted, err := hosted.IsHostedCommunity(ctx, f.communityDID)
	require.NoError(t, err)
	require.True(t, isHosted, "fixture: the community must be hosted")
	roles := postgres.NewCommunityRoleRepository(f.db)
	return communities.NewRoleAuthorizer(communities.RoleAuthorizerConfig{
		Hosted:        hosted,
		Removals:      postgres.NewCommunityRemovalReader(f.db, f.instanceDID),
		Roles:         roles,
		AccountBans:   postgres.NewAccountBanReader(f.db, f.instanceDID),
		AccountStatus: postgres.NewAccountStatusRepository(f.db),
		Admins:        f.authority,
		Now:           time.Now,
	}), roles
}

// labelSourcesScene is a post P in the fixture community C carrying all three
// nsfw sources: the author's self-label, the instance label and C's mark.
type labelSourcesScene struct {
	f               contentLabelRouteFixture
	post            string
	instanceLabelID string
	markKey         string
}

func newLabelSourcesScene(t *testing.T) labelSourcesScene {
	t.Helper()
	f := newContentLabelRouteFixture(t)
	post := f.insertPost("post with three nsfw sources")
	_, err := f.db.ExecContext(t.Context(),
		`UPDATE posts SET content_labels = '{"values":[{"val":"nsfw"}]}'::jsonb WHERE uri = $1`, post)
	require.NoError(t, err)
	instanceLabelID := f.labelByInstance(t, post)
	markKey := f.markByCommunity(t, post, f.postCID)
	return labelSourcesScene{f: f, post: post, instanceLabelID: instanceLabelID, markKey: markKey}
}

func (s labelSourcesScene) instanceSource() any {
	return map[string]any{"authorityDid": s.f.instanceDID, "scope": map[string]any{"kind": "instance"}}
}

func (s labelSourcesScene) communitySource() any {
	return map[string]any{
		"authorityDid": s.f.communityDID,
		"scope":        map[string]any{"kind": "community", "communityDid": s.f.communityDID},
	}
}

// getPost reads P through post.get as viewer token ("" signed out).
func (s labelSourcesScene) getPost(t *testing.T, token string) map[string]any {
	t.Helper()
	target := s.f.server.URL + "/xrpc/social.coves.community.post.get?" + url.Values{"uris": {s.post}}.Encode()
	items := moderationAcceptanceArray(t, moderationAcceptanceBody(t,
		moderationAcceptanceRequest(t, s.f.client, http.MethodGet, target, token, nil))["posts"])
	require.Len(t, items, 1)
	item := moderationAcceptanceObject(t, items[0])
	require.Equal(t, s.post, item["uri"])
	return item
}

// servedNSFWSources returns the sources of P's served nsfw moderation label,
// nil when none is served.
func servedNSFWSources(t *testing.T, item map[string]any) []any {
	t.Helper()
	rawModeration, ok := item["moderation"]
	if !ok {
		return nil
	}
	for _, entry := range moderationAcceptanceArray(t, moderationAcceptanceObject(t, rawModeration)["contentLabels"]) {
		label := moderationAcceptanceObject(t, entry)
		if label["value"] == "nsfw" {
			return moderationAcceptanceArray(t, label["sources"])
		}
	}
	return nil
}

// selfLabelled reports whether P's served record carries the author's nsfw
// self-label.
func selfLabelled(t *testing.T, item map[string]any) bool {
	t.Helper()
	record := moderationAcceptanceObject(t, item["record"])
	labels, ok := record["labels"]
	if !ok {
		return false
	}
	return assert.ObjectsAreEqual(map[string]any{"values": []any{map[string]any{"val": "nsfw"}}}, labels)
}

// B17: the author's self-label, the instance label and the community mark are
// served independently; retracting any one leaves the other two.
func TestCommunityContentLabelSourcesAreIndependent(t *testing.T) {
	tests := []struct {
		name        string
		retract     func(t *testing.T, s labelSourcesScene)
		wantSelf    bool
		wantSources func(s labelSourcesScene) []any
	}{
		{
			name:     "all three active",
			retract:  func(*testing.T, labelSourcesScene) {},
			wantSelf: true,
			wantSources: func(s labelSourcesScene) []any {
				return []any{s.instanceSource(), s.communitySource()}
			},
		},
		{
			name: "instance label retracted",
			retract: func(t *testing.T, s labelSourcesScene) {
				s.f.retractInstanceLabel(t, s.post, s.instanceLabelID)
			},
			wantSelf:    true,
			wantSources: func(s labelSourcesScene) []any { return []any{s.communitySource()} },
		},
		{
			name: "community mark retracted",
			retract: func(t *testing.T, s labelSourcesScene) {
				s.f.retractCommunityMark(t, s.markKey)
			},
			wantSelf:    true,
			wantSources: func(s labelSourcesScene) []any { return []any{s.instanceSource()} },
		},
		{
			name: "self-label removed by the author's edit",
			retract: func(t *testing.T, s labelSourcesScene) {
				// The edit as the post consumer indexes it: the record's labels are gone.
				_, err := s.f.db.ExecContext(t.Context(), `UPDATE posts SET content_labels = NULL WHERE uri = $1`, s.post)
				require.NoError(t, err)
			},
			wantSelf: false,
			wantSources: func(s labelSourcesScene) []any {
				return []any{s.instanceSource(), s.communitySource()}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newLabelSourcesScene(t)
			tt.retract(t, s)
			item := s.getPost(t, "")
			assert.Equal(t, tt.wantSelf, selfLabelled(t, item), "the author's self-label on the served record")
			assert.ElementsMatch(t, tt.wantSources(s), servedNSFWSources(t, item), "the served nsfw label sources")
		})
	}
}

// B17: a community removal hides the post whatever its labels; restoring it
// serves the community mark again beside the other sources.
func TestCommunityContentLabelRemovalWinsAndRestoreKeepsTheMark(t *testing.T) {
	s := newLabelSourcesScene(t)
	setAdmission := func(status string) {
		t.Helper()
		_, err := s.f.db.ExecContext(t.Context(), `
			UPDATE community_post_admissions SET status = $3,
				accepted_cid = CASE WHEN $3 = 'accepted' THEN $4 ELSE NULL END,
				decision_code = CASE WHEN $3 = 'removed' THEN 'rule-violation' ELSE NULL END,
				decision_at = NOW(), updated_at = NOW()
			WHERE community_did = $1 AND post_uri = $2
		`, s.f.communityDID, s.post, status, s.f.postCID)
		require.NoError(t, err)
	}

	setAdmission("removed")
	removed := s.getPost(t, "")
	communityRemovalHidingRequireNotPostView(t, removed, "a post its community removed")
	assert.NotContains(t, removed, "record", "a removed post serves no content")
	assert.NotContains(t, removed, "moderation", "a removed post reveals none of its labels")

	setAdmission("accepted")
	restored := s.getPost(t, "")
	communityRemovalHidingRequirePostView(t, restored, s.post)
	assert.True(t, selfLabelled(t, restored), "the self-label is served again")
	assert.ElementsMatch(t, []any{s.instanceSource(), s.communitySource()}, servedNSFWSources(t, restored),
		"restoring the post serves the community mark beside the instance label")
}

// B19: an admin's instance retraction ends the instance label only; the
// community mark stays active at its version, and the instance viewer offers
// label again.
func TestCommunityContentLabelInstanceRetractLeavesTheMark(t *testing.T) {
	s := newLabelSourcesScene(t)
	require.Equal(t, 1, s.f.activeCommunityMarks(t, s.post), communityMarkPrecheck)
	markVersion := s.f.communityVersion(t, s.post)
	require.Equal(t, int64(1), markVersion, "the mark advanced the community version once")

	s.f.retractInstanceLabel(t, s.post, s.instanceLabelID)

	assert.Equal(t, 1, s.f.activeCommunityMarks(t, s.post), "the community mark stays active")
	assert.Equal(t, markVersion, s.f.communityVersion(t, s.post), "the instance retraction leaves the community version")
	assert.ElementsMatch(t, []any{s.communitySource()}, servedNSFWSources(t, s.getPost(t, "")))
	viewer := moderationAcceptanceObject(t, s.getPost(t, s.f.adminToken)["viewer"])
	assert.Equal(t, []any{"remove", "label"}, viewer["moderation"], "instance tokens read the instance scope only")
}

// B19: with only the community mark active, the instance holds no label on the
// post: getSubjectState lists no local label and the instance viewer offers
// label, not retract-label.
func TestCommunityContentLabelAloneLeavesInstanceActionsAtLabel(t *testing.T) {
	f := newContentLabelRouteFixture(t)
	post := f.insertPost("post only its community marked")
	f.markByCommunity(t, post, f.postCID)
	require.Equal(t, 1, f.activeCommunityMarks(t, post), communityMarkPrecheck)

	state := moderationAcceptanceObject(t, moderationAcceptanceBody(t,
		requestSubjectState(t, f.client, f.server.URL, post, f.adminToken))["state"])
	assert.NotContains(t, state, "localLabels", "a community mark is not an instance label")
	runViewerModerationRows(t, f, []viewerModerationRow{{
		name:   "post.get marked by its community",
		target: "/xrpc/social.coves.community.post.get?" + url.Values{"uris": {post}}.Encode(),
		item:   viewerModerationGetPost(post, false), want: []any{"remove", "label"},
	}})
}

// B20: getCommunityState, over the real Postgres reader, lists the active
// community marks on a post and on a comment with the advanced version, and an
// empty list on a subject whose mark was retracted while an instance label
// remains.
func TestGetCommunityStateServesCommunityMarks(t *testing.T) {
	f := newContentLabelRouteFixture(t)
	authorizer, _ := f.hostedRoleAuthorizer(t)
	mux := chi.NewRouter()
	routes.RegisterCommunityStateRoute(mux, f.adminAuth, moderation.NewCommunityStateService(
		postgres.NewCommunityBanRepository(f.db, fixtures.ModerationOutcomeGates(t)), authorizer, postgres.NewCommunitySubjectStateReader(f.db)))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	communityState := func(t *testing.T, subject string) map[string]any {
		t.Helper()
		return moderationAcceptanceBody(t, moderationAcceptanceRequest(t, server.Client(), http.MethodGet,
			server.URL+"/xrpc/social.coves.moderation.getCommunityState?"+url.Values{"subject": {subject}}.Encode(),
			f.adminToken, nil))
	}

	markedPost := f.insertPost("post its community marked")
	const commentCID = "bafyreicommunitystatemarkedcomment"
	markedComment := moderationAcceptanceInsertComment(t, f.db, f.authorDID, markedPost, f.postCID, markedPost, f.postCID,
		commentCID, "comment its community marked")
	f.markByCommunity(t, markedPost, f.postCID)
	f.markByCommunity(t, markedComment, commentCID)

	retractedPost := f.insertPost("post whose community mark was retracted")
	retractedKey := f.markByCommunity(t, retractedPost, f.postCID)
	f.labelByInstance(t, retractedPost)
	f.retractCommunityMark(t, retractedKey)

	tests := []struct {
		name    string
		subject string
		want    map[string]any
	}{
		{
			name: "marked post", subject: markedPost,
			want: map[string]any{
				"community": f.communityDID, "subject": markedPost, "kind": "post", "version": float64(1),
				"post": map[string]any{"status": "accepted", "labels": []any{"nsfw"}},
			},
		},
		{
			name: "marked comment", subject: markedComment,
			want: map[string]any{
				"community": f.communityDID, "subject": markedComment, "kind": "comment", "version": float64(1),
				"comment": map[string]any{"removed": false, "labels": []any{"nsfw"}},
			},
		},
		{
			name: "mark retracted under an active instance label", subject: retractedPost,
			want: map[string]any{
				"community": f.communityDID, "subject": retractedPost, "kind": "post", "version": float64(2),
				"post": map[string]any{"status": "accepted", "labels": []any{}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, communityState(t, tt.subject))
		})
	}
}
