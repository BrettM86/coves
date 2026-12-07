package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
)

// errModerationOutcomeGatesUnset is returned by the moderation outcome
// writers given zero gates: a transaction built without the gates of
// notifications.NewModerationOutcomeGates would otherwise gate no recipient.
var errModerationOutcomeGatesUnset = errors.New("moderation outcome notification gates are unset")

// moderationOutcomeGatesSet reports whether gates came from
// notifications.NewModerationOutcomeGates rather than the zero value.
func moderationOutcomeGatesSet(gates notifications.ModerationOutcomeGates) bool {
	return gates.AuthorityDID() != ""
}

// notifyModerationOutcomeTx writes the notification change produces under
// notifications.ModerationOutcomeFor, if any, through
// writeModerationNotificationTx. It is the one writer of moderation outcome
// notifications. A community ban change or an inherited change gets its
// IndexTime from the transaction's now() and, when inherited, its
// ActivatedAt from notification_activation; callers leave both unset.
func notifyModerationOutcomeTx(ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, change notifications.ModerationChange) error {
	if !moderationOutcomeGatesSet(gates) {
		return errModerationOutcomeGatesUnset
	}
	if change.Inherited || (change.Scope == moderation.ScopeCommunity && change.SubjectKind == "account") {
		lookups := notificationLookups{tx: tx, indexTime: new(time.Time)}
		if change.Inherited {
			activatedAt, err := lookups.ActivatedAt(ctx)
			if err != nil {
				return fmt.Errorf("look up notification activation time: %w", err)
			}
			change.ActivatedAt = activatedAt
		}
		indexTime, err := lookups.IndexTime(ctx)
		if err != nil {
			return fmt.Errorf("look up notification index time: %w", err)
		}
		change.IndexTime = indexTime
	}
	outcome, notifies := notifications.ModerationOutcomeFor(change)
	if !notifies {
		return nil
	}
	return writeModerationNotificationTx(ctx, tx, gates, moderation.ModerationNotification{
		Reason:       string(outcome.Reason),
		EventID:      outcome.EventID,
		RecipientDID: outcome.RecipientDID,
		SubjectURI:   outcome.SubjectURI,
		SubjectCID:   outcome.SubjectCID,
		RootPostURI:  outcome.RootPostURI,
		Detail:       outcome.Detail,
	})
}

// writeModerationNotificationTx writes a moderation outcome notification (docs/NOTIFICATIONS.md, "Moderation outcomes") in the
// moderation transaction tx, so a failed write fails the label, appeal
// resolution or ban. An empty subject CID or root is stored as NULL, and the
// detail (moderator, ban reason and expiry) as moderation_detail; the row
// never has an actor. A gated recipient gets no row and no error: an account erasure
// in progress or done, no users row, an aggregator, a trusted-bridge PDS
// (gates.BridgeHosts()), or an account restriction under the instance
// gates.AuthorityDID() (accountRestrictedSQL). The
// row keeps the subject CID the label or appeal was at, and its sort_at is
// the insert's clock_timestamp() (docs/NOTIFICATIONS.md, "Activity time"). The
// event ID deduplicates: a replayed event writes nothing.
//
// The callers already hold content and report row locks, and account erasure
// takes its exclusive erasure lock before content locks, so waiting on the
// shared erasure lock here could deadlock. The shared lock is only tried: not
// acquired means an erasure is in progress, and the recipient is gated.
//
// The detail's moderator gets the same tried shared lock: an erasure in
// progress or done (deleted_accounts) leaves the row without its moderator
// DID, since the erasure's scrub of other recipients' rows ran, or runs,
// before this row commits. A completion can outlive its actor's erasure: the
// firehose copy or the expired-intent sweep completing a ban intent opened by
// a moderator erased since.
func writeModerationNotificationTx(ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, notification moderation.ModerationNotification) error {
	if !moderationOutcomeGatesSet(gates) {
		return errModerationOutcomeGatesUnset
	}
	authorityDID := gates.AuthorityDID()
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
	allowed, err := notifications.ModerationOutcomeRecipientAllowed(ctx, lookups, gates.BridgeHosts(), notification.RecipientDID)
	if err != nil {
		return fmt.Errorf("check moderation notification recipient: %w", err)
	}
	if !allowed {
		return nil
	}
	if notification.Detail.ModeratorDID != "" {
		named, err := moderatorNameableTx(ctx, tx, notification.Detail.ModeratorDID)
		if err != nil {
			return err
		}
		if !named {
			notification.Detail.ModeratorDID = ""
		}
	}
	var detail sql.NullString
	if notification.Detail != (notifications.ModerationDetail{}) {
		encoded, err := json.Marshal(notification.Detail)
		if err != nil {
			return fmt.Errorf("encode %s notification detail: %w", notification.Reason, err)
		}
		detail = sql.NullString{String: string(encoded), Valid: true}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO notifications (recipient_did, reason, subject_uri, subject_cid, root_post_uri, event_id,
		                           appeal_outcome, moderation_detail, sort_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, NULLIF($7, ''), $8::jsonb, clock_timestamp())
		ON CONFLICT (reason, event_id) WHERE event_id IS NOT NULL DO NOTHING`,
		notification.RecipientDID, notification.Reason, notification.SubjectURI, notification.SubjectCID,
		notification.RootPostURI, notification.EventID, notification.AppealOutcome, detail); err != nil {
		return fmt.Errorf("write %s notification: %w", notification.Reason, err)
	}
	return nil
}

// moderatorNameableTx reports whether a moderation notification written in
// tx may name moderatorDID: the shared erasure lock on it is acquired without
// waiting (writeModerationNotificationTx says why it is only tried) and the
// account is not erased. Held to the transaction's end, the lock keeps an
// erasure from starting before the row commits and missing it in its scrub.
func moderatorNameableTx(ctx context.Context, tx *sql.Tx, moderatorDID string) (bool, error) {
	var locked bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock_shared("+ErasureLockKeySQL+")",
		moderatorDID).Scan(&locked); err != nil {
		return false, fmt.Errorf("lock moderation notification moderator against erasure: %w", err)
	}
	if !locked {
		return false, nil
	}
	var erased bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM deleted_accounts WHERE did = $1)`,
		moderatorDID).Scan(&erased); err != nil {
		return false, fmt.Errorf("check moderation notification moderator erasure: %w", err)
	}
	return !erased, nil
}
