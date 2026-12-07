//go:build integration

package moderation_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"Coves/internal/atproto/jetstream"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// contentLabeled notifications of community nsfw marks against real Postgres
// (PRD_COMMUNITY_MODERATOR_NSFW § 4.9): one row to the subject's indexed
// author, written in the transaction that applies the mark, by a local
// completion, a firehose-first completion, an inherited record and a held
// mark's application; none for a retraction, a self-mark, a stale inherited
// record, a demote or a re-apply. Rows are read from the notifications table;
// event IDs from the moderation_actions rows the marks logged.

// labelNotificationBridgeHost is the PDS host the bridge row's gates trust.
const labelNotificationBridgeHost = "https://bridge.label-notification.test" // coves:allow-host-literal: inert users.pds_url fixture the gates compare; never dialled

type labelNotificationBridgeHosts struct{}

func (labelNotificationBridgeHosts) TrustsPDS(url string) bool {
	return url == labelNotificationBridgeHost
}

// markedSubject is a notified subject's literal URI, CID and root post.
type markedSubject struct{ URI, CID, Root string }

var (
	markedDecodablePost = markedSubject{
		URI: "at://did:plc:rosterauthor/social.coves.community.postv2/3kpostalpha1",
		CID: "bafyreihz23zwigwnoixwebzfjbdzgl57kkbghk2eubouvziyzgq5jwxhqq",
	}
	markedDecodableComment = markedSubject{
		URI:  "at://did:plc:rosterauthor/social.coves.community.comment/3kcommentalpha1",
		CID:  "bafyreia6s4uvctfuoltdqnfn4wjjbhyni6kfldvljsosn4pwxtkg4jc7ba",
		Root: "at://did:plc:rosterauthor/social.coves.community.postv2/3kpostalpha1",
	}
	markedLegacyPost = markedSubject{
		URI: "at://did:plc:rosteralpha/social.coves.community.post/3klegacypost1",
		CID: "bafyreilegacypostaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	markedPost = markedSubject{
		URI: "at://did:plc:rosterauthor/social.coves.community.postv2/3kpostalpha1",
		CID: "bafyreiapostalphaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	markedComment = markedSubject{
		URI:  "at://did:plc:rosterauthor/social.coves.community.comment/3kcommentalpha1",
		CID:  "bafyreiacommentalphaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Root: "at://did:plc:rosterauthor/social.coves.community.postv2/3kpostalpha1",
	}
)

// markedDecodable is the literal of a decodable seeded subject of kind.
var markedDecodable = map[string]markedSubject{
	labelSubjectPost: markedDecodablePost, labelSubjectComment: markedDecodableComment,
}

// The moderation_detail of rosteralpha's mark by M, and of an actorless one.
func markByModeratorDetail() map[string]any {
	return map[string]any{"labelScope": "community", "communityDid": "did:plc:rosteralpha", "moderatorDid": "did:plc:troublemaker456"}
}

func actorlessMarkDetail() map[string]any {
	return map[string]any{"labelScope": "community", "communityDid": "did:plc:rosteralpha"}
}

// markNotification is the contentLabeled row a mark of subject writes.
func markNotification(subject markedSubject, eventID string, detail map[string]any) storedModerationNotification {
	row := storedModerationNotification{
		Reason: "contentLabeled", EventID: eventID, SubjectURI: subject.URI,
		SubjectCID: validString(subject.CID), Detail: detail,
	}
	if subject.Root != "" {
		row.RootPostURI = validString(subject.Root)
	}
	return row
}

// markNotifications is the author's contentLabeled rows, oldest first.
func (f *communityLabelDBFixture) markNotifications(t *testing.T) []storedModerationNotification {
	t.Helper()
	return moderationNotificationsFor(t, f.db, postDBAuthor, "contentLabeled")
}

