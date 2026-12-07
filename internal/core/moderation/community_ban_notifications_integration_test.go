//go:build integration

package moderation_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/atproto/jetstream"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/communities"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community ban notifications written by the local entry paths against real
// Postgres: the service's own completion (B1), the firehose copy completing
// an open intent (B2) and the expired-intent sweep (B4). The fixture's action
// store and ban repository carry moderation outcome gates for the instance
// fixtures.InstanceDID() that trust banNotificationBridgeHost. Rows are read
// back from the notifications table; event IDs from the moderation_actions
// rows the changes logged.

// banNotificationBridgeHost is the PDS host the fixture's gates trust as a
// bridge.
const banNotificationBridgeHost = "https://bridge.ban-notification.test" // coves:allow-host-literal: inert users.pds_url fixture the gates compare; never dialled

// banNotificationExpiryEditCID is the CID the fake repo gives the expiry edit
// of banSubject's ban record.
const banNotificationExpiryEditCID = "bafyreiabanexpiryeditaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type banNotificationBridgeHosts struct{}

func (banNotificationBridgeHosts) TrustsPDS(url string) bool { return url == banNotificationBridgeHost }

// newBanNotificationFixture is newCommunityBanDBFixture whose action store
// and ban repository are built with gates for fixtures.InstanceDID() that
// trust banNotificationBridgeHost.
func newBanNotificationFixture(t *testing.T) *communityBanDBFixture {
	t.Helper()
	f := newCommunityBanDBFixture(t)
	gates, err := notifications.NewModerationOutcomeGates(fixtures.InstanceDID(), banNotificationBridgeHosts{})
	require.NoError(t, err)
	f.config.Store = postgres.NewCommunityActionRepository(f.db, f.db, gates)
	f.service = moderation.NewCommunityActionService(f.config)
	f.bans = postgres.NewCommunityBanRepository(f.db, gates)
	return f
}

// banNotifications is recipientDID's communityBanned and communityUnbanned
// rows, oldest first.
func (f *communityBanDBFixture) banNotifications(t *testing.T, recipientDID string) []storedModerationNotification {
	t.Helper()
	return moderationNotificationsFor(t, f.db, recipientDID, "communityBanned", "communityUnbanned")
}

// rosterBanNotification is the row a ban change in rosteralpha writes for
// banSubject: subject the community, no CID, root, actor or record.
func rosterBanNotification(reason, eventID string, detail map[string]any) storedModerationNotification {
	return storedModerationNotification{Reason: reason, EventID: eventID, SubjectURI: "at://did:plc:rosteralpha", Detail: detail}
}

// banRecordGateRev is the rev gate of banSubject's ban record, "" when none.
func (f *communityBanDBFixture) banRecordGateRev(t *testing.T) string {
	t.Helper()
	var rev sql.NullString
	err := f.db.QueryRow(`SELECT rev FROM jetstream_record_revs WHERE record_uri = $1`, banSubjectURI).Scan(&rev)
	if err == sql.ErrNoRows {
		return ""
	}
	require.NoError(t, err)
	return rev.String
}

// openBanIntents counts rosteralpha's open intents.
func (f *communityBanDBFixture) openBanIntents(t *testing.T) int {
	t.Helper()
	var open int
	require.NoError(t, f.db.QueryRow(`
		SELECT COUNT(*) FROM community_write_intents WHERE community_did = $1 AND state = 'open'
	`, rosterCommunity).Scan(&open))
	return open
}

// moderatorBanDetail is the moderation_detail of a ban by M.
func moderatorBanDetail(reason, expiresAt string) map[string]any {
	return map[string]any{"moderatorDid": "did:plc:troublemaker456", "banReason": reason, "banExpiresAt": expiresAt}
}

// moderatorUnbanDetail is the moderation_detail of an unban by M.
var moderatorUnbanDetail = map[string]any{"moderatorDid": "did:plc:troublemaker456"}

