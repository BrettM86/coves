//go:build integration

package moderation_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"Coves/internal/core/notifications"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Shared helpers for moderation outcome notification tests against real
// Postgres: reading a recipient's rows, forcing their write to fail, and
// restricting an account by the gates' instance.

// storedModerationNotification is one moderation outcome notification row.
// Detail is moderation_detail decoded, nil when NULL or absent.
type storedModerationNotification struct {
	Reason, EventID, SubjectURI                  string
	SubjectCID, RootPostURI, ActorDID, RecordURI sql.NullString
	AppealOutcome                                sql.NullString
	Detail                                       map[string]any
}

// moderationNotificationsFor is recipientDID's rows with one of reasons,
// oldest first. moderation_detail is read through to_jsonb so its absence
// reads as nil rather than failing the query.
func moderationNotificationsFor(t *testing.T, db *sql.DB, recipientDID string, reasons ...string) []storedModerationNotification {
	t.Helper()
	rows, err := db.Query(`
		SELECT reason, COALESCE(event_id, ''), COALESCE(subject_uri, ''), subject_cid, root_post_uri, actor_did, record_uri,
		       appeal_outcome, COALESCE(NULLIF((to_jsonb(n) -> 'moderation_detail')::text, 'null'), '')
		FROM notifications n
		WHERE recipient_did = $1 AND reason = ANY($2)
		ORDER BY id
	`, recipientDID, pq.Array(reasons))
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := []storedModerationNotification{}
	for rows.Next() {
		var row storedModerationNotification
		var detail string
		require.NoError(t, rows.Scan(&row.Reason, &row.EventID, &row.SubjectURI, &row.SubjectCID, &row.RootPostURI,
			&row.ActorDID, &row.RecordURI, &row.AppealOutcome, &detail))
		if detail != "" {
			require.NoError(t, json.Unmarshal([]byte(detail), &row.Detail))
		}
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

// failModerationNotifications installs a trigger raising on every
// notifications insert for recipientDID; release drops it, as the test's end
// does.
func failModerationNotifications(t *testing.T, db *sql.DB, recipientDID string) (release func()) {
	t.Helper()
	return failModerationNotificationWrites(t, db, recipientDID, "INSERT")
}

// failModerationNotificationWrites installs a trigger raising on every
// notifications event (INSERT, UPDATE or DELETE, or several joined by OR)
// touching a row of recipientDID; release drops it, as the test's end does.
func failModerationNotificationWrites(t *testing.T, db *sql.DB, recipientDID, events string) (release func()) {
	t.Helper()
	_, err := db.Exec(`
		CREATE FUNCTION moderation_notification_forced_failure() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF TG_OP = 'DELETE' THEN
				IF OLD.recipient_did = TG_ARGV[0] THEN RAISE EXCEPTION 'moderation notification forced failure'; END IF;
				RETURN OLD;
			END IF;
			IF NEW.recipient_did = TG_ARGV[0] THEN RAISE EXCEPTION 'moderation notification forced failure'; END IF;
			RETURN NEW;
		END $$`)
	require.NoError(t, err)
	_, err = db.Exec(fmt.Sprintf(`
		CREATE TRIGGER moderation_notification_forced_failure BEFORE %s ON notifications FOR EACH ROW
		EXECUTE FUNCTION moderation_notification_forced_failure('%s')`, events, recipientDID))
	require.NoError(t, err)
	release = func() {
		_, err := db.Exec(`DROP TRIGGER IF EXISTS moderation_notification_forced_failure ON notifications`)
		assert.NoError(t, err)
		_, err = db.Exec(`DROP FUNCTION IF EXISTS moderation_notification_forced_failure()`)
		assert.NoError(t, err)
	}
	t.Cleanup(release)
	return release
}

// restrictAccountByInstance records an active permanent account ban on
// accountDID by the gates' instance fixtures.InstanceDID(), in the shape
// BanAccount writes. The roster authorizer and post reads use
// rosterInstanceDID, so nothing but the notification gates sees it.
func restrictAccountByInstance(t *testing.T, db *sql.DB, accountDID string) {
	t.Helper()
	subject := "at://" + accountDID
	actionID := "instance-restriction-" + accountDID
	_, err := db.Exec(`INSERT INTO moderation_actions
		(id, actor_did, authority_did, scope_kind, subject_uri, subject_collection, subject_kind, action, reason, origin, created_at)
		VALUES ($1, 'did:plc:restrictionadmin', $2, 'instance', $3, NULL, 'account', 'remove',
		        'social.coves.moderation.defs#reasonSpam', 'local', NOW())`,
		actionID, fixtures.InstanceDID(), subject)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO moderation_decisions
		(authority_did, scope_kind, scope_community_did, subject_uri, kind, value, active_action_id, active)
		VALUES ($1, 'instance', NULL, $2, 'removal', NULL, $3, TRUE)`,
		fixtures.InstanceDID(), subject, actionID)
	require.NoError(t, err)
}

// databaseNow is the fixture database's now().
func (f *communityActionDBFixture) databaseNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, f.db.QueryRow(`SELECT now()`).Scan(&now))
	return now.UTC()
}

// setNotificationActivation sets the notification_activation row.
func (f *communityActionDBFixture) setNotificationActivation(t *testing.T, activatedAt time.Time) {
	t.Helper()
	result, err := f.db.Exec(`UPDATE notification_activation SET activated_at = $1`, activatedAt)
	require.NoError(t, err)
	updated, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, updated, "fixture: the activation row exists")
}

// listedNotifications is recipientDID's notifications of reason as the list
// service (listNotifications) serves them over db, newest first.
func listedNotifications(t *testing.T, db *sql.DB, recipientDID string, reason notifications.Reason) []notifications.NotificationView {
	t.Helper()
	readRepo, ok := postgres.NewNotificationRepository(db).(notifications.ReadRepository)
	require.True(t, ok, "the notification repository serves reads")
	list := notifications.NewListService(readRepo, postgres.NewUserRepository(db), postgres.NewPostRepository(db),
		postgres.NewCommentRepository(db))
	output, err := list.ListNotifications(context.Background(), recipientDID, "", 50)
	require.NoError(t, err)
	out := []notifications.NotificationView{}
	for _, view := range output.Notifications {
		if view.Reason == reason {
			out = append(out, view)
		}
	}
	return out
}