// useBridgeTrustingGates rebuilds the action store, the service and the
// consumer's gates to trust labelNotificationBridgeHost, and puts the
// author's PDS on it.
func (f *communityLabelDBFixture) useBridgeTrustingGates(t *testing.T) {
	t.Helper()
	gates, err := notifications.NewModerationOutcomeGates(fixtures.InstanceDID(), labelNotificationBridgeHosts{})
	require.NoError(t, err)
	f.outcomeGates = gates
	f.config.Store = postgres.NewCommunityActionRepository(f.db, f.db, gates)
	f.service = moderation.NewCommunityActionService(f.config)
	_, err = f.db.Exec(`UPDATE users SET pds_url = $2 WHERE did = $1`, postDBAuthor, labelNotificationBridgeHost)
	require.NoError(t, err)
}

// seedLegacyLabelPost indexes a legacy social.coves.community.post in
// rosteralpha's repo, authored by the roster author, accepted in rosteralpha.
func (f *communityLabelDBFixture) seedLegacyLabelPost(t *testing.T) labelDBSubject {
	t.Helper()
	ctx := context.Background()
	uri, cid := markedLegacyPost.URI, markedLegacyPost.CID
	_, err := f.db.ExecContext(ctx, `
		INSERT INTO posts (uri, cid, rkey, author_did, community_did, title, created_at)
		VALUES ($1, $2, '3klegacypost1', $3, $4, 'legacy post', NOW())
	`, uri, cid, postDBAuthor, rosterCommunity)
	require.NoError(t, err)
	rkey := posts.SubjectRkey(uri)
	result, err := postgres.NewAdmissionRepository(f.db, f.outcomeGates).ApplyAcceptance(ctx, posts.ApplyAcceptanceCommand{
		CommunityDID: rosterCommunity, PostURI: uri,
		AcceptanceURI: "at://" + rosterCommunity + "/" + posts.AcceptanceCollection + "/" + rkey, AcceptanceRkey: rkey, PinnedCID: cid,
		Watermark: posts.CommunityWatermark{Rev: rosterHeadZeroRev, OpRank: posts.CommunityOpPut},
	})
	require.NoError(t, err)
	require.Equal(t, posts.AdmissionApplied, result.Outcome, "fixture: the legacy post's acceptance applies")
	subject := labelSubjectFor(labelSubjectPost, uri, cid, uri)
	f.setLabelWriteCID(subject)
	return subject
}

// recordInherited indexes rosteralpha's nsfw record on the subject, written
// outside Coves with createdAt, through chunk 01's content label repository.
func (f *communityLabelDBFixture) recordInherited(t *testing.T, subject labelDBSubject, createdAt time.Time) moderation.CommunityContentLabelOutcome {
	t.Helper()
	outcome, err := postgres.NewCommunityContentLabelRepository(f.db, f.outcomeGates).RecordContentLabel(context.Background(), moderation.CommunityContentLabel{
		RepositoryDID: rosterCommunity, RecordKey: subject.RecordKey, RecordCID: subject.WrittenCID, Rev: rosterHeadOneRev,
		SubjectURI: subject.URI, SubjectCID: subject.CID, Value: moderation.CommunityContentLabelValueNSFW,
		RecordCreatedAt: createdAt,
	})
	require.NoError(t, err, "fixture: indexing the inherited contentLabel record")
	return outcome
}