// I6 (B1): M bans banSubject, edits the ban's reason, then its expiry, then
// unbans it. Each completion writes exactly one row for the banned account
// naming that completion's action: communityBanned three times, then
// communityUnbanned, subject the community, no CID, root, actor or record,
// and the moderator, reason and expiry in moderation_detail.
func TestCommunityBanNotificationDB_LocalChangesNotifyTheBannedAccount(t *testing.T) {
	t.Parallel()
	f := newBanNotificationFixture(t)
	farExpiry := banDBFarExpiry
	editedExpiry := time.Date(2098, 6, 1, 0, 0, 0, 0, time.UTC)

	_, err := f.ban(rosterModerator, banSubject, banReason, &farExpiry, 0, "ban-1")
	require.NoError(t, err, "M bans the account")

	f.clock.Set(rosterClockStart.Add(time.Minute))
	f.setBanWriteCID(banDBRewrittenCID)
	f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
	_, err = f.ban(rosterModerator, banSubject, banDBRewriteReason, &farExpiry, 1, "ban-2")
	require.NoError(t, err, "M edits the ban's reason")

	f.clock.Set(rosterClockStart.Add(2 * time.Minute))
	f.setBanWriteCID(banNotificationExpiryEditCID)
	f.setCommitHead(pds.LatestCommit{CID: commentDBHeadThreeCID, Rev: rosterHeadThreeRev})
	_, err = f.ban(rosterModerator, banSubject, banDBRewriteReason, &editedExpiry, 2, "ban-3")
	require.NoError(t, err, "M edits the ban's expiry")

	f.clock.Set(rosterClockStart.Add(3 * time.Minute))
	f.setCommitHead(pds.LatestCommit{CID: postFirehoseHeadFourCID, Rev: postFirehoseHeadFourRev})
	_, err = f.unban(rosterModerator, banSubject, 3, "unban-1")
	require.NoError(t, err, "M unbans the account")

	actions := f.banActions(t, banSubject)
	require.Len(t, actions, 4, "fixture: three removes and one restore")
	assert.Equal(t, []storedModerationNotification{
		rosterBanNotification("communityBanned", actions[0].ID,
			moderatorBanDetail("Spamming invite links", "2099-01-01T00:00:00Z")),
		rosterBanNotification("communityBanned", actions[1].ID,
			moderatorBanDetail("Evading an earlier ban", "2099-01-01T00:00:00Z")),
		rosterBanNotification("communityBanned", actions[2].ID,
			moderatorBanDetail("Evading an earlier ban", "2098-06-01T00:00:00Z")),
		rosterBanNotification("communityUnbanned", actions[3].ID, moderatorUnbanDetail),
	}, f.banNotifications(t, banSubject))
}

// I6 (B1), Q-02a: M's unban of a standing ban notifies the account while the
// ban is in force, and writes nothing when the ban's expiry already passed.
func TestCommunityBanNotificationDB_UnbanOfAStandingBan(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name      string
		expiresAt time.Time
		notifies  bool
	}{
		{name: "ban in force", expiresAt: banDBFarExpiry, notifies: true},
		{name: "ban whose expiry passed", expiresAt: banDBLapsedExpiry},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newBanNotificationFixture(t)
			expiresAt := row.expiresAt
			f.standBan(t, banReason, &expiresAt)

			_, err := f.unban(rosterModerator, banSubject, 1, "unban-1")

			require.NoError(t, err, "M unbans the account")
			assert.False(t, f.banRowExists(t, banSubject), "the ban is lifted")
			actions := f.banActions(t, banSubject)
			require.Len(t, actions, 1, "one restore naming M")
			want := []storedModerationNotification{}
			if row.notifies {
				want = append(want, rosterBanNotification("communityUnbanned", actions[0].ID, moderatorUnbanDetail))
			}
			assert.Equal(t, want, f.banNotifications(t, banSubject))
		})
	}
}

// I6 (B1): M's ban commits and its response is lost; the same-key retry
// completes it. With no later change of the record the retry's completion
// notifies; when a change outside Coves landed after M's commit, the retry's
// completion is superseded (the record's gate is past its guard) and its
// action notifies nothing.
func TestCommunityBanNotificationDB_RetriedBanCompletion(t *testing.T) {
	t.Parallel()
	expiry := banDBFarExpiry
	for _, row := range []struct {
		name       string
		superseded bool
	}{
		{name: "retry completes the lost ban"},
		{name: "retry after a later change outside Coves", superseded: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newBanNotificationFixture(t)
			f.setBanWriteCID(banLocalBodyCID)
			f.loseNextResponse()
			_, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
			require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the response is lost")
			if row.superseded {
				f.deliverBan(t, rosterCommunity, "update", rosterHeadThreeRev, banExternalCID,
					banRecordBody(banExternalReason, nil, "2026-11-13T12:30:00Z"))
			}

			result, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")

			require.NoError(t, err, "the same-key retry settles the lost commit")
			require.NotNil(t, result)
			var own []storedModerationNotification
			for _, notification := range f.banNotifications(t, banSubject) {
				if notification.EventID == result.ActionID {
					own = append(own, notification)
				}
			}
			if row.superseded {
				assert.Empty(t, own, "the superseded completion notifies nothing")
				return
			}
			assert.Equal(t, []storedModerationNotification{rosterBanNotification("communityBanned", result.ActionID,
				moderatorBanDetail("Spamming invite links", "2099-01-01T00:00:00Z"))}, own)
		})
	}
}

