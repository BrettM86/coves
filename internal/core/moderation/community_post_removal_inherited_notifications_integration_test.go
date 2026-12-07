//go:build integration

package moderation_test

import (
	"testing"
	"time"

	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community post removal and restore notifications written by inherited
// changes (P3): commits of the post's removal record in rosteralpha's repo
// with no local intent, handed to the production post consumer whose
// admission repository carries the instance's gates. A removal create or
// update is judged by the record's createdAt, a removal delete (an inherited
// restore, which carries no createdAt) by the event's time_us, each against
// the notification_activation row and DB now() less 168 hours. Times are
// relative to DB now() with margins of hours, and each row crosses the clock
// it ignores. Inherited rows carry no moderatorDid: the record's moderator is
// not trusted.

const (
	inheritedRemovalCID    = "bafyreiainheritedremovalaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	inheritedRewriteCID    = "bafyreiainheritedrewriteaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	inheritedAcceptanceCID = "bafyreiainheritedacceptanceaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	inheritedRewriteReason   = "Reposted from a banned account"
	inheritedOtherHostCode   = "other-host-code"
	inheritedOtherHostReason = "Breaks the origin host's rule 7"
)

// deliverPostAt hands one rosteralpha commit to the post consumer, emitted
// at eventTime (time_us), and returns its error.
func (f *communityPostDBFixture) deliverPostAt(op, collection, rkey, rev, cid string, record map[string]any, eventTime time.Time) error {
	event := postStandEvent(op, collection, rkey, rev, cid, record)
	event.TimeUS = eventTime.UnixMicro()
	return f.deliverPost(event)
}

// deliverInheritedRemoval hands an inherited removal commit at rev emitted at
// eventTime to the post consumer: the removal create (cid, body), then the
// acceptance delete. It returns the first error.
func (f *communityPostDBFixture) deliverInheritedRemoval(post seededCommunityPost, rev, cid string, body map[string]any, eventTime time.Time) error {
	if err := f.deliverPostAt("create", posts.RemovalCollection, post.SubjectRkey, rev, cid, body, eventTime); err != nil {
		return err
	}
	return f.deliverPostAt("delete", posts.AcceptanceCollection, post.SubjectRkey, rev, "", nil, eventTime)
}

// deliverInheritedRestore hands an inherited restore commit at rev emitted at
// eventTime to the post consumer: the removal delete and the acceptance
// create pinned to the post's CID (createdAt eventTime), acceptance first
// when acceptanceFirst. It returns the first error.
func (f *communityPostDBFixture) deliverInheritedRestore(post seededCommunityPost, rev string, eventTime time.Time, acceptanceFirst bool) error {
	removalDelete := func() error {
		return f.deliverPostAt("delete", posts.RemovalCollection, post.SubjectRkey, rev, "", nil, eventTime)
	}
	acceptance := func() error {
		return f.deliverPostAt("create", posts.AcceptanceCollection, post.SubjectRkey, rev, inheritedAcceptanceCID,
			acceptanceRecordBody(post, recordTime(eventTime)), eventTime)
	}
	steps := []func() error{removalDelete, acceptance}
	if acceptanceFirst {
		steps = []func() error{acceptance, removalDelete}
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// inheritedContentNotifications is the author's contentRemoved and
// contentRestored rows other than those of an instance action, oldest first.
func (f *communityPostDBFixture) inheritedContentNotifications(t *testing.T) []storedModerationNotification {
	t.Helper()
	rows, err := f.db.Query(`SELECT id FROM moderation_actions WHERE scope_kind = 'instance'`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	instance := map[string]bool{}
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		instance[id] = true
	}
	require.NoError(t, rows.Err())
	out := []storedModerationNotification{}
	for _, row := range moderationNotificationsFor(t, f.db, postDBAuthor, "contentRemoved", "contentRestored") {
		if !instance[row.EventID] {
			out = append(out, row)
		}
	}
	return out
}

// wantInheritedNotifications resolves want against the inherited post
// actions: each row's action is the index of its event among them.
func (f *communityPostDBFixture) wantInheritedNotifications(t *testing.T, want []wantContentRow) []storedModerationNotification {
	t.Helper()
	ids := f.postActionIDsOf(t, "inherited")
	out := []storedModerationNotification{}
	for _, row := range want {
		require.Greater(t, len(ids), row.action, "an expected row names a logged inherited action")
		out = append(out, postAlphaContentNotification(row.reason, ids[row.action], row.detail))
	}
	return out
}

// inheritedRemovalDetail is the moderation_detail of an inherited community
// removal of the post with code and reason, and of the restore lifting it:
// no moderatorDid.
func inheritedRemovalDetail(code, reason string) map[string]any {
	return map[string]any{
		"communityDid": "did:plc:rosteralpha", "removalScope": "community",
		"removalCode": code, "removalReason": reason,
	}
}

var (
	inheritedOffTopic           = inheritedRemovalDetail("off-topic", "Selling followers")
	inheritedRemovedFirst       = wantContentRow{reason: "contentRemoved", action: 0, detail: inheritedOffTopic}
	inheritedRestoredAfterFirst = wantContentRow{reason: "contentRestored", action: 1, detail: inheritedOffTopic}
)

// P3: inherited removals and restores reach the author only when fresh by
// their own clock (create: record createdAt; delete: event time_us) and after
// activation. An outbox echo of the instance's own removal or restore, and a
// rewrite of an already-active removal, write nothing; so do a removal and
// restore of a post not indexed in the removing community (no posts row,
// another community's post, another collection), which still apply, and a
// removal delete stale under the watermark. A forced write failure
// fails the event and leaves the admission as it was; a redelivery writes no
// second row.
func TestCommunityPostRemovalNotificationDB_InheritedViaConsumer(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	type env struct {
		f    *communityPostDBFixture
		post seededCommunityPost
		now  time.Time
	}
	// removal is an inherited off-topic removal record created createdAge
	// before now.
	removal := func(e env, createdAge time.Duration) map[string]any {
		return removalRecordBody(e.post, "off-topic", postDBRemovalReason, recordTime(e.now.Add(-createdAge)))
	}
	// standRemoval indexes removal(createdAge) at head one, emitted eventAge
	// before now.
	standRemoval := func(createdAge, eventAge time.Duration) func(t *testing.T, e env) {
		return func(t *testing.T, e env) {
			require.NoError(t, e.f.deliverInheritedRemoval(e.post, rosterHeadOneRev, inheritedRemovalCID,
				removal(e, createdAge), e.now.Add(-eventAge)), "fixture: the inherited removal applies")
			require.Equal(t, posts.AdmissionStatusRemoved, e.f.admission(t, e.post.URI).Status,
				"fixture: the inherited removal is indexed")
		}
	}
	removeAt := func(createdAge, eventAge time.Duration) func(t *testing.T, e env) error {
		return func(t *testing.T, e env) error {
			return e.f.deliverInheritedRemoval(e.post, rosterHeadOneRev, inheritedRemovalCID, removal(e, createdAge),
				e.now.Add(-eventAge))
		}
	}
	restoreAt := func(eventAge time.Duration, acceptanceFirst bool) func(t *testing.T, e env) error {
		return func(t *testing.T, e env) error {
			return e.f.deliverInheritedRestore(e.post, rosterHeadTwoRev, e.now.Add(-eventAge), acceptanceFirst)
		}
	}
	// instanceRemoves has the instance admin remove the post through the
	// outbox at coexistHeadOne and the outbox's record's firehose copy reach
	// the consumer.
	instanceRemoves := func(t *testing.T, e env) (*postDBInstanceModeration, *moderation.Action) {
		instance := e.f.instanceModeration(t)
		e.f.setCommitHead(coexistHeadOne)
		e.f.setRemovalWriteCID(e.post, coexistInstanceRemovalCID)
		return instance, instance.removeContent(t, e.post, "inherited-instance-remove")
	}
	// unindexedPost is a post of the author with no posts row: a community's
	// removal of it outran its index.
	unindexedPost := func() seededCommunityPost {
		uri := "at://" + postDBAuthor + "/" + moderation.PostV2Collection + "/3kunindexed1"
		return seededCommunityPost{URI: uri, CID: "bafyreiunindexedpostaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SubjectRkey: posts.SubjectRkey(uri)}
	}
	// otherCollectionPost is a record of the author outside the postv2
	// collection.
	otherCollectionPost := func() seededCommunityPost {
		uri := "at://" + postDBAuthor + "/app.bsky.feed.post/3kothercollection1"
		return seededCommunityPost{URI: uri, CID: "bafyreiothercollectionaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SubjectRkey: posts.SubjectRkey(uri)}
	}
	// deliverIn hands one commit in communityDID's repo, emitted at now, to
	// the post consumer.
	deliverIn := func(e env, communityDID, op, rkey, rev, cid string, record map[string]any) error {
		event := postStandEventIn(communityDID, op, posts.RemovalCollection, rkey, rev, cid, record)
		event.TimeUS = e.now.UnixMicro()
		return e.f.deliverPost(event)
	}
	outboxEcho := func(t *testing.T, e env) error {
		outboxRemoval := e.f.standRecord(posts.RemovalCollection, e.post.SubjectRkey)
		require.NotNil(t, outboxRemoval, "fixture: the outbox wrote the community's removal record")
		require.Equal(t, coexistInstanceRemovalCID, outboxRemoval.CID, "fixture: the outbox's removal record")
		return e.f.deliverInheritedRemoval(e.post, coexistHeadOne.Rev, outboxRemoval.CID, outboxRemoval.Value, e.now)
	}

	for _, row := range []struct {
		name string
		// activationAge is how long before now notifications activated
		// (default 30 days).
		activationAge time.Duration
		setup         func(t *testing.T, e env)
		deliver       func(t *testing.T, e env) error
		fail          bool
		// redeliver delivers again after the check and must change nothing.
		redeliver bool
		want      []wantContentRow
		// status is the admission's status after deliver; "" is unchecked.
		status posts.AdmissionStatus
	}{
		{
			name: "removal record 8 days old, event fresh", deliver: removeAt(8*day, 0),
			want: []wantContentRow{}, status: posts.AdmissionStatusRemoved,
		},
		{
			name: "removal record before activation", activationAge: 2 * day, deliver: removeAt(3*day, 0),
			want: []wantContentRow{}, status: posts.AdmissionStatusRemoved,
		},
		{
			name: "removal record 6d23h old, event 8 days old", deliver: removeAt(6*day+23*time.Hour, 8*day),
			want: []wantContentRow{inheritedRemovedFirst}, status: posts.AdmissionStatusRemoved,
		},
		{
			name: "outbox echo of an instance removal",
			setup: func(t *testing.T, e env) {
				_, _ = instanceRemoves(t, e)
			},
			deliver: outboxEcho, want: []wantContentRow{},
		},
		{
			name: "restore event 8 days old lifting a fresh removal", setup: standRemoval(time.Hour, 8*day),
			deliver: restoreAt(8*day, false),
			want:    []wantContentRow{inheritedRemovedFirst}, status: posts.AdmissionStatusAccepted,
		},
		{
			name: "restore event before activation lifting a fresh removal", activationAge: 2 * day,
			setup: standRemoval(time.Hour, 3*day), deliver: restoreAt(3*day, false),
			want: []wantContentRow{inheritedRemovedFirst}, status: posts.AdmissionStatusAccepted,
		},
		{
			name: "fresh restore lifting a removal 8 days old", setup: standRemoval(8*day, 0),
			deliver: restoreAt(0, false),
			want:    []wantContentRow{inheritedRestoredAfterFirst}, status: posts.AdmissionStatusAccepted,
		},
		{
			name: "fresh restore with its acceptance first", setup: standRemoval(8*day, 0),
			deliver: restoreAt(0, true),
			want:    []wantContentRow{inheritedRestoredAfterFirst}, status: posts.AdmissionStatusAccepted,
		},
		{
			// The outbox's restore commits its delete at head two but its
			// admission stamp fails (the index refuses to drop the removal
			// record), so the stamp is still owed and the record indexed when
			// the delete's firehose copy arrives.
			name: "restore committed by the instance outbox, its stamp still owed",
			setup: func(t *testing.T, e env) {
				instance, adminRemoval := instanceRemoves(t, e)
				require.NoError(t, outboxEcho(t, e), "fixture: the outbox's removal is indexed")
				_, err := e.f.db.Exec(`
					CREATE FUNCTION inherited_removal_release_failure() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN RAISE EXCEPTION 'removal record release forced failure'; END $$;
					CREATE TRIGGER inherited_removal_release_failure BEFORE DELETE ON community_post_removal_records
					FOR EACH ROW EXECUTE FUNCTION inherited_removal_release_failure()`)
				require.NoError(t, err)
				e.f.setCommitHead(coexistHeadTwo)
				instance.restoreContent(t, e.post, adminRemoval, "inherited-instance-restore")
				_, err = e.f.db.Exec(`
					DROP TRIGGER inherited_removal_release_failure ON community_post_removal_records;
					DROP FUNCTION inherited_removal_release_failure()`)
				require.NoError(t, err)
				require.Nil(t, e.f.standRecord(posts.RemovalCollection, e.post.SubjectRkey),
					"fixture: the outbox deleted the removal record")
				var owed string
				require.NoError(t, e.f.db.QueryRow(`
					SELECT COALESCE(restore_stamp_rev, '') FROM moderation_community_record_writes WHERE subject_uri = $1
				`, e.post.URI).Scan(&owed))
				require.Equal(t, coexistHeadTwo.Rev, owed, "fixture: the outbox's restore stamp is owed")
				require.Equal(t, coexistInstanceRemovalCID, e.f.indexedRemovalCID(t, e.post.URI),
					"fixture: the outbox's removal record is still indexed")
			},
			deliver: func(t *testing.T, e env) error {
				return e.f.deliverPostAt("delete", posts.RemovalCollection, e.post.SubjectRkey, coexistHeadTwo.Rev, "", nil, e.now)
			},
			want: []wantContentRow{},
		},
		{
			name: "rewrite of an active removal with a new CID, code and reason", setup: standRemoval(time.Hour, 0),
			deliver: func(t *testing.T, e env) error {
				return e.f.deliverPostAt("update", posts.RemovalCollection, e.post.SubjectRkey, rosterHeadTwoRev,
					inheritedRewriteCID, removalRecordBody(e.post, "spam", inheritedRewriteReason, recordTime(e.now)), e.now)
			},
			want: []wantContentRow{inheritedRemovedFirst}, status: posts.AdmissionStatusRemoved,
		},
		{
			name: "removal record naming the author as moderator",
			deliver: func(t *testing.T, e env) error {
				return e.f.deliverInheritedRemoval(e.post, rosterHeadOneRev, inheritedRemovalCID,
					moderatorRemovalRecordBody(e.post, postDBAuthor, "off-topic", postDBRemovalReason,
						recordTime(e.now.Add(-time.Hour))), e.now)
			},
			want: []wantContentRow{inheritedRemovedFirst}, status: posts.AdmissionStatusRemoved,
		},
		{
			name: "removal with another host's code, then its restore",
			deliver: func(t *testing.T, e env) error {
				if err := e.f.deliverInheritedRemoval(e.post, rosterHeadOneRev, inheritedRemovalCID,
					removalRecordBody(e.post, inheritedOtherHostCode, inheritedOtherHostReason,
						recordTime(e.now.Add(-time.Hour))), e.now); err != nil {
					return err
				}
				return e.f.deliverInheritedRestore(e.post, rosterHeadTwoRev, e.now, false)
			},
			want: []wantContentRow{
				{reason: "contentRemoved", action: 0, detail: inheritedRemovalDetail("other-host-code", "Breaks the origin host's rule 7")},
				{reason: "contentRestored", action: 1, detail: inheritedRemovalDetail("other-host-code", "Breaks the origin host's rule 7")},
			},
			status: posts.AdmissionStatusAccepted,
		},
		{
			// The post has no posts row, so neither change can show it
			// belongs to the community: both apply and notify nobody.
			name: "removal of an unindexed post, then its record delete",
			deliver: func(t *testing.T, e env) error {
				post := unindexedPost()
				if err := e.f.deliverInheritedRemoval(post, rosterHeadOneRev, inheritedRemovalCID,
					removalRecordBody(post, "off-topic", postDBRemovalReason, recordTime(e.now.Add(-time.Hour))), e.now); err != nil {
					return err
				}
				if err := e.f.deliverPostAt("delete", posts.RemovalCollection, post.SubjectRkey, rosterHeadTwoRev, "", nil, e.now); err != nil {
					return err
				}
				assert.Equal(t, posts.AdmissionStatusPending, e.f.admission(t, post.URI).Status, "the removal is lifted")
				return nil
			},
			want: []wantContentRow{}, status: posts.AdmissionStatusAccepted,
		},
		{
			// Another indexed community removes, then restores, the
			// author's post in rosteralpha.
			name: "removal and restore by a community the post is not in",
			setup: func(t *testing.T, e env) {
				insertRosterCommunity(t, e.f.db, postDBUnhostedCommunity, "rosterbridged.test", false)
			},
			deliver: func(t *testing.T, e env) error {
				if err := deliverIn(e, postDBUnhostedCommunity, "create", e.post.SubjectRkey, rosterHeadOneRev, inheritedRemovalCID,
					removalRecordBody(e.post, "off-topic", postDBRemovalReason, recordTime(e.now.Add(-time.Hour)))); err != nil {
					return err
				}
				return deliverIn(e, postDBUnhostedCommunity, "delete", e.post.SubjectRkey, rosterHeadTwoRev, "", nil)
			},
			want: []wantContentRow{}, status: posts.AdmissionStatusAccepted,
		},
		{
			name: "removal of a record outside the postv2 collection",
			deliver: func(t *testing.T, e env) error {
				post := otherCollectionPost()
				return deliverIn(e, rosterCommunity, "create", post.SubjectRkey, rosterHeadOneRev, inheritedRemovalCID,
					removalRecordBody(post, "off-topic", postDBRemovalReason, recordTime(e.now.Add(-time.Hour))))
			},
			want: []wantContentRow{}, status: posts.AdmissionStatusAccepted,
		},
		{
			// A newer commit's acceptance (head three) is indexed before head
			// two's removal delete: the delete is stale under the watermark
			// and lifts nothing itself.
			name: "removal delete older than the admission's watermark", setup: standRemoval(time.Hour, 0),
			deliver: func(t *testing.T, e env) error {
				if err := e.f.deliverPostAt("create", posts.AcceptanceCollection, e.post.SubjectRkey, rosterHeadThreeRev,
					inheritedAcceptanceCID, acceptanceRecordBody(e.post, recordTime(e.now)), e.now); err != nil {
					return err
				}
				return e.f.deliverPostAt("delete", posts.RemovalCollection, e.post.SubjectRkey, rosterHeadTwoRev, "", nil, e.now)
			},
			want: []wantContentRow{inheritedRemovedFirst}, status: posts.AdmissionStatusAccepted,
		},
		{
			name: "removal whose notification write fails", deliver: removeAt(time.Hour, 0), fail: true,
			want: []wantContentRow{}, status: posts.AdmissionStatusAccepted,
		},
		{
			name: "restore whose notification write fails", setup: standRemoval(8*day, 0),
			deliver: restoreAt(0, false), fail: true,
			want: []wantContentRow{}, status: posts.AdmissionStatusRemoved,
		},
		{
			name: "removal redelivered", deliver: removeAt(time.Hour, 0), redeliver: true,
			want: []wantContentRow{inheritedRemovedFirst}, status: posts.AdmissionStatusRemoved,
		},
		{
			name: "restore redelivered", setup: standRemoval(8*day, 0), deliver: restoreAt(0, false), redeliver: true,
			want: []wantContentRow{inheritedRestoredAfterFirst}, status: posts.AdmissionStatusAccepted,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f, post := newPostRemovalNotificationFixture(t)
			now := f.databaseNow(t)
			activationAge := 30 * day
			if row.activationAge != 0 {
				activationAge = row.activationAge
			}
			f.setNotificationActivation(t, now.Add(-activationAge))
			e := env{f: f, post: post, now: now}
			if row.setup != nil {
				row.setup(t, e)
			}
			actionsBefore := f.postActions(t)
			if row.fail {
				failModerationNotifications(t, f.db, postDBAuthor)
			}

			err := row.deliver(t, e)

			if row.fail {
				require.Error(t, err, "the forced notification failure fails the event")
				assert.Equal(t, actionsBefore, f.postActions(t), "no action is logged")
			} else {
				require.NoError(t, err, "the consumer applies the event")
			}
			assert.Equal(t, f.wantInheritedNotifications(t, row.want), f.inheritedContentNotifications(t), "the author's rows")
			if row.status != "" {
				assert.Equal(t, row.status, f.admission(t, post.URI).Status, "the admission's status")
			}
			if !row.redeliver {
				return
			}

			require.NoError(t, row.deliver(t, e), "the redelivery applies")

			assert.Equal(t, f.wantInheritedNotifications(t, row.want), f.inheritedContentNotifications(t),
				"the redelivery writes no second row")
		})
	}
}
