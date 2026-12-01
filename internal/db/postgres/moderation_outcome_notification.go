package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
)

// writeModerationNotificationTx writes a contentLabeled or appealResolved
// notification (docs/NOTIFICATIONS.md, "Moderation outcomes") in the
// moderation transaction tx, so a failed write fails the label or appeal
// resolution. A gated recipient gets no row and no error: an account erasure
// in progress or done, no users row, an aggregator, a trusted-bridge PDS
// (bridgeHosts; nil trusts none), or an account restriction under the
// instance authorityDID (accountRestrictedSQL; empty restricts none). The
// row keeps the subject CID the label or appeal was at, and its sort_at is
// the insert's clock_timestamp() (docs/NOTIFICATIONS.md, "Activity time"). The
// event ID deduplicates: a replayed event writes nothing.
//
// The callers already hold content and report row locks, and account erasure
// takes its exclusive erasure lock before content locks, so waiting on the
// shared erasure lock here could deadlock. The shared lock is only tried: not
// acquired means an erasure is in progress, and the recipient is gated.
func writeModerationNotificationTx(ctx context.Context, tx *sql.Tx, authorityDID string, bridgeHosts notifications.BridgeHostChecker, notification moderation.ModerationNotification) error {
	var isolation string
	if err := tx.QueryRowContext(ctx, `SELECT current_setting('transaction_isolation')`).Scan(&isolation); err != nil {
		return fmt.Errorf("check moderation notification erasure gate isolation: %w", err)
	}
	if isolation != "read committed" {
		return fmt.Errorf("%w, got %s", ErrErasureGateRequiresReadCommitted, isolation)
	}
	var locked bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock_shared("+ErasureLockKeySQL+")",
		notification.RecipientDID).Scan(&locked); err != nil {
		return fmt.Errorf("lock moderation notification recipient against erasure: %w", err)
	}
	if !locked {
		return nil
	}
	unrestricted, err := unsuspendedAccountsTx(ctx, tx, []string{notification.RecipientDID}, authorityDID)
	if err != nil {
		return err
	}
	if len(unrestricted) == 0 {
		return nil
	}
	lookups := notificationLookups{tx: tx, indexTime: new(time.Time), authorityDID: authorityDID}
	allowed, err := notifications.ModerationOutcomeRecipientAllowed(ctx, lookups, bridgeHosts, notification.RecipientDID)
	if err != nil {
		return fmt.Errorf("check moderation notification recipient: %w", err)
	}
	if !allowed {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO notifications (recipient_did, reason, subject_uri, subject_cid, root_post_uri, event_id, appeal_outcome, sort_at)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, NULLIF($7, ''), clock_timestamp())
		ON CONFLICT (reason, event_id) WHERE event_id IS NOT NULL DO NOTHING`,
		notification.RecipientDID, notification.Reason, notification.SubjectURI, notification.SubjectCID,
		notification.RootPostURI, notification.EventID, notification.AppealOutcome); err != nil {
		return fmt.Errorf("write %s notification: %w", notification.Reason, err)
	}
	return nil
}