// I6 (B1): replays of a completed ban and unban (the same-key request and
// the commit's same-rev firehose copy) write no second row.
func TestCommunityBanNotificationDB_ReplayedCompletionNotifiesOnce(t *testing.T) {
	t.Parallel()
	f := newBanNotificationFixture(t)
	expiry := banDBFarExpiry
	_, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
	require.NoError(t, err, "M bans the account")
	_, err = f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
	require.NoError(t, err, "the same-key ban replays")
	f.deliverBan(t, rosterCommunity, "create", rosterHeadOneRev, banWrittenCID,
		moderatorBanRecordBody(rosterModerator, banReason, &expiry, banLocalCreatedAt))
	f.clock.Set(rosterClockStart.Add(time.Minute))
	f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
	_, err = f.unban(rosterModerator, banSubject, 1, "unban-1")
	require.NoError(t, err, "M unbans the account")
	_, err = f.unban(rosterModerator, banSubject, 1, "unban-1")
	require.NoError(t, err, "the same-key unban replays")
	f.deliverBan(t, rosterCommunity, "delete", rosterHeadTwoRev, "", nil)

	actions := f.banActions(t, banSubject)
	require.Len(t, actions, 2, "fixture: one remove and one restore")
	assert.Equal(t, []storedModerationNotification{
		rosterBanNotification("communityBanned", actions[0].ID,
			moderatorBanDetail("Spamming invite links", "2099-01-01T00:00:00Z")),
		rosterBanNotification("communityUnbanned", actions[1].ID, moderatorUnbanDetail),
	}, f.banNotifications(t, banSubject))
}

// I6 (B1): a failed notification write fails M's ban and unban: the local
// completion rolls back, so the ban index, the action log and the version are
// as before and the intent stays open.
func TestCommunityBanNotificationDB_FailedNotificationRollsBackTheCompletion(t *testing.T) {
	t.Parallel()
	expiry := banDBFarExpiry
	for _, row := range []struct {
		name  string
		unban bool
	}{
		{name: "ban"},
		{name: "unban", unban: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newBanNotificationFixture(t)
			act := func() error {
				_, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
				return err
			}
			if row.unban {
				require.NoError(t, act(), "fixture: M bans the account")
				f.clock.Set(rosterClockStart.Add(time.Minute))
				f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
				act = func() error {
					_, err := f.unban(rosterModerator, banSubject, 1, "unban-1")
					return err
				}
			}
			banBefore := f.banRowIn(t, rosterCommunity, banSubject)
			actionsBefore := f.banActions(t, banSubject)
			versionBefore := f.accountVersion(t, banSubject)
			notificationsBefore := f.banNotifications(t, banSubject)
			failModerationNotifications(t, f.db, banSubject)

			err := act()

			require.Error(t, err, "the forced notification failure fails the change")
			assert.Equal(t, banBefore, f.banRowIn(t, rosterCommunity, banSubject), "the ban index is unchanged")
			assert.Equal(t, actionsBefore, f.banActions(t, banSubject), "no action is logged")
			assert.Equal(t, versionBefore, f.accountVersion(t, banSubject), "the version is unchanged")
			assert.Equal(t, 1, f.openBanIntents(t), "the intent stays open")
			assert.Equal(t, notificationsBefore, f.banNotifications(t, banSubject), "no row is written")
		})
	}
}

