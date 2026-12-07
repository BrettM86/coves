//go:build integration

package moderation_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"Coves/internal/atproto/jetstream"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/communities"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"

	"github.com/bluesky-social/indigo/atproto/atdata"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
)

// Shared fixture for the community content label procedure tests against real
// Postgres: the community comment fixture (rosteralpha, owner O, moderators M
// and M2, the instance admin, the fake community repo, the production post and
// comment resolvers and read paths) with chunk 01's content label resolver.
// A label subject is a post or a comment in a rosteralpha thread; the tests
// run the same choreography over both, reading back the contentLabel record in
// the fake community repo, the community-scope label decision, the
// moderation_actions rows, the subject's community version and the served
// post or comment view.

const (
	labelSubjectPost    = "post"
	labelSubjectComment = "comment"

	// labelDBWrittenCIDPrefix names the CID the fake repo gives a contentLabel
	// record written for a subject: the prefix and the subject's rkey.
	labelDBWrittenCIDPrefix = "bafyreicontentlabelwritten"
)

// labelDBSubject is one post or comment a moderator labels: its kind, URI and
// indexed CID, the post whose thread serves it (the post itself for a post),
// and the contentLabel record a community nsfw mark on it is written to.
type labelDBSubject struct {
	Kind          string
	URI, CID      string
	ThreadPostURI string
	RecordKey     string // moderation.CommunityContentLabelRecordKey(URI, "nsfw")
	RecordURI     string // at://rosteralpha/social.coves.community.contentLabel/<RecordKey>
	WrittenCID    string // the CID the fake repo gives the record when written
}

type communityLabelDBFixture struct {
	*communityCommentDBFixture
}

// newCommunityLabelDBFixture extends newCommunityCommentDBFixture for content
// label procedures. The service already resolves retractions through
// postgres.NewCommunityContentLabelResolver; LabelLimits is zero (no limit).
// No subject is seeded.
func newCommunityLabelDBFixture(t *testing.T) *communityLabelDBFixture {
	t.Helper()
	return &communityLabelDBFixture{communityCommentDBFixture: newCommunityCommentDBFixture(t)}
}

// serviceWithLabelLimits is a service over the fixture's store and repo with
// the given label limits.
func (f *communityLabelDBFixture) serviceWithLabelLimits(limits moderation.CommunityRemovalLimits) *moderation.CommunityActionService {
	config := f.config
	config.LabelLimits = limits
	return moderation.NewCommunityActionService(config)
}

// labelSubjectFor is the label subject at uri with cid, served in
// threadPostURI's thread, with its record key, record URI and written CID
// derived from uri.
func labelSubjectFor(kind, uri, cid, threadPostURI string) labelDBSubject {
	return labelSubjectIn(rosterCommunity, kind, uri, cid, threadPostURI)
}

// labelSubjectIn is labelSubjectFor with the contentLabel record in
// communityDID's repo.
func labelSubjectIn(communityDID, kind, uri, cid, threadPostURI string) labelDBSubject {
	rkey := moderation.CommunityContentLabelRecordKey(uri, moderation.CommunityContentLabelValueNSFW)
	return labelDBSubject{
		Kind: kind, URI: uri, CID: cid, ThreadPostURI: threadPostURI,
		RecordKey:  rkey,
		RecordURI:  "at://" + communityDID + "/" + moderation.ContentLabelCollection + "/" + rkey,
		WrittenCID: labelDBWrittenCIDPrefix + rkey,
	}
}