// B3: M marks a post v2, a legacy post whose URI repo is the community, and a
// comment. Each completion writes one contentLabeled row to the indexed
// author naming the community and M, its event the label action. The
// same-key replay and M's later retraction write nothing more. A moderator
// marking their own post (the author, granted moderator) gets no row.
func TestCommunityLabelNotificationDB_LocalCompletion(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name  string
		seed  func(t *testing.T, f *communityLabelDBFixture) labelDBSubject
		actor string
		want  *markedSubject // nil: no row
	}{
		{
			name: "post v2", actor: rosterModerator, want: &markedDecodablePost,
			seed: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				return f.seedDecodableLabelSubject(t, labelSubjectPost)
			},
		},
		{
			name: "legacy post", actor: rosterModerator, want: &markedLegacyPost,
			seed: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject { return f.seedLegacyLabelPost(t) },
		},
		{
			name: "comment", actor: rosterModerator, want: &markedDecodableComment,
			seed: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				return f.seedDecodableLabelSubject(t, labelSubjectComment)
			},
		},
		{
			name: "self-mark", actor: postDBAuthor,
			seed: func(t *testing.T, f *communityLabelDBFixture) labelDBSubject {
				f.grantModerator(t, rosterCommunity, postDBAuthor, "3kauthormoderator1")
				return f.seedDecodableLabelSubject(t, labelSubjectPost)
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			subject := row.seed(t, f)
			version := f.labelVersion(t, subject)

			_, err := f.labelContent(row.actor, subject, version, "label-1")

			require.NoError(t, err, "the mark completes")
			ids := f.labelActionIDs(t, subject)
			require.Len(t, ids, 1, "one label action")
			want := []storedModerationNotification{}
			if row.want != nil {
				want = append(want, markNotification(*row.want, ids[0], markByModeratorDetail()))
			}
			assert.Equal(t, want, f.markNotifications(t), "the author's rows after the mark")

			_, err = f.labelContent(row.actor, subject, version, "label-1")
			require.NoError(t, err, "the same-key replay returns the completed result")
			assert.Equal(t, want, f.markNotifications(t), "the replay writes no second row")

			f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
			_, err = f.retractContentLabel(row.actor, subject, f.labelVersion(t, subject), "retract-1")
			require.NoError(t, err, "the mark is retracted")
			assert.Equal(t, want, f.markNotifications(t), "the retraction writes no row")
		})
	}
}

// B3: a comment mark notifies the comment's indexed author
// (comments.commenter_did), not the root post's author. Here another account
// replies to the roster author's post: the reply author gets the row and the
// post author gets nothing.
func TestCommunityLabelNotificationDB_CommentMarkNotifiesTheCommenter(t *testing.T) {
	t.Parallel()
	const (
		commenter      = "did:plc:labelreplyauthor"
		commenterRkey  = "3klabelreply1"
		commenterCID   = "bafyreilabelreplyaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		commentContent = "a reply by another account"
	)
	f := newCommunityLabelDBFixture(t)
	post := f.seedAcceptedPost(t, postDBAlpha)
	_, err := f.db.Exec(`INSERT INTO users (did, handle, pds_url, created_at) VALUES ($1, 'labelreplyauthor.test', 'https://native.pds.test', NOW())`, commenter)
	require.NoError(t, err)
	require.NoError(t, f.comments.HandleEvent(context.Background(), &jetstream.JetstreamEvent{
		Kind: "commit", Did: commenter, TimeUS: time.Now().UnixMicro(),
		Commit: &jetstream.CommitEvent{
			Rev: "3kcommentrev01", Operation: "create", Collection: moderation.CommentCollection,
			RKey: commenterRkey, CID: commenterCID, Record: map[string]any{
				"$type":   moderation.CommentCollection,
				"content": commentContent,
				"reply": map[string]any{
					"root":   map[string]any{"uri": post.URI, "cid": post.CID},
					"parent": map[string]any{"uri": post.URI, "cid": post.CID},
				},
				"createdAt": "2026-11-12T08:00:00Z",
			},
		},
	}), "fixture: indexing the other account's comment")
	commentURI := "at://" + commenter + "/" + moderation.CommentCollection + "/" + commenterRkey
	subject := labelSubjectFor(labelSubjectComment, commentURI, commenterCID, post.URI)
	f.setLabelWriteCID(subject)

	_, err = f.labelContent(rosterModerator, subject, f.labelVersion(t, subject), "label-1")

	require.NoError(t, err, "the mark completes")
	ids := f.labelActionIDs(t, subject)
	require.Len(t, ids, 1, "one label action")
	assert.Equal(t,
		[]storedModerationNotification{markNotification(markedSubject{URI: commentURI, CID: commenterCID, Root: post.URI}, ids[0], markByModeratorDetail())},
		moderationNotificationsFor(t, f.db, commenter, "contentLabeled"), "the commenter's row")
	assert.Empty(t, f.markNotifications(t), "the root post's author gets no row")
}

