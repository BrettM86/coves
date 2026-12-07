//go:build integration

package postgres

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/moderation"
	"Coves/tests/testkit"
)

// contentRemoved and contentRestored notifications of instance removals (I1)
// over the outcome notification fixture: an admin removes and restores a
// postv2 post, a legacy community-repo post and a comment.

const (
	instanceRemovalSpamReason    = "social.coves.moderation.defs#reasonSpam"
	instanceRemovalRestoreReason = "social.coves.moderation.defs#reasonModeratorDiscretion"
	instanceRemovalPrivateNote   = "private-note-literal"
)

// instanceRemovalSubject is one subject an admin removes: its strongRef, the
// account its rows go to and the thread post a comment row names.
type instanceRemovalSubject struct {
	ref       moderation.StrongRef
	recipient string
	rootURI   string
}

// storedContentNotification is one contentRemoved or contentRestored row.
type storedContentNotification struct {
	Reason, EventID, SubjectURI, SubjectCID, RootPostURI, ActorDID, RecordURI string
	Detail                                                                    map[string]any
}

// contentNotifications is recipientDID's contentRemoved and contentRestored
// rows, oldest first.
func (f *outcomeNotificationFixture) contentNotifications(t *testing.T, recipientDID string) []storedContentNotification {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), `
		SELECT reason, COALESCE(event_id, ''), COALESCE(subject_uri, ''), COALESCE(subject_cid, ''),
		       COALESCE(root_post_uri, ''), COALESCE(actor_did, ''), COALESCE(record_uri, ''),
		       COALESCE(NULLIF((to_jsonb(n) -> 'moderation_detail')::text, 'null'), '')
		FROM notifications n
		WHERE recipient_did = $1 AND reason IN ('contentRemoved', 'contentRestored')
		ORDER BY id
	`, recipientDID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := []storedContentNotification{}
	for rows.Next() {
		var row storedContentNotification
		var detail string
		require.NoError(t, rows.Scan(&row.Reason, &row.EventID, &row.SubjectURI, &row.SubjectCID, &row.RootPostURI,
			&row.ActorDID, &row.RecordURI, &detail))
		if detail != "" {
			require.NoError(t, json.Unmarshal([]byte(detail), &row.Detail))
		}
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

// I1: each subject's removal and restore write one row each to the content's
// author (posts.author_did for the legacy post, whose URI repo is the
// community), with removalScope instance, the subject's community, the
// removal's public reason token as both removalCode and removalReason, no
// moderatorDid and no actor; the comment's rows name its thread post. The
// admin's private note appears in no row. Replaying either call under its
// key writes nothing more. A forced write failure rolls the admin action
// back. A restore of a removal whose post is no longer indexed succeeds and
// notifies the postv2 URI's author.
func TestModerationOutcomeNotification_InstanceRemovalsNotifyTheAuthor(t *testing.T) {
	t.Parallel()
	postv2 := func(t *testing.T, f *outcomeNotificationFixture) instanceRemovalSubject {
		author := f.author(t, "irpost")
		return instanceRemovalSubject{ref: f.post(t, author), recipient: author}
	}
	legacy := func(t *testing.T, f *outcomeNotificationFixture) instanceRemovalSubject {
		author := f.author(t, "irlegacy")
		uri := seedLegacyPost(t, f.db, f.community, author, testkit.TID(), "Legacy community post",
			time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))
		return instanceRemovalSubject{ref: moderation.StrongRef{URI: uri, CID: postContentCID(t, f.db, uri)}, recipient: author}
	}
	comment := func(t *testing.T, f *outcomeNotificationFixture) instanceRemovalSubject {
		commenter := f.author(t, "ircomment")
		root := f.post(t, f.author(t, "irroot"))
		return instanceRemovalSubject{ref: f.comment(t, commenter, root), recipient: commenter, rootURI: root.URI}
	}
	for _, row := range []struct {
		name    string
		subject func(t *testing.T, f *outcomeNotificationFixture) instanceRemovalSubject
		// failRemove or failRestore forces that call's notification write to
		// fail.
		failRemove, failRestore bool
		// unindex drops the post's indexed row between the removal and the
		// restore.
		unindex bool
	}{
		{name: "postv2 post", subject: postv2},
		{name: "legacy community post", subject: legacy},
		{name: "comment", subject: comment},
		{name: "postv2 removal whose notification write fails", subject: postv2, failRemove: true},
		{name: "postv2 restore whose notification write fails", subject: postv2, failRestore: true},
		{name: "postv2 restore after the post is no longer indexed", subject: postv2, unindex: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newOutcomeNotificationFixture(t)
			s := row.subject(t, f)
			detail := map[string]any{
				"communityDid": f.community, "removalScope": "instance",
				"removalCode": instanceRemovalSpamReason, "removalReason": instanceRemovalSpamReason,
			}
			want := func(reason, eventID, subjectCID string) storedContentNotification {
				return storedContentNotification{
					Reason: reason, EventID: eventID, SubjectURI: s.ref.URI, SubjectCID: subjectCID, RootPostURI: s.rootURI,
					Detail: detail,
				}
			}
			removeRequest := moderation.RemoveContentRequest{
				Subject: s.ref, ExpectedVersion: moderationSubjectVersion(t, f.db, s.ref.URI),
				IdempotencyKey: "instance-remove", Reason: instanceRemovalSpamReason, PrivateNote: instanceRemovalPrivateNote,
			}
			if row.failRemove {
				testkit.ForceFailureOn(t, f.db, "BEFORE INSERT", "notifications", "NEW.subject_uri = '"+s.ref.URI+"'")
			}

			removed, err := f.moderation.RemoveContent(t.Context(), outcomeNotificationAdmin, removeRequest)

			if row.failRemove {
				require.Error(t, err, "the forced notification failure fails the removal")
				assert.Zero(t, f.count(t, `SELECT count(*) FROM moderation_actions WHERE subject_uri = $1`, s.ref.URI),
					"no removal action")
				assert.Zero(t, f.count(t, `SELECT count(*) FROM moderation_decisions WHERE subject_uri = $1 AND kind = 'removal' AND active`,
					s.ref.URI), "the content is not removed")
				assert.Equal(t, []storedContentNotification{}, f.contentNotifications(t, s.recipient), "no row")
				return
			}
			require.NoError(t, err, "the instance removal applies")
			require.NotNil(t, removed)
			require.NotNil(t, removed.Action)
			removedRow := want("contentRemoved", removed.Action.ID, s.ref.CID)
			restoreRequest := moderation.RestoreContentRequest{
				ActionID: removed.Action.ID, ReviewedSubject: &s.ref,
				ExpectedVersion: moderationSubjectVersion(t, f.db, s.ref.URI),
				IdempotencyKey:  "instance-restore", Reason: instanceRemovalRestoreReason, PrivateNote: instanceRemovalPrivateNote,
			}
			if row.unindex {
				_, err := f.db.ExecContext(t.Context(), `DELETE FROM posts WHERE uri = $1`, s.ref.URI)
				require.NoError(t, err, "fixture: the post is no longer indexed")
				restoreRequest.ReviewedSubject = nil
			}
			if row.failRestore {
				testkit.ForceFailureOn(t, f.db, "BEFORE INSERT", "notifications", "NEW.subject_uri = '"+s.ref.URI+"'")
			}

			restored, err := f.moderation.RestoreContent(t.Context(), outcomeNotificationAdmin, restoreRequest)

			if row.failRestore {
				require.Error(t, err, "the forced notification failure fails the restore")
				assert.Zero(t, f.count(t, `SELECT count(*) FROM moderation_actions WHERE subject_uri = $1 AND action = 'restore'`,
					s.ref.URI), "no restore action")
				assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM moderation_decisions WHERE subject_uri = $1 AND kind = 'removal' AND active`,
					s.ref.URI), "the removal stays active")
				assert.Equal(t, []storedContentNotification{removedRow}, f.contentNotifications(t, s.recipient),
					"only the removal's row")
				return
			}
			require.NoError(t, err, "the instance restore applies")
			require.NotNil(t, restored)
			require.NotNil(t, restored.Action)
			got := f.contentNotifications(t, s.recipient)
			if row.unindex && len(got) == 2 {
				// The restore of an unindexed post has no indexed CID to pin;
				// its row's CID is not part of this contract.
				got[1].SubjectCID = s.ref.CID
			}
			assert.Equal(t, []storedContentNotification{removedRow, want("contentRestored", restored.Action.ID, s.ref.CID)},
				got, "one removal row and one restore row to the author")
			assert.Zero(t, f.count(t, `SELECT count(*) FROM notifications n WHERE to_jsonb(n)::text LIKE '%' || $1 || '%'`,
				instanceRemovalPrivateNote), "the private note is in no row")

			_, err = f.moderation.RemoveContent(t.Context(), outcomeNotificationAdmin, removeRequest)
			require.NoError(t, err, "the removal replays under its key")
			_, err = f.moderation.RestoreContent(t.Context(), outcomeNotificationAdmin, restoreRequest)
			require.NoError(t, err, "the restore replays under its key")

			replayed := f.contentNotifications(t, s.recipient)
			if row.unindex && len(replayed) == 2 {
				replayed[1].SubjectCID = s.ref.CID
			}
			assert.Equal(t, []storedContentNotification{removedRow, want("contentRestored", restored.Action.ID, s.ref.CID)},
				replayed, "the replays write nothing")
		})
	}
}