// seedLabelSubject seeds one subject of kind in rosteralpha: an accepted post
// (postDBAlpha), or commentAlphaURI replying to it (seedThread). The fake
// repo gives a contentLabel record written for the subject its WrittenCID.
// Nothing labels it.
func (f *communityLabelDBFixture) seedLabelSubject(t *testing.T, kind string) labelDBSubject {
	t.Helper()
	var subject labelDBSubject
	switch kind {
	case labelSubjectPost:
		post := f.seedAcceptedPost(t, postDBAlpha)
		subject = labelSubjectFor(kind, post.URI, post.CID, post.URI)
	case labelSubjectComment:
		thread := f.seedThread(t)
		subject = labelSubjectFor(kind, thread.Comment.URI, thread.Comment.CID, thread.Post.URI)
	default:
		t.Fatalf("fixture: unknown label subject kind %q", kind)
	}
	f.setLabelWriteCID(subject)
	return subject
}

// seedDecodableLabelSubject is seedLabelSubject with the subject indexed at a
// decodable CID: the contentLabel consumer refuses a record that pins an
// undecodable subject CID, so tests that deliver contentLabel commits use it.
// The fake repo gives the record M writes for it the body's own CID
// (labelBodyCID), the CID the PDS gives that record and the firehose copy of
// its commit carries.
func (f *communityLabelDBFixture) seedDecodableLabelSubject(t *testing.T, kind string) labelDBSubject {
	t.Helper()
	subject := f.editSubject(t, f.seedLabelSubject(t, kind), labelSubjectCIDs[kind])
	subject.WrittenCID = labelBodyCID(t, labelRecordBody(subject, rosterModerator))
	f.setLabelWriteCID(subject)
	return subject
}

// labelBodyCID is the CID of a contentLabel record body: DAG-CBOR, CIDv1,
// sha256, as the PDS computes it.
func labelBodyCID(t *testing.T, body map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(body)
	require.NoError(t, err)
	data, err := atdata.UnmarshalJSON(encoded)
	require.NoError(t, err)
	cbor, err := atdata.MarshalCBOR(data)
	require.NoError(t, err)
	sum, err := cid.NewPrefixV1(cid.DagCBOR, multihash.SHA2_256).Sum(cbor)
	require.NoError(t, err)
	return sum.String()
}

// labelSubjectCIDs are decodable CIDs for the seeded label subjects.
var labelSubjectCIDs = map[string]string{
	labelSubjectPost:    "bafyreihz23zwigwnoixwebzfjbdzgl57kkbghk2eubouvziyzgq5jwxhqq",
	labelSubjectComment: "bafyreia6s4uvctfuoltdqnfn4wjjbhyni6kfldvljsosn4pwxtkg4jc7ba",
}

// seedLabelPost seeds a further accepted post in rosteralpha as a label
// subject.
func (f *communityLabelDBFixture) seedLabelPost(t *testing.T, seed postDBSeed) labelDBSubject {
	t.Helper()
	post := f.seedAcceptedPost(t, seed)
	subject := labelSubjectFor(labelSubjectPost, post.URI, post.CID, post.URI)
	f.setLabelWriteCID(subject)
	return subject
}

// setLabelWriteCID is the CID the fake repo gives a create or update of the
// subject's contentLabel record: its WrittenCID.
func (f *communityLabelDBFixture) setLabelWriteCID(subject labelDBSubject) {
	f.repo.mu.Lock()
	defer f.repo.mu.Unlock()
	f.repo.writeCIDs[moderation.ContentLabelCollection+"/"+subject.RecordKey] = subject.WrittenCID
}

func labelContentWith(service *moderation.CommunityActionService, actorDID string, subject labelDBSubject, reviewedCID string, expectedVersion int64, key string) (*moderation.CommunityActionResult, error) {
	return service.LabelContent(context.Background(), moderation.CommunityLabelContentRequest{
		ActorDID: actorDID, SubjectURI: subject.URI, SubjectCID: reviewedCID,
		LabelValue: moderation.CommunityContentLabelValueNSFW, ExpectedVersion: expectedVersion, IdempotencyKey: key,
	})
}

// labelContent marks the subject nsfw at its indexed CID.
func (f *communityLabelDBFixture) labelContent(actorDID string, subject labelDBSubject, expectedVersion int64, key string) (*moderation.CommunityActionResult, error) {
	return labelContentWith(f.service, actorDID, subject, subject.CID, expectedVersion, key)
}