// B3: the row shares the mark's transaction. A failed notification insert
// fails labelContent: no label action is logged and no decision is active.
func TestCommunityLabelNotificationDB_AFailedRowFailsTheMark(t *testing.T) {
	t.Parallel()
	f := newCommunityLabelDBFixture(t)
	subject := f.seedDecodableLabelSubject(t, labelSubjectPost)
	testkit.ForceFailureOn(t, f.db, "BEFORE INSERT", "notifications", "NEW.reason = 'contentLabeled'")

	_, err := f.labelContent(rosterModerator, subject, f.labelVersion(t, subject), "label-1")

	require.Error(t, err, "the failed contentLabeled row fails the mark")
	assert.Empty(t, f.labelActions(t, subject), "no label action is logged")
	assert.False(t, f.labelDecision(t, subject).Active, "no community label decision is active")
	assert.Empty(t, f.markNotifications(t), "no row")
}

// B4: M's mark commits and the response is lost; the firehose copy of the
// commit completes the open intent with M and writes one row naming M. An
// author restricted by the instance (the gates' authority), or on a PDS the
// gates trust as a bridge, gets no row while the mark still applies.
func TestCommunityLabelNotificationDB_FirehoseFirstCompletion(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		kind   string
		gate   func(t *testing.T, f *communityLabelDBFixture)
		notify bool
	}{
		{name: "post", kind: labelSubjectPost, notify: true},
		{name: "comment", kind: labelSubjectComment, notify: true},
		{
			name: "author restricted by the instance", kind: labelSubjectPost,
			gate: func(t *testing.T, f *communityLabelDBFixture) { restrictAccountByInstance(t, f.db, postDBAuthor) },
		},
		{
			name: "author on a trusted bridge PDS", kind: labelSubjectPost,
			gate: func(t *testing.T, f *communityLabelDBFixture) { f.useBridgeTrustingGates(t) },
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			if row.gate != nil {
				row.gate(t, f)
			}
			subject := f.seedDecodableLabelSubject(t, row.kind)
			f.loseLabelResponse(t, subject, f.labelVersion(t, subject))
			record := f.labelRecord(subject)

			f.deliverContentLabel(t, "create", subject, rosterHeadOneRev, record.CID, record.Value)

			require.Equal(t, []storedLabelAction{localLabelAction(moderation.ActionLabel, rosterModerator, false, subject)},
				f.labelActions(t, subject), "the copy completes the intent with M")
			decision := f.labelDecision(t, subject)
			require.True(t, decision.Exists && decision.Active, "the mark applies")
			want := []storedModerationNotification{}
			if row.notify {
				want = append(want, markNotification(markedDecodable[row.kind], decision.ActionID, markByModeratorDetail()))
			}
			assert.Equal(t, want, f.markNotifications(t), "the author's rows")
		})
	}
}

// B4b: the actor's mark commits and the response is lost; the commit then
// reaches the firehose without matching the open intent (no rev) and applies
// actorless, a fresh record (createdAt an hour ago), writing one row that
// names only the community. The same-key retry completes the intent and
// attributes that label to the actor: M's row gains moderatorDid M, still
// one row; the author's self-mark row is deleted.
func TestCommunityLabelNotificationDB_AttributingAnUnmatchedFirehoseMark(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name  string
		actor string
		want  func(eventID string) []storedModerationNotification
	}{
		{
			name: "moderator", actor: rosterModerator,
			want: func(eventID string) []storedModerationNotification {
				return []storedModerationNotification{markNotification(markedDecodablePost, eventID, markByModeratorDetail())}
			},
		},
		{
			name: "self-mark", actor: postDBAuthor,
			want: func(string) []storedModerationNotification { return []storedModerationNotification{} },
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			now := f.databaseNow(t)
			f.setNotificationActivation(t, now.Add(-30*24*time.Hour))
			if row.actor == postDBAuthor {
				f.grantModerator(t, rosterCommunity, postDBAuthor, "3kauthormoderator1")
			}
			subject := f.seedDecodableLabelSubject(t, labelSubjectPost)
			version := f.labelVersion(t, subject)
			f.loseLabelResponseBy(t, row.actor, subject, version)
			record := f.labelRecord(subject)
			fresh := map[string]any{}
			for key, value := range record.Value {
				fresh[key] = value
			}
			fresh["createdAt"] = now.Add(-time.Hour).Format(time.RFC3339)

			f.deliverContentLabel(t, "create", subject, "", record.CID, fresh)

			actions := f.labelActions(t, subject)
			require.Len(t, actions, 1, "fixture: the unmatched copy logs one label")
			require.Equal(t, "", actions[0].ActorDID, "fixture: the unmatched copy's label is actorless")
			require.Equal(t, "inherited", actions[0].Origin, "fixture: the unmatched copy's label is inherited")
			eventID := f.labelActionIDs(t, subject)[0]
			assert.Equal(t, []storedModerationNotification{markNotification(markedDecodablePost, eventID, actorlessMarkDetail())},
				f.markNotifications(t), "the actorless mark writes one row naming only the community")

			_, err := f.labelContent(row.actor, subject, version, "label-1")

			require.NoError(t, err, "the same-key retry completes the intent")
			require.Equal(t, []storedLabelAction{localLabelAction(moderation.ActionLabel, row.actor, false, subject)},
				f.labelActions(t, subject), "the completion attributes the label to the actor")
			assert.Equal(t, row.want(eventID), f.markNotifications(t), "the author's rows after attribution")
		})
	}
}