// completeLostBanThroughTheRepository has M's ban commit with its response
// lost, optionally rewrites the stored intent's actor to actorDID, and
// completes that intent through the action store at the commit, as the
// service's reconciliation would.
func (f *communityBanDBFixture) completeLostBanThroughTheRepository(t *testing.T, actorDID string) {
	t.Helper()
	ctx := context.Background()
	expiry := banDBFarExpiry
	f.setBanWriteCID(banLocalBodyCID)
	f.loseNextResponse()
	_, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
	require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the response is lost")
	_, err = f.db.Exec(`UPDATE community_write_intents SET actor_did = $2 WHERE target_uri = $1 AND state = 'open'`,
		banSubjectURI, actorDID)
	require.NoError(t, err, "fixture: the stored intent's actor")

	tx, err := f.config.Store.BeginAction(ctx, moderation.CommunityActionLock{
		CommunityDID: rosterCommunity, AccountDIDs: []string{actorDID}, TargetURI: banSubjectURI,
		BanSubjectDIDs: []string{banSubject},
	})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	intent, err := tx.IntentByKey(ctx, actorDID, rosterCommunity, "ban-1")
	require.NoError(t, err)
	require.NotNil(t, intent, "fixture: the stored intent")
	require.Equal(t, actorDID, intent.ActorDID, "fixture: the stored intent's actor")
	_, err = tx.CompleteIntent(ctx, *intent, moderation.CommunityCommit{
		Rev: rosterHeadOneRev, RecordCID: banLocalBodyCID, GateRev: rosterHeadOneRev, CompletedAt: rosterClockStart,
	}, 24*time.Hour)
	require.NoError(t, err, "the store completes the intent")
	require.NoError(t, tx.Commit())
}

// I7: a ban of a gated account commits and writes no row: no users row,
// erased, an aggregator, on a trusted-bridge PDS, restricted by this
// instance, or banned by itself (a stored intent whose actor is the subject,
// completed through the store since the service refuses banning a role
// holder). The ungated account, banned through the service and through the
// store, is the positive control.
func TestCommunityBanNotificationDB_GatedRecipientGetsNoRow(t *testing.T) {
	t.Parallel()
	byService := func(t *testing.T, f *communityBanDBFixture) {
		expiry := banDBFarExpiry
		_, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
		require.NoError(t, err, "M bans the account")
	}
	for _, row := range []struct {
		name     string
		gate     func(t *testing.T, f *communityBanDBFixture)
		act      func(t *testing.T, f *communityBanDBFixture)
		notifies bool
	}{
		{name: "ungated account", gate: func(*testing.T, *communityBanDBFixture) {}, act: byService, notifies: true},
		{
			name: "ungated account completed through the store", gate: func(*testing.T, *communityBanDBFixture) {},
			act: func(t *testing.T, f *communityBanDBFixture) {
				f.completeLostBanThroughTheRepository(t, rosterModerator)
			}, notifies: true,
		},
		{name: "no users row", act: byService, gate: func(t *testing.T, f *communityBanDBFixture) {
			_, err := f.db.Exec(`DELETE FROM users WHERE did = $1`, banSubject)
			require.NoError(t, err)
		}},
		{name: "erased", act: byService, gate: func(t *testing.T, f *communityBanDBFixture) {
			_, err := f.db.Exec(`INSERT INTO deleted_accounts (did) VALUES ($1)`, banSubject)
			require.NoError(t, err)
		}},
		{name: "aggregator", act: byService, gate: func(t *testing.T, f *communityBanDBFixture) {
			_, err := f.db.Exec(`INSERT INTO aggregators (did, display_name, record_uri, record_cid) VALUES ($1, $2, $3, $4)`,
				banSubject, "Ban notification aggregator", "at://"+banSubject+"/social.coves.aggregator.service/self",
				"bafybannotificationaggregator")
			require.NoError(t, err)
		}},
		{name: "on a trusted-bridge PDS", act: byService, gate: func(t *testing.T, f *communityBanDBFixture) {
			setBanSubjectPDS(t, f, banNotificationBridgeHost)
		}},
		{name: "restricted by this instance", act: byService, gate: func(t *testing.T, f *communityBanDBFixture) {
			restrictBanSubject(t, f)
		}},
		{
			name: "self ban completed through the store", gate: func(*testing.T, *communityBanDBFixture) {},
			act: func(t *testing.T, f *communityBanDBFixture) {
				f.completeLostBanThroughTheRepository(t, banSubject)
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newBanNotificationFixture(t)
			row.gate(t, f)

			row.act(t, f)

			assert.NotNil(t, f.banRowIn(t, rosterCommunity, banSubject), "the ban is indexed")
			actions := f.banActions(t, banSubject)
			require.Len(t, actions, 1, "one remove action")
			want := []storedModerationNotification{}
			if row.notifies {
				want = append(want, rosterBanNotification("communityBanned", actions[0].ID,
					moderatorBanDetail("Spamming invite links", "2099-01-01T00:00:00Z")))
			}
			assert.Equal(t, want, f.banNotifications(t, banSubject))
		})
	}
}