func retractContentLabelWith(service *moderation.CommunityActionService, actorDID string, subject labelDBSubject, expectedVersion int64, key string) (*moderation.CommunityActionResult, error) {
	return service.RetractContentLabel(context.Background(), moderation.CommunityRetractContentLabelRequest{
		ActorDID: actorDID, SubjectURI: subject.URI,
		LabelValue: moderation.CommunityContentLabelValueNSFW, ExpectedVersion: expectedVersion, IdempotencyKey: key,
	})
}

// retractContentLabel retracts the subject's nsfw mark.
func (f *communityLabelDBFixture) retractContentLabel(actorDID string, subject labelDBSubject, expectedVersion int64, key string) (*moderation.CommunityActionResult, error) {
	return retractContentLabelWith(f.service, actorDID, subject, expectedVersion, key)
}

// labelVersion is the subject's rosteralpha community version, 0 when none is
// stored.
func (f *communityLabelDBFixture) labelVersion(t *testing.T, subject labelDBSubject) int64 {
	t.Helper()
	return f.commentVersion(t, subject.URI)
}

// labelRecord is the subject's contentLabel record standing in the fake
// community repo, or nil.
func (f *communityLabelDBFixture) labelRecord(subject labelDBSubject) *pds.RecordResponse {
	return f.standRecord(moderation.ContentLabelCollection, subject.RecordKey)
}

// labelRecordBody is the contentLabel record a moderator (or acting admin)
// writes through LabelContent for subject at rosterClockStart: the subject
// strongRef, val nsfw, the intent's createdAt and the acting DID.
func labelRecordBody(subject labelDBSubject, moderatorDID string) map[string]any {
	return map[string]any{
		"$type":     moderation.ContentLabelCollection,
		"subject":   map[string]any{"uri": subject.URI, "cid": subject.CID},
		"val":       "nsfw",
		"createdAt": postDBIntentCreatedAt,
		"moderator": moderatorDID,
	}
}

// pdsWrites is how many writes the fake community repo received: applyWrites
// batches and guarded deletes.
func (f *communityLabelDBFixture) pdsWrites() int {
	f.repo.mu.Lock()
	defer f.repo.mu.Unlock()
	return len(f.repo.batches) + len(f.repo.guardedDeletes)
}

// labelDecision is rosteralpha's community-scope nsfw label decision on the
// subject: whether it exists, whether it is active, and the action it points
// to.
type labelDecision struct {
	Exists, Active bool
	ActionID       string
}

func (f *communityLabelDBFixture) labelDecision(t *testing.T, subject labelDBSubject) labelDecision {
	t.Helper()
	return f.labelDecisionIn(t, rosterCommunity, subject)
}

// labelDecisionIn is communityDID's community-scope nsfw label decision on
// the subject.
func (f *communityLabelDBFixture) labelDecisionIn(t *testing.T, communityDID string, subject labelDBSubject) labelDecision {
	t.Helper()
	var decision labelDecision
	var actionID sql.NullString
	err := f.db.QueryRow(`
		SELECT active, active_action_id FROM moderation_decisions
		WHERE subject_uri = $1 AND authority_did = $2 AND scope_kind = 'community'
		  AND scope_community_did = $2 AND kind = 'label' AND value = 'nsfw'
	`, subject.URI, communityDID).Scan(&decision.Active, &actionID)
	if err == sql.ErrNoRows {
		return labelDecision{}
	}
	require.NoError(t, err)
	decision.Exists = true
	decision.ActionID = actionID.String
	return decision
}

// storedLabelAction is one label or retract-label moderation_actions row.
type storedLabelAction struct {
	Action, ActorDID             string
	AdminActing                  bool
	ScopeKind, ScopeCommunityDID string
	SubjectURI, LabelValue       string
	Origin                       string
}

