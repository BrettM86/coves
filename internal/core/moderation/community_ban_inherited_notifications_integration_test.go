//go:build integration

package moderation_test

import (
	"context"
	"testing"
	"time"

	"Coves/internal/atproto/jetstream"
	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community ban notifications written by inherited ban changes (B3): commits
// of banSubject's ban record in rosteralpha's repo with no local intent,
// handed to the production ban consumer over the fixture's database and
// applied by the real CommunityBanRepository with gates. A create or update
// is judged by the record's createdAt, a delete by the event's time_us, each
// against the notification_activation row and DB now() less 168 hours. Times
// are relative to DB now() with margins of hours.

const (
	inheritedBanCreateRev   = "3kbaninhrev01"
	inheritedBanUpdateOne   = "3kbaninhrev02"
	inheritedBanUpdateTwo   = "3kbaninhrev03"
	inheritedBanUpdateThree = "3kbaninhrev04"
	inheritedBanDeleteRev   = "3kbaninhrev05"

	inheritedBanReasonEditCID = "bafyreiabaninheritedreasoneditaaaaaaaaaaaaaaaaaaaaaaaaa"
	inheritedBanExpirySetCID  = "bafyreiabaninheritedexpirysetaaaaaaaaaaaaaaaaaaaaaaaaaa"
	inheritedBanExpiryOffCID  = "bafyreiabaninheritedexpiryoffaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// deliverBanAt hands one commit of banSubject's ban record in rosteralpha's
// repo, emitted at eventTime (time_us), to the production ban consumer and
// returns its error.
func (f *communityBanDBFixture) deliverBanAt(op, rev, cid string, record map[string]any, eventTime time.Time) error {
	return f.banFirehose().HandleEvent(context.Background(), &jetstream.JetstreamEvent{
		Kind: "commit", Did: rosterCommunity, TimeUS: eventTime.UnixMicro(),
		Commit: &jetstream.CommitEvent{
			Rev: rev, Operation: op, Collection: communities.BanCollection, RKey: banSubjectKey, CID: cid, Record: record,
		},
	})
}

// inheritedBanNotifications is banNotifications with an empty
// moderation_detail read as nil: an inherited unban carries no moderator.
func (f *communityBanDBFixture) inheritedBanNotifications(t *testing.T) []storedModerationNotification {
	t.Helper()
	rows := f.banNotifications(t, banSubject)
	for i := range rows {
		if len(rows[i].Detail) == 0 {
			rows[i].Detail = nil
		}
	}
	return rows
}

// recordTime is t as a ban record's createdAt or expiresAt.
func recordTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// I10 (B3): a ban written outside Coves notifies the banned account only when
// its record's createdAt is after activation and under 168 hours old, its
// expiry has not passed and it is not a CID-only re-index of the indexed ban.
// The event's time_us is ignored for a create: the 6d23h-old record emitted 8
// days ago notifies, the 8-day-old record emitted now does not. The row
// carries no moderatorDid even though the record names a moderator.
func TestCommunityBanNotificationDB_InheritedBanCreates(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	for _, row := range []struct {
		name          string
		recordAge     time.Duration
		eventAge      time.Duration
		activationAge time.Duration
		expiresAgo    time.Duration
		standing      bool
		notifies      bool
	}{
		{name: "record 8 days old, event fresh", recordAge: 8 * day},
		{name: "record before activation", recordAge: 3 * day, activationAge: 2 * day},
		{name: "record 6d23h old, event 8 days old", recordAge: 6*day + 23*time.Hour, eventAge: 8 * day, notifies: true},
		{name: "expiry already passed", recordAge: 2 * time.Hour, expiresAgo: time.Hour},
		{name: "CID-only re-index of the indexed ban", recordAge: 2 * time.Hour, standing: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newBanNotificationFixture(t)
			now := f.databaseNow(t)
			activationAge := 30 * day
			if row.activationAge != 0 {
				activationAge = row.activationAge
			}
			f.setNotificationActivation(t, now.Add(-activationAge))
			expiry := banDBFarExpiry
			if row.expiresAgo != 0 {
				expiry = now.Add(-row.expiresAgo).Truncate(time.Second)
			}
			op, cid := "create", banExternalCID
			if row.standing {
				f.standBan(t, banReason, &expiry)
				op, cid = "update", banDBRewrittenCID
			}

			err := f.deliverBanAt(op, inheritedBanCreateRev, cid,
				moderatorBanRecordBody(rosterModerator, banReason, &expiry, recordTime(now.Add(-row.recordAge))),
				now.Add(-row.eventAge))

			require.NoError(t, err, "the consumer applies the ban")
			indexed := f.banRowIn(t, rosterCommunity, banSubject)
			require.NotNil(t, indexed, "the ban is indexed")
			assert.Equal(t, cid, indexed.RecordCID)
			actions := f.banActions(t, banSubject)
			require.Len(t, actions, 1, "one inherited remove")
			want := []storedModerationNotification{}
			if row.notifies {
				want = append(want, rosterBanNotification("communityBanned", actions[0].ID,
					map[string]any{"banReason": "Spamming invite links", "banExpiresAt": "2099-01-01T00:00:00Z"}))
			}
			assert.Equal(t, want, f.inheritedBanNotifications(t))
		})
	}
}

// I10 (B3): updates of a fresh ban written outside Coves (reason only, expiry
// set, expiry removed), each with a fresh record emitted 8 days ago, write one
// communityBanned each with the record's reason and expiry; earlier rows keep
// the snapshot they were written with.
func TestCommunityBanNotificationDB_InheritedBanUpdates(t *testing.T) {
	t.Parallel()
	f := newBanNotificationFixture(t)
	now := f.databaseNow(t)
	f.setNotificationActivation(t, now.Add(-30*24*time.Hour))
	farExpiry := banDBFarExpiry
	staleEvent := now.Add(-8 * 24 * time.Hour)
	freshRecord := recordTime(now.Add(-time.Hour))

	require.NoError(t, f.deliverBanAt("create", inheritedBanCreateRev, banExternalCID,
		moderatorBanRecordBody(rosterModerator, banExternalReason, nil, recordTime(now.Add(-2*time.Hour))), now),
		"a ban written outside Coves")
	require.NoError(t, f.deliverBanAt("update", inheritedBanUpdateOne, inheritedBanReasonEditCID,
		moderatorBanRecordBody(rosterModerator, banDBRewriteReason, nil, freshRecord), staleEvent),
		"its reason changes")
	require.NoError(t, f.deliverBanAt("update", inheritedBanUpdateTwo, inheritedBanExpirySetCID,
		moderatorBanRecordBody(rosterModerator, banDBRewriteReason, &farExpiry, freshRecord), staleEvent),
		"an expiry is set")
	require.NoError(t, f.deliverBanAt("update", inheritedBanUpdateThree, inheritedBanExpiryOffCID,
		moderatorBanRecordBody(rosterModerator, banDBRewriteReason, nil, freshRecord), staleEvent),
		"the expiry is removed")

	actions := f.banActions(t, banSubject)
	require.Len(t, actions, 4, "four inherited removes")
	assert.Equal(t, []storedModerationNotification{
		rosterBanNotification("communityBanned", actions[0].ID, map[string]any{"banReason": "Raiding threads"}),
		rosterBanNotification("communityBanned", actions[1].ID, map[string]any{"banReason": "Evading an earlier ban"}),
		rosterBanNotification("communityBanned", actions[2].ID,
			map[string]any{"banReason": "Evading an earlier ban", "banExpiresAt": "2099-01-01T00:00:00Z"}),
		rosterBanNotification("communityBanned", actions[3].ID, map[string]any{"banReason": "Evading an earlier ban"}),
	}, f.inheritedBanNotifications(t))
}

// I11 (B3, Q-02b, Q-02a): a delete of the ban record written outside Coves
// notifies the account only when the event's time_us is after activation and
// under 168 hours old and the lifted ban's expiry has not passed. The row
// carries no moderator.
func TestCommunityBanNotificationDB_InheritedBanDeletes(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	for _, row := range []struct {
		name          string
		eventAge      time.Duration
		activationAge time.Duration
		expiresAgo    time.Duration
		notifies      bool
	}{
		{name: "event 8 days old", eventAge: 8 * day},
		{name: "event before activation", eventAge: 3 * day, activationAge: 2 * day},
		{name: "fresh event", eventAge: time.Hour, notifies: true},
		{name: "fresh event lifting a ban whose expiry passed", eventAge: time.Hour, expiresAgo: time.Hour},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newBanNotificationFixture(t)
			now := f.databaseNow(t)
			activationAge := 30 * day
			if row.activationAge != 0 {
				activationAge = row.activationAge
			}
			f.setNotificationActivation(t, now.Add(-activationAge))
			expiry := banDBFarExpiry
			if row.expiresAgo != 0 {
				expiry = now.Add(-row.expiresAgo).Truncate(time.Second)
			}
			f.standBan(t, banReason, &expiry)

			err := f.deliverBanAt("delete", inheritedBanDeleteRev, "", nil, now.Add(-row.eventAge))

			require.NoError(t, err, "the consumer applies the delete")
			assert.False(t, f.banRowExists(t, banSubject), "the ban is lifted")
			actions := f.banActions(t, banSubject)
			require.Len(t, actions, 1, "one inherited restore")
			want := []storedModerationNotification{}
			if row.notifies {
				want = append(want, rosterBanNotification("communityUnbanned", actions[0].ID, nil))
			}
			assert.Equal(t, want, f.inheritedBanNotifications(t))
		})
	}
}