// setBanSubjectPDS moves banSubject's indexed PDS to host.
func setBanSubjectPDS(t *testing.T, f *communityBanDBFixture, host string) {
	t.Helper()
	_, err := f.db.Exec(`UPDATE users SET pds_url = $2 WHERE did = $1`, banSubject, host)
	require.NoError(t, err)
}

// restrictBanSubject restricts banSubject by the gates' instance.
func restrictBanSubject(t *testing.T, f *communityBanDBFixture) {
	t.Helper()
	restrictAccountByInstance(t, f.db, banSubject)
}

// banFirehoseEvent is one commit of banSubject's ban record in rosteralpha's
// repo; a delete carries no CID or record.
func banFirehoseEvent(op, rev, cid string, record map[string]any) *jetstream.JetstreamEvent {
	return &jetstream.JetstreamEvent{
		Kind: "commit", Did: rosterCommunity, TimeUS: time.Now().UnixMicro(),
		Commit: &jetstream.CommitEvent{
			Rev: rev, Operation: op, Collection: communities.BanCollection, RKey: banSubjectKey, CID: cid, Record: record,
		},
	}
}

// I8 (B2): M's ban or unban commits with its response lost and the commit's
// firehose copy completes the open intent: one row naming M, and a
// redelivery of the copy writes no second. A banned account on a trusted
// bridge PDS or restricted by this instance gets no row from the ban the copy
// applies.
func TestCommunityBanNotificationDB_FirehoseCopyCompletesTheIntent(t *testing.T) {
	t.Parallel()
	expiry := banDBFarExpiry
	for _, row := range []struct {
		name     string
		unban    bool
		gate     func(t *testing.T, f *communityBanDBFixture)
		notifies bool
	}{
		{name: "ban", notifies: true},
		{name: "unban", unban: true, notifies: true},
		{name: "ban of an account on a trusted-bridge PDS", gate: func(t *testing.T, f *communityBanDBFixture) {
			setBanSubjectPDS(t, f, banNotificationBridgeHost)
		}},
		{name: "ban of an account restricted by this instance", gate: restrictBanSubject},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newBanNotificationFixture(t)
			if row.gate != nil {
				row.gate(t, f)
			}
			f.setBanWriteCID(banLocalBodyCID)
			deliver := func() {
				f.deliverBan(t, rosterCommunity, "create", rosterHeadOneRev, banLocalBodyCID,
					moderatorBanRecordBody(rosterModerator, banReason, &expiry, banLocalCreatedAt))
			}
			if row.unban {
				_, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
				require.NoError(t, err, "fixture: M bans the account")
				f.clock.Set(rosterClockStart.Add(time.Minute))
				f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
				f.loseNextResponse()
				_, err = f.unban(rosterModerator, banSubject, 1, "unban-1")
				require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the unban's response is lost")
				deliver = func() { f.deliverBan(t, rosterCommunity, "delete", rosterHeadTwoRev, "", nil) }
			} else {
				f.loseNextResponse()
				_, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
				require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the ban's response is lost")
			}
			require.Equal(t, 1, f.openBanIntents(t), "fixture: the intent is open")

			deliver()

			assert.Equal(t, 0, f.openBanIntents(t), "the copy completes the intent")
			actions := f.banActions(t, banSubject)
			want := []storedModerationNotification{}
			if row.unban {
				require.Len(t, actions, 2, "the ban's remove and the copy's restore")
				assert.False(t, f.banRowExists(t, banSubject), "the ban is lifted")
				want = append(want,
					rosterBanNotification("communityBanned", actions[0].ID,
						moderatorBanDetail("Spamming invite links", "2099-01-01T00:00:00Z")),
					rosterBanNotification("communityUnbanned", actions[1].ID, moderatorUnbanDetail))
			} else {
				require.Len(t, actions, 1, "the copy's remove")
				assert.Equal(t, "did:plc:troublemaker456", actions[0].ActorDID, "the action names the intent's actor")
				assert.NotNil(t, f.banRowIn(t, rosterCommunity, banSubject), "the ban is applied")
				if row.notifies {
					want = append(want, rosterBanNotification("communityBanned", actions[0].ID,
						moderatorBanDetail("Spamming invite links", "2099-01-01T00:00:00Z")))
				}
			}
			assert.Equal(t, want, f.banNotifications(t, banSubject))

			deliver()

			assert.Equal(t, want, f.banNotifications(t, banSubject), "the redelivery writes no second row")
		})
	}
}