// labelActions is the community-scope label and retract-label actions about
// the subject, in insertion order (action ids are monotonic).
func (f *communityLabelDBFixture) labelActions(t *testing.T, subject labelDBSubject) []storedLabelAction {
	t.Helper()
	rows, err := f.db.Query(`
		SELECT action, COALESCE(actor_did, ''), admin_acting, scope_kind, COALESCE(scope_community_did, ''),
		       subject_uri, COALESCE(label_value, ''), origin
		FROM moderation_actions
		WHERE subject_uri = $1 AND action IN ('label', 'retract-label') AND scope_kind = 'community'
		ORDER BY id
	`, subject.URI)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := []storedLabelAction{}
	for rows.Next() {
		var action storedLabelAction
		require.NoError(t, rows.Scan(&action.Action, &action.ActorDID, &action.AdminActing, &action.ScopeKind,
			&action.ScopeCommunityDID, &action.SubjectURI, &action.LabelValue, &action.Origin))
		out = append(out, action)
	}
	require.NoError(t, rows.Err())
	return out
}

// localLabelAction is the action a local label or retract-label of subject by
// actorDID writes in rosteralpha.
func localLabelAction(action, actorDID string, adminActing bool, subject labelDBSubject) storedLabelAction {
	return storedLabelAction{
		Action: action, ActorDID: actorDID, AdminActing: adminActing,
		ScopeKind: "community", ScopeCommunityDID: rosterCommunity,
		SubjectURI: subject.URI, LabelValue: "nsfw", Origin: "local",
	}
}

// servedLabelSource is one source of one content label a read path serves.
type servedLabelSource struct {
	Value, AuthorityDID, ScopeKind, ScopeCommunityDID string
}

// communityNSFWSource is the served source of rosteralpha's nsfw mark.
var communityNSFWSource = servedLabelSource{
	Value: "nsfw", AuthorityDID: rosterCommunity, ScopeKind: "community", ScopeCommunityDID: rosterCommunity,
}

// servedLabelSources is every content label source served on the subject: a
// post through its author's own post view (authorView), a comment through the
// anonymous getComments thread of its post (servedComment).
func (f *communityLabelDBFixture) servedLabelSources(t *testing.T, subject labelDBSubject) []servedLabelSource {
	t.Helper()
	out := []servedLabelSource{}
	switch subject.Kind {
	case labelSubjectPost:
		view := f.authorView(t, subject.URI)
		require.NotNil(t, view, "the author's view of %s is served", subject.URI)
		if view.Moderation == nil {
			return out
		}
		for _, label := range view.Moderation.ContentLabels {
			for _, source := range label.Sources {
				out = append(out, servedLabelSource{
					Value: label.Value, AuthorityDID: source.AuthorityDID,
					ScopeKind: source.Scope.Kind, ScopeCommunityDID: source.Scope.CommunityDID,
				})
			}
		}
	case labelSubjectComment:
		served := f.servedComment(t, subject.ThreadPostURI, subject.URI)
		if served.Moderation == nil {
			return out
		}
		for _, label := range served.Moderation.ContentLabels {
			for _, source := range label.Sources {
				out = append(out, servedLabelSource{
					Value: label.Value, AuthorityDID: source.AuthorityDID,
					ScopeKind: source.Scope.Kind, ScopeCommunityDID: source.Scope.CommunityDID,
				})
			}
		}
	default:
		t.Fatalf("unknown label subject kind %q", subject.Kind)
	}
	return out
}

// requireUnlabelled checks the subject's preconditions before a first label:
// no decision, no record, no served community source and no label action.
func (f *communityLabelDBFixture) requireUnlabelled(t *testing.T, subject labelDBSubject) {
	t.Helper()
	require.False(t, f.labelDecision(t, subject).Exists, "fixture: the subject has no community label decision")
	require.Nil(t, f.labelRecord(subject), "fixture: no contentLabel record stands for the subject")
	require.NotContains(t, f.servedLabelSources(t, subject), communityNSFWSource, "fixture: no community mark is served")
	require.Empty(t, f.labelActions(t, subject), "fixture: no label action")
}