// B4b: rosteralpha's mark on a post has an open community appeal. M's
// retraction deletes the record and the response is lost; the delete
// reaches the firehose with no rev, ends the mark actorless and grants the
// appeal: one appealResolved row naming only the community. M's same-key
// retry attributes the retract-label to M: the row gains moderatorDid M.
func TestCommunityLabelNotificationDB_AttributingAnUnmatchedFirehoseRetractionNamesTheGrant(t *testing.T) {
	t.Parallel()
	f := newCommunityAppealDBFixture(t)
	f.setNotificationActivation(t, f.databaseNow(t).Add(-30*24*time.Hour))
	subject, _ := f.markedAppealSubject(t)
	appealID := f.submitCommunityAppeal(t, subject)
	version := f.labelVersion(t, subject)
	f.loseRetractResponse(t, subject)
	appealRow := func(detail map[string]any) []storedModerationNotification {
		return []storedModerationNotification{{
			Reason: "appealResolved", EventID: strconv.FormatInt(appealID, 10), SubjectURI: markedDecodablePost.URI,
			SubjectCID: validString(markedDecodablePost.CID), AppealOutcome: validString("granted"), Detail: detail,
		}}
	}

	f.deliverContentLabel(t, "delete", subject, "", "", nil)

	require.False(t, f.labelDecision(t, subject).Active, "fixture: the unmatched delete ends the mark")
	assert.Equal(t, appealRow(actorlessMarkDetail()), moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"),
		"the actorless grant writes one row naming only the community")

	_, err := f.retractContentLabel(rosterModerator, subject, version, "retract-1")

	require.NoError(t, err, "M's same-key retry completes the intent")
	assert.Equal(t, appealRow(markByModeratorDetail()), moderationNotificationsFor(t, f.db, postDBAuthor, "appealResolved"),
		"the attribution names M on the grant's row")
}

// B5: a mark written outside Coves (no intent) reaches the post consumer. It
// notifies only when its createdAt is within 7 days of index time and after
// notification_activation; the row names only the community.
func TestCommunityLabelNotificationDB_InheritedMarkFreshness(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	for _, row := range []struct {
		name                  string
		createdAgo, activeAgo time.Duration
		notify                bool
	}{
		{name: "8 days old", createdAgo: 8 * day, activeAgo: 30 * day},
		{name: "inside the window but before activation", createdAgo: 3 * day, activeAgo: 2 * day},
		{name: "6 days 23 hours old after activation", createdAgo: 7*day - time.Hour, activeAgo: 30 * day, notify: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			now := f.databaseNow(t)
			f.setNotificationActivation(t, now.Add(-row.activeAgo))
			subject := f.seedDecodableLabelSubject(t, labelSubjectPost)
			body := labelRecordBody(subject, rosterModerator)
			body["createdAt"] = now.Add(-row.createdAgo).Format(time.RFC3339)

			f.deliverContentLabel(t, "create", subject, rosterHeadOneRev, labelBodyCID(t, body), body)

			decision := f.labelDecision(t, subject)
			require.True(t, decision.Exists && decision.Active, "fixture: the inherited mark applies")
			want := []storedModerationNotification{}
			if row.notify {
				want = append(want, markNotification(markedDecodablePost, decision.ActionID, actorlessMarkDetail()))
			}
			assert.Equal(t, want, f.markNotifications(t), "the author's rows")
		})
	}
}