// I12 (B3): a failed notification write fails a fresh inherited ban and unban:
// the event errors and the ban index, action log and rev gate are unchanged.
// Once the write succeeds the redelivery applies with one row, and a further
// redelivery writes no second.
func TestCommunityBanNotificationDB_FailedNotificationFailsTheInheritedChange(t *testing.T) {
	t.Parallel()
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
			now := f.databaseNow(t)
			f.setNotificationActivation(t, now.Add(-30*24*time.Hour))
			expiry := banDBFarExpiry
			deliver := func() error {
				return f.deliverBanAt("create", inheritedBanCreateRev, banExternalCID,
					banRecordBody(banExternalReason, &expiry, recordTime(now.Add(-time.Hour))), now)
			}
			wantDetail := map[string]any{"banReason": "Raiding threads", "banExpiresAt": "2099-01-01T00:00:00Z"}
			wantReason := "communityBanned"
			if row.unban {
				f.standBan(t, banReason, &expiry)
				deliver = func() error { return f.deliverBanAt("delete", inheritedBanDeleteRev, "", nil, now) }
				wantDetail, wantReason = nil, "communityUnbanned"
			}
			banBefore := f.banRowIn(t, rosterCommunity, banSubject)
			gateBefore := f.banRecordGateRev(t)
			actionsBefore := f.banActions(t, banSubject)
			release := failModerationNotifications(t, f.db, banSubject)

			err := deliver()

			require.Error(t, err, "the forced notification failure fails the event")
			assert.Equal(t, banBefore, f.banRowIn(t, rosterCommunity, banSubject), "the ban index is unchanged")
			assert.Equal(t, gateBefore, f.banRecordGateRev(t), "the rev gate does not advance")
			assert.Equal(t, actionsBefore, f.banActions(t, banSubject), "no action is logged")
			assert.Empty(t, f.inheritedBanNotifications(t), "no row is written")

			release()
			require.NoError(t, deliver(), "the redelivery applies")

			actions := f.banActions(t, banSubject)
			require.Len(t, actions, 1, "the redelivery's action")
			want := []storedModerationNotification{rosterBanNotification(wantReason, actions[0].ID, wantDetail)}
			assert.Equal(t, want, f.inheritedBanNotifications(t))

			require.NoError(t, deliver(), "a further redelivery")

			assert.Equal(t, want, f.inheritedBanNotifications(t), "the further redelivery writes no second row")
		})
	}
}