// labelSubjectKinds is the shared harness's rows: a post and a comment in a
// rosteralpha thread.
var labelSubjectKinds = []string{labelSubjectPost, labelSubjectComment}

// labelDBSeededMarkCreatedAt is the createdAt of a contentLabel record
// indexed without the procedures (seedMark).
var labelDBSeededMarkCreatedAt = time.Date(2026, 11, 13, 11, 0, 0, 0, time.UTC)

// seedMark marks the subject nsfw in communityDID without the procedures: a
// correctly keyed contentLabel record from communityDID's repo, created at
// head one's rev, indexed through chunk 01's content label repository. In
// rosteralpha the record also stands in the fake community repo at head one,
// and the next batch commits at head two. The mark applies.
func (f *communityLabelDBFixture) seedMark(t *testing.T, communityDID string, subject labelDBSubject) {
	t.Helper()
	outcome, err := postgres.NewCommunityContentLabelRepository(f.db, fixtures.ModerationOutcomeGates(t)).RecordContentLabel(context.Background(), moderation.CommunityContentLabel{
		RepositoryDID: communityDID, RecordKey: subject.RecordKey, RecordCID: subject.WrittenCID, Rev: rosterHeadOneRev,
		SubjectURI: subject.URI, SubjectCID: subject.CID, Value: moderation.CommunityContentLabelValueNSFW,
		RecordCreatedAt: labelDBSeededMarkCreatedAt,
	})
	require.NoError(t, err, "fixture: indexing the subject's contentLabel record")
	require.Equal(t, moderation.CommunityContentLabelApplied, outcome, "fixture: the seeded mark applies")
	if communityDID == rosterCommunity {
		body := labelRecordBody(subject, rosterModerator)
		body["createdAt"] = labelDBSeededMarkCreatedAt.Format(time.RFC3339)
		f.repo.setPostRecord(moderation.ContentLabelCollection, subject.RecordKey, subject.WrittenCID, body)
		f.repo.landCommit(pds.LatestCommit{CID: rosterHeadOneCID, Rev: rosterHeadOneRev})
		f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
	}
	decision := f.labelDecisionIn(t, communityDID, subject)
	require.True(t, decision.Exists && decision.Active, "fixture: the seeded mark is active")
}

// labelWrites is how many contentLabel writes the fake community repo
// received: writes in applyWrites batches and guarded deletes.
func (f *communityLabelDBFixture) labelWrites() int {
	f.repo.mu.Lock()
	defer f.repo.mu.Unlock()
	count := 0
	for _, batch := range f.repo.batches {
		for _, write := range batch.writes {
			if write.Collection == moderation.ContentLabelCollection {
				count++
			}
		}
	}
	for _, deleted := range f.repo.guardedDeletes {
		if deleted.Collection == moderation.ContentLabelCollection {
			count++
		}
	}
	return count
}

// labelIntents is the intents, in any community and state, that write the
// subject's contentLabel record, oldest first.
func (f *communityLabelDBFixture) labelIntents(t *testing.T, subject labelDBSubject) []storedIntent {
	t.Helper()
	rows, err := f.db.Query(`
		SELECT state, COALESCE(commit_rev, '') FROM community_write_intents
		WHERE target_uri = $1
		   OR (subject_uri = $2 AND target_uri LIKE '%/' || $3 || '/%')
		ORDER BY created_at, id
	`, subject.RecordURI, subject.URI, moderation.ContentLabelCollection)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := []storedIntent{}
	for rows.Next() {
		var intent storedIntent
		require.NoError(t, rows.Scan(&intent.State, &intent.CommitRev))
		out = append(out, intent)
	}
	require.NoError(t, rows.Err())
	return out
}