// I8 (B2): a failed notification write fails the firehose copy's completion
// of M's open ban intent: the event errors, the record's rev gate does not
// advance, the intent stays open and nothing is indexed, so a redelivery once
// the write succeeds completes the intent with one row.
func TestCommunityBanNotificationDB_FailedNotificationFailsTheFirehoseCopy(t *testing.T) {
	t.Parallel()
	f := newBanNotificationFixture(t)
	expiry := banDBFarExpiry
	f.setBanWriteCID(banLocalBodyCID)
	f.loseNextResponse()
	_, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
	require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the ban's response is lost")
	gateBefore := f.banRecordGateRev(t)
	release := failModerationNotifications(t, f.db, banSubject)
	event := banFirehoseEvent("create", rosterHeadOneRev, banLocalBodyCID,
		moderatorBanRecordBody(rosterModerator, banReason, &expiry, banLocalCreatedAt))

	err = f.banFirehose().HandleEvent(context.Background(), event)

	require.Error(t, err, "the forced notification failure fails the event")
	assert.Equal(t, gateBefore, f.banRecordGateRev(t), "the rev gate does not advance")
	assert.Equal(t, 1, f.openBanIntents(t), "the intent stays open")
	assert.Nil(t, f.banRowIn(t, rosterCommunity, banSubject), "nothing is indexed")
	assert.Empty(t, f.banActions(t, banSubject), "no action is logged")

	release()
	require.NoError(t, f.banFirehose().HandleEvent(context.Background(), event), "the redelivery applies")

	assert.Equal(t, rosterHeadOneRev, f.banRecordGateRev(t), "the redelivery advances the rev gate")
	actions := f.banActions(t, banSubject)
	require.Len(t, actions, 1, "the redelivery's remove")
	assert.Equal(t, []storedModerationNotification{rosterBanNotification("communityBanned", actions[0].ID,
		moderatorBanDetail("Spamming invite links", "2099-01-01T00:00:00Z"))}, f.banNotifications(t, banSubject))
}

// I9 (B4): M's ban commits with its response lost and no retry or firehose
// copy arrives. Eight days later (freshness does not bound a local change)
// the expired-intent sweep completes it with one row naming M; a second
// sweep writes nothing. A failed notification write leaves the intent open
// and the ban unindexed.
func TestCommunityBanNotificationDB_SweepCompletesAMissedBan(t *testing.T) {
	t.Parallel()
	expiry := banDBFarExpiry
	for _, row := range []struct {
		name string
		fail bool
	}{
		{name: "sweep completes the ban"},
		{name: "failed notification leaves the intent open", fail: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newBanNotificationFixture(t)
			f.setBanWriteCID(banLocalBodyCID)
			f.loseNextResponse()
			_, err := f.ban(rosterModerator, banSubject, banReason, &expiry, 0, "ban-1")
			require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the ban's response is lost")
			f.clock.Set(rosterClockStart.Add(8 * 24 * time.Hour))
			if row.fail {
				failModerationNotifications(t, f.db, banSubject)
			}

			_, err = f.service.SweepExpiredIntents(context.Background())

			if row.fail {
				require.Error(t, err, "the forced notification failure fails the sweep's completion")
				assert.Equal(t, 1, f.openBanIntents(t), "the intent stays open")
				assert.Nil(t, f.banRowIn(t, rosterCommunity, banSubject), "nothing is indexed")
				assert.Empty(t, f.banActions(t, banSubject), "no action is logged")
				assert.Empty(t, f.banNotifications(t, banSubject), "no row is written")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 0, f.openBanIntents(t), "the sweep completes the intent")
			actions := f.banActions(t, banSubject)
			require.Len(t, actions, 1, "one remove naming M")
			want := []storedModerationNotification{rosterBanNotification("communityBanned", actions[0].ID,
				moderatorBanDetail("Spamming invite links", "2099-01-01T00:00:00Z"))}
			assert.Equal(t, want, f.banNotifications(t, banSubject))

			swept, err := f.service.SweepExpiredIntents(context.Background())

			require.NoError(t, err)
			assert.Equal(t, 0, swept, "nothing is left to sweep")
			assert.Equal(t, want, f.banNotifications(t, banSubject), "the second sweep writes nothing")
		})
	}
}