// B6: a mark recorded on a subject not yet indexed is held and notifies
// nobody; when the subject is indexed and its held marks are applied, one
// row is written (a second application writes none). A held record older
// than 7 days notifies nobody when it applies. A comment mark demoted when
// the comment moves to rosterbeta's thread, and re-applied when it moves
// back, writes no further row.
func TestCommunityLabelNotificationDB_HeldMarkNotifiesWhenItApplies(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	for _, row := range []struct {
		name       string
		kind       string
		createdAgo time.Duration
		want       *markedSubject // nil: no row
	}{
		{name: "post", kind: labelSubjectPost, createdAgo: day, want: &markedPost},
		{name: "comment", kind: labelSubjectComment, createdAgo: day, want: &markedComment},
		{name: "8 days old post", kind: labelSubjectPost, createdAgo: 8 * day},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			ctx := context.Background()
			now := f.databaseNow(t)
			f.setNotificationActivation(t, now.Add(-30*day))
			labels := postgres.NewCommunityContentLabelRepository(f.db, f.outcomeGates)
			subject := labelSubjectFor(labelSubjectPost, markedPost.URI, markedPost.CID, markedPost.URI)
			applyHeld := func() error { return labels.ApplyHeldForPost(ctx, subject.URI) }
			if row.kind == labelSubjectComment {
				subject = labelSubjectFor(labelSubjectComment, markedComment.URI, markedComment.CID, markedComment.Root)
				applyHeld = func() error { return labels.ApplyHeldForComment(ctx, subject.URI) }
			}

			require.Equal(t, moderation.CommunityContentLabelHeld, f.recordInherited(t, subject, now.Add(-row.createdAgo)),
				"fixture: the mark on the unindexed subject is held")
			assert.Empty(t, f.markNotifications(t), "a held mark writes no row")

			if row.kind == labelSubjectComment {
				f.seedThread(t)
			} else {
				f.seedAcceptedPost(t, postDBAlpha)
			}
			require.NoError(t, applyHeld(), "the held mark is applied")

			decision := f.labelDecision(t, subject)
			require.True(t, decision.Exists && decision.Active, "fixture: the mark applies")
			want := []storedModerationNotification{}
			if row.want != nil {
				want = append(want, markNotification(*row.want, decision.ActionID, actorlessMarkDetail()))
			}
			assert.Equal(t, want, f.markNotifications(t), "the author's rows after the application")
			require.NoError(t, applyHeld(), "a second application")
			assert.Equal(t, want, f.markNotifications(t), "a second application writes no row")

			if row.kind != labelSubjectComment {
				return
			}
			var rootURI, rootCID string
			require.NoError(t, f.db.QueryRow(`SELECT root_uri, root_cid FROM comments WHERE uri = $1`, subject.URI).
				Scan(&rootURI, &rootCID))
			insertRosterCommunity(t, f.db, rosterBeta, "rosterbeta.test", true)
			betaPost := f.indexAcceptedPost(t, rosterBeta, postDBSeedFor("3kpostbeta1"))
			moveComment := func(uri, cid string) {
				_, err := f.db.Exec(`UPDATE comments SET root_uri = $2, root_cid = $3, parent_uri = $2, parent_cid = $3 WHERE uri = $1`,
					subject.URI, uri, cid)
				require.NoError(t, err)
			}
			moveComment(betaPost.URI, betaPost.CID)
			require.NoError(t, applyHeld(), "the moved comment's mark is reconciled")
			require.False(t, f.labelDecision(t, subject).Active, "fixture: the mark is demoted")
			assert.Equal(t, want, f.markNotifications(t), "the demote writes no row")

			moveComment(rootURI, rootCID)
			require.NoError(t, applyHeld(), "the returned comment's mark is reconciled")
			require.True(t, f.labelDecision(t, subject).Active, "fixture: the mark is re-applied")
			assert.Equal(t, want, f.markNotifications(t), "the re-apply writes no row")
		})
	}
}