// labelSubjectTable is the table that indexes subjects of kind.
func labelSubjectTable(t *testing.T, kind string) string {
	t.Helper()
	switch kind {
	case labelSubjectPost:
		return "posts"
	case labelSubjectComment:
		return "comments"
	}
	t.Fatalf("unknown label subject kind %q", kind)
	return ""
}

// authorDeletes hands the author's delete of the subject to the production
// consumer of its kind and requires the index to hold it deleted.
func (f *communityLabelDBFixture) authorDeletes(t *testing.T, subject labelDBSubject) {
	t.Helper()
	rkey := subject.URI[strings.LastIndex(subject.URI, "/")+1:]
	ctx := context.Background()
	switch subject.Kind {
	case labelSubjectPost:
		require.NoError(t, postConsumerOn(f.db, f.outcomeGates).HandleEvent(ctx,
			postStandEventIn(postDBAuthor, "delete", moderation.PostV2Collection, rkey, "3kpostrevdelete1", "", nil)),
			"fixture: the author deletes the post")
	case labelSubjectComment:
		require.NoError(t, f.comments.HandleEvent(ctx, &jetstream.JetstreamEvent{
			Kind: "commit", Did: postDBAuthor, TimeUS: time.Now().UnixMicro(),
			Commit: &jetstream.CommitEvent{
				Rev: "3kcommentrevdelete1", Operation: "delete", Collection: moderation.CommentCollection, RKey: rkey,
			},
		}), "fixture: the author deletes the comment")
	default:
		t.Fatalf("unknown label subject kind %q", subject.Kind)
	}
	var deleted bool
	require.NoError(t, f.db.QueryRow(`SELECT deleted_at IS NOT NULL FROM `+labelSubjectTable(t, subject.Kind)+` WHERE uri = $1`,
		subject.URI).Scan(&deleted))
	require.True(t, deleted, "fixture: the index holds the subject deleted by its author")
}

// editSubject indexes the author's edit of the subject: its indexed CID
// becomes cid. It returns the subject at its new CID.
func (f *communityLabelDBFixture) editSubject(t *testing.T, subject labelDBSubject, cid string) labelDBSubject {
	t.Helper()
	result, err := f.db.Exec(`UPDATE `+labelSubjectTable(t, subject.Kind)+` SET cid = $2 WHERE uri = $1`, subject.URI, cid)
	require.NoError(t, err)
	affected, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, affected, "fixture: the edit is indexed")
	if subject.Kind == labelSubjectPost {
		// The edit is re-accepted in place, as the admission engine does for
		// an admitted edit: the acceptance pins the new CID.
		_, err = f.db.Exec(`UPDATE community_post_admissions SET accepted_cid = $3
			WHERE community_did = $1 AND post_uri = $2 AND status = 'accepted'`, rosterCommunity, subject.URI, cid)
		require.NoError(t, err)
	}
	subject.CID = cid
	return subject
}

// selfLabel indexes the author's nsfw self-label on the subject's record.
func (f *communityLabelDBFixture) selfLabel(t *testing.T, subject labelDBSubject) {
	t.Helper()
	_, err := f.db.Exec(`UPDATE `+labelSubjectTable(t, subject.Kind)+
		` SET content_labels = '{"values":[{"val":"nsfw"}]}'::jsonb WHERE uri = $1`, subject.URI)
	require.NoError(t, err)
}

// servedSelfLabels is the values of the author's self-labels on the served
// record: a post through its author's own view, a comment through the
// anonymous getComments thread of its post.
func (f *communityLabelDBFixture) servedSelfLabels(t *testing.T, subject labelDBSubject) []string {
	t.Helper()
	switch subject.Kind {
	case labelSubjectPost:
		view := f.authorView(t, subject.URI)
		require.NotNil(t, view, "the author's view of %s is served", subject.URI)
		encoded, err := json.Marshal(view.Record)
		require.NoError(t, err)
		var record struct {
			Labels *struct {
				Values []struct {
					Val string `json:"val"`
				} `json:"values"`
			} `json:"labels"`
		}
		require.NoError(t, json.Unmarshal(encoded, &record))
		out := []string{}
		if record.Labels != nil {
			for _, label := range record.Labels.Values {
				out = append(out, label.Val)
			}
		}
		return out
	case labelSubjectComment:
		return f.servedComment(t, subject.ThreadPostURI, subject.URI).SelfLabels
	}
	t.Fatalf("unknown label subject kind %q", subject.Kind)
	return nil
}

// instanceDecisionActive reports whether the instance's decision of kind
// ("removal", or "label" with value nsfw) on the subject is active.
func (f *communityLabelDBFixture) instanceDecisionActive(t *testing.T, subject labelDBSubject, kind string) bool {
	t.Helper()
	var active bool
	err := f.db.QueryRow(`
		SELECT active FROM moderation_decisions
		WHERE subject_uri = $1 AND authority_did = $2 AND scope_kind = 'instance' AND kind = $3
		  AND ($3 <> 'label' OR value = 'nsfw')
	`, subject.URI, rosterInstanceDID, kind).Scan(&active)
	if err == sql.ErrNoRows {
		return false
	}
	require.NoError(t, err)
	return active
}

// removeAtInstance removes the subject with instance authority through the
// real instance moderation service and its community record outbox, and
// requires the instance removal to be active.
func (f *communityLabelDBFixture) removeAtInstance(t *testing.T, subject labelDBSubject) {
	t.Helper()
	f.instanceModeration(t).removeContent(t, seededCommunityPost{URI: subject.URI, CID: subject.CID}, "label-db-instance-remove")
	require.True(t, f.instanceDecisionActive(t, subject, "removal"), "fixture: the instance removal is active")
}

// labelAtInstance applies the instance's nsfw label to the subject through the
// real instance moderation service, and requires it to be active.
func (f *communityLabelDBFixture) labelAtInstance(t *testing.T, subject labelDBSubject) {
	t.Helper()
	ctx := context.Background()
	service := f.instanceModeration(t).service
	state, err := service.GetSubjectState(ctx, subject.URI)
	require.NoError(t, err)
	result, err := service.LabelContent(ctx, rosterAdmin, moderation.LabelContentRequest{
		Subject:    moderation.StrongRef{URI: subject.URI, CID: subject.CID},
		LabelValue: moderation.CommunityContentLabelValueNSFW, ExpectedVersion: state.Version,
		IdempotencyKey: "label-db-instance-label",
	})
	require.NoError(t, err, "fixture: the instance label applies")
	require.Equal(t, moderation.OutcomeApplied, result.Outcome, "fixture: the instance label applies")
	require.True(t, f.instanceDecisionActive(t, subject, "label"), "fixture: the instance label is active")
}

// removeByCommunity removes the subject with rosteralpha's authority through
// the community removal procedure of its kind, by M2, and requires the
// community removal to stand.
func (f *communityLabelDBFixture) removeByCommunity(t *testing.T, subject labelDBSubject) {
	t.Helper()
	version := f.labelVersion(t, subject)
	switch subject.Kind {
	case labelSubjectPost:
		_, err := f.removePost(rosterSecondModerator, subject.URI, "spam", postDBRemovalReason, version, "label-db-community-remove")
		require.NoError(t, err, "fixture: M2 removes the post")
		require.Equal(t, posts.AdmissionStatusRemoved, f.admission(t, subject.URI).Status, "fixture: the post is removed")
	case labelSubjectComment:
		_, err := f.removeComment(rosterSecondModerator, subject.URI, "spam", commentRemovalReason, version, "label-db-community-remove")
		require.NoError(t, err, "fixture: M2 removes the comment")
		active, exists := f.commentDecision(t, subject.URI)
		require.True(t, exists && active, "fixture: the comment is removed")
	default:
		t.Fatalf("unknown label subject kind %q", subject.Kind)
	}
}

// setAdmissionStatus puts the post's rosteralpha admission at status, its
// acceptance pinning acceptedCID ("" for none) and a decision code where the
// status needs one.
func (f *communityLabelDBFixture) setAdmissionStatus(t *testing.T, subject labelDBSubject, status posts.AdmissionStatus, acceptedCID string) {
	t.Helper()
	result, err := f.db.Exec(`
		UPDATE community_post_admissions SET status = $3,
			accepted_cid = NULLIF($4, ''),
			acceptance_uri = CASE WHEN $4 = '' THEN NULL ELSE acceptance_uri END,
			acceptance_rkey = CASE WHEN $4 = '' THEN NULL ELSE acceptance_rkey END,
			decision_code = CASE WHEN $3 IN ('rejected', 'removed') THEN 'rule-violation' ELSE NULL END,
			decision_at = NOW(), updated_at = NOW()
		WHERE community_did = $1 AND post_uri = $2
	`, rosterCommunity, subject.URI, string(status), acceptedCID)
	require.NoError(t, err)
	affected, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, affected, "fixture: the post's admission row is updated")
	require.Equal(t, status, f.admission(t, subject.URI).Status, "fixture: the post's admission status")
}

// removeCommunityAtInstance removes communityDID with instance authority
// through the real instance moderation service; the authorizer then refuses
// M there.
func (f *communityLabelDBFixture) removeCommunityAtInstance(t *testing.T, communityDID string) {
	t.Helper()
	result, err := f.accountModeration().RemoveCommunity(context.Background(), rosterAdmin, moderation.RemoveCommunityRequest{
		Subject: communityDID, ExpectedVersion: "v0", IdempotencyKey: "label-db-remove-community", Reason: postDBReasonSpam,
	})
	require.NoError(t, err, "fixture: the community removal applies")
	require.NotNil(t, result)
	require.Equal(t, moderation.OutcomeApplied, result.Outcome, "fixture: the community removal applies")
	_, err = f.authorizer.Authorize(context.Background(), communityDID, rosterModerator, communities.RoleModerator)
	require.Error(t, err, "fixture: the authorizer refuses M in the removed community")
}

// grantModerator indexes subjectDID as a moderator of communityDID.
func (f *communityLabelDBFixture) grantModerator(t *testing.T, communityDID, subjectDID, rkey string) {
	t.Helper()
	role := rosterRole(communityDID, subjectDID, communities.RoleModerator, rkey, "bafyreiarole"+rkey,
		time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC))
	_, err := f.db.Exec(`
		INSERT INTO community_roles (community_did, subject_did, role, record_key, record_cid, record_created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, role.CommunityDID, role.SubjectDID, role.Role, role.RecordKey, role.RecordCID, role.RecordCreatedAt)
	require.NoError(t, err)
}

// labelActionIDs is the ids of the community-scope label and retract-label
// actions about the subject, in insertion order.
func (f *communityLabelDBFixture) labelActionIDs(t *testing.T, subject labelDBSubject) []string {
	t.Helper()
	rows, err := f.db.Query(`
		SELECT id FROM moderation_actions
		WHERE subject_uri = $1 AND action IN ('label', 'retract-label') AND scope_kind = 'community'
		ORDER BY id
	`, subject.URI)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		out = append(out, id)
	}
	require.NoError(t, rows.Err())
	return out
}

// deliverContentLabel hands one rosteralpha commit of the subject's
// contentLabel record to the production post consumer; a delete carries no
// CID or record.
func (f *communityLabelDBFixture) deliverContentLabel(t *testing.T, op string, subject labelDBSubject, rev, cid string, record map[string]any) {
	t.Helper()
	require.NoError(t, postConsumerOn(f.db, f.outcomeGates).HandleEvent(context.Background(),
		postStandEvent(op, moderation.ContentLabelCollection, subject.RecordKey, rev, cid, record)),
		"the consumer handles the contentLabel %s at %s", op, rev)
}
