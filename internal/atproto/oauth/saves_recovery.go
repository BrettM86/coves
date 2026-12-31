package oauth

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/lib/pq"

	"Coves/internal/atproto/spaces"
	"Coves/internal/core/saves"
	"Coves/internal/db/postgres/savesindex"
)

type SavesHealth struct {
	PendingReplayGap, ImportBacklog, FailedGrants, Rejected int64
}

// SavesHealth samples retained counters, not lifetime totals. The largest
// unstaged replay interval is in cursor units, not delivery latency.
func (s *PostgresSavesAuthorizationStore) SavesHealth(ctx context.Context) (SavesHealth, error) {
	var sample SavesHealth
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(max(target-staged),0), count(*),
		(SELECT count(*) FROM saves_authorizations WHERE phase='active' AND failed_checks>0),
		(SELECT COALESCE(sum(total),0) FROM saves_stream_issues)
		FROM saves_stream_recovery WHERE pending`).Scan(&sample.PendingReplayGap, &sample.ImportBacklog, &sample.FailedGrants, &sample.Rejected)
	if err != nil {
		return SavesHealth{}, fmt.Errorf("sample private saves health: %w", err)
	}
	return sample, nil
}

type SavesRecovery struct {
	FreshImport bool
	Work        SavesGrantWork
	Archive     string
	Through     uint64
	attempts    int
	prior       int64
	Shadow      savesindex.Shadow
	Inventory   saves.InventoryProgress
}

// Queue cold imports and revalidate retained views on startup and periodically.
// Do not reset the retry clock or lift any lifecycle fence.
func (h *OAuthHandler) ScheduleSavesRecovery(ctx context.Context) error {
	s := h.streamStore()
	if s == nil {
		return ErrSavesNotAuthorized
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO saves_stream_recovery AS r(owner_did,origin,incarnation,generation,archive_id,target)
 SELECT owner_did,origin,incarnation,generation,archive_id,cursor FROM saves_catalogue
 JOIN saves_enrollment_fences USING(owner_did,origin,incarnation,generation) JOIN (SELECT * FROM saves_stream_checkpoints WHERE origin=$1 FOR SHARE) checkpoint USING(origin)
 WHERE origin=$1
 ON CONFLICT ON CONSTRAINT saves_stream_recovery_pkey DO UPDATE SET pending=true,retry_at=now(),hidden=r.verified<$2
 WHERE NOT r.pending AND (r.verified<$2 OR r.retry_at<=now())`, h.instanceOrigin(), h.saves.started.Load())
	return err
}

func (h *OAuthHandler) PendingSavesRecovery(ctx context.Context) ([]SavesRecovery, error) {
	s := h.streamStore()
	if s == nil {
		return nil, ErrSavesNotAuthorized
	}
	rows, err := s.db.QueryContext(ctx, `SELECT owner_did,origin,incarnation,generation,archive_id,target,attempts,verified
 FROM saves_stream_recovery JOIN saves_enrollment_fences USING(owner_did,origin,incarnation,generation)
 JOIN saves_stream_checkpoints USING(origin,archive_id) WHERE origin=$1 AND pending AND NOT inactive AND retry_at<=now() ORDER BY retry_at`, h.instanceOrigin())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var jobs []SavesRecovery
	for rows.Next() {
		var j SavesRecovery
		w := &j.Work
		if err := rows.Scan(&w.OwnerDID, &w.Origin, &w.Incarnation, &w.Generation, &j.Archive, &j.Through, &j.attempts, &j.prior); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	due := jobs[:0]
	failures := 0
	for _, j := range jobs {
		w, err := h.savesStreamWork(ctx, saves.SpaceURI(j.Work.OwnerDID), &j.FreshImport)
		if errors.Is(err, spaces.ErrUnavailable) && ctx.Err() == nil {
			failures++
			if h.RetrySavesRecovery(ctx, j, err) != nil {
				slog.Error("cannot schedule private lookup retry")
			}
		}
		if err != nil || w.Generation != j.Work.Generation || w.Incarnation != j.Work.Incarnation {
			continue
		}
		j.Work = w
		due = append(due, j)
	}
	if failures > 0 {
		slog.Warn("private recovery lookup failures", "count", failures)
	}
	return due, ctx.Err()
}

const (
	recoveryScope    = `owner_did=$1 AND origin=$2 AND incarnation=$3 AND generation=$4`
	recoveryRevision = recoveryScope + ` AND archive_id=$5 AND attempts=$7 AND verified=$8 AND pending AND NOT inactive`
	recoveryMatch    = recoveryRevision + ` AND target=$6`
)

func (j SavesRecovery) args() []any {
	return []any{j.Work.OwnerDID.String(), j.Work.Origin, j.Work.Incarnation, j.Work.Generation, j.Archive, j.Through, j.attempts, j.prior}
}

func (j SavesRecovery) inventoryContext() string {
	return fmt.Sprintf("saves-inventory:%q:%q:%q:%d:%q:%d:%q:%t", j.Work.OwnerDID, j.Work.Origin, j.Work.Incarnation, j.Work.Generation, j.Archive, j.Through, j.Work.GrantSessionID, j.FreshImport)
}

func (h *OAuthHandler) RetrySavesRecovery(ctx context.Context, j SavesRecovery, cause error) error {
	s := h.streamStore()
	if s == nil || j.Work.Origin != h.instanceOrigin() {
		return ErrSavesNotAuthorized
	}
	if errors.Is(cause, ErrSavesPilotOff) {
		return nil
	}
	if errors.Is(cause, saves.ErrWaiting) {
		var sealed []byte
		var err error
		if j.Inventory.Matched != nil {
			sealed, err = s.seal(j.Inventory, j.inventoryContext())
			if err != nil {
				return err
			}
		}
		// A live event can advance the target but cannot resolve observed
		// source lag. Only resume a paginated scan at its exact target.
		if !j.FreshImport && sealed == nil {
			_, err = s.db.ExecContext(ctx, `UPDATE saves_stream_recovery SET fresh_until=now(),
 sealed_inventory=NULL,retry_at=now()+interval '5 seconds' WHERE `+recoveryRevision+` AND target>=$6`, j.args()...)
		} else {
			_, err = s.db.ExecContext(ctx, `UPDATE saves_stream_recovery SET sealed_inventory=$9,retry_at=now()+interval '5 seconds' WHERE `+recoveryMatch, append(j.args(), sealed)...)
		}
		return err
	}
	if errors.Is(cause, saves.ErrInactive) {
		// A live write can advance target but cannot establish activity. Only
		// newer verification or a different enrollment/archive supersedes it.
		var hidden bool
		return s.db.QueryRowContext(ctx, `UPDATE saves_stream_recovery SET sealed_inventory=NULL,hidden=true,attempts=attempts+1,retry_at=now()+make_interval(secs=>$7)
 WHERE `+recoveryScope+` AND archive_id=$5 AND verified=$6 AND pending AND EXISTS(SELECT FROM saves_enrollment_fences WHERE `+recoveryScope+`) RETURNING hidden`, append(j.args()[:5], j.prior, saves.Backoff(j.attempts+1).Seconds())...).Scan(&hidden)
	}
	match := recoveryMatch
	if j.FreshImport && (errors.Is(cause, saves.ErrScopeRetry) || errors.Is(cause, context.DeadlineExceeded)) {
		// A write during a failed provider scan advances the cursor but
		// doesn't restore provider availability or reset the retry clock.
		match = recoveryRevision + ` AND target>=$6`
	}
	_, err := s.db.ExecContext(ctx, `UPDATE saves_stream_recovery SET sealed_inventory=NULL,attempts=attempts+1,retry_at=now()+make_interval(secs=>$9) WHERE `+match, append(j.args(), saves.Backoff(j.attempts+1).Seconds())...)
	return err
}

// LoadSavesRecovery reads only the current job's compact prefix, not every
// owner's library when enumerating work.
func (h *OAuthHandler) LoadSavesRecovery(ctx context.Context, j *SavesRecovery) error {
	s := h.streamStore()
	if s == nil || j.Work.Origin != h.instanceOrigin() {
		return ErrSavesNotAuthorized
	}
	var data, sealed []byte
	var staged uint64
	// A sealed checkpoint schedules retry five seconds after it was saved.
	// Bound idle time by the fresh snapshot lifetime, not the age of the
	// first page of a large import that is still making progress.
	if err := s.db.QueryRowContext(ctx, `SELECT staged,shadow,
 CASE WHEN NOT $9 OR retry_at-interval '5 seconds' > now()-interval '150 seconds' THEN sealed_inventory END
 FROM saves_stream_recovery WHERE `+recoveryMatch, append(j.args(), j.FreshImport)...).Scan(&staged, &data, &sealed); err != nil {
		return err
	}
	j.Inventory = saves.InventoryProgress{}
	if sealed != nil && s.open(sealed, j.inventoryContext(), &j.Inventory) != nil {
		// A new grant cannot resume its predecessor's scan. Start both passes
		// over; no evidence from an unauthenticated prefix is usable.
		j.Inventory = saves.InventoryProgress{}
	}
	if data != nil {
		if err := json.Unmarshal(data, &j.Shadow); err != nil {
			return err
		}
	}
	if j.Shadow.Through != staged || staged > j.Through {
		return spaces.ErrUnavailable
	}
	return nil
}

// StageSavesRecovery saves a fully drained page without making it visible.
func (h *OAuthHandler) StageSavesRecovery(ctx context.Context, j *SavesRecovery, through uint64, frames []saves.Frame) error {
	s := h.streamStore()
	prior := j.Shadow.Through
	if s == nil || j.FreshImport || j.Work.Origin != h.instanceOrigin() || through <= prior || through > j.Through {
		return ErrSavesNotAuthorized
	}
	if err := j.fold(ctx, s.db, through, frames); err != nil {
		return err
	}
	data, err := j.Shadow.Encode()
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = h.lockStreamGrant(ctx, tx, j.Work); err != nil {
		return err
	}
	var ok bool
	if err = tx.QueryRowContext(ctx, `UPDATE saves_stream_recovery SET staged=$9,shadow=$10 WHERE `+recoveryMatch+` AND staged=$11 RETURNING true`, append(j.args(), through, data, prior)...).Scan(&ok); err != nil {
		return err
	}
	if h.saves.mode() == savesOff {
		return ErrSavesPilotOff
	}
	return tx.Commit()
}

// CompleteSavesRecovery publishes only a verified private replay. Recheck the
// exact scope under the same locks as the live consumer, not across network I/O.
func (h *OAuthHandler) CompleteSavesRecovery(ctx context.Context, j SavesRecovery, next uint64, frames []saves.Frame) error {
	s := h.streamStore()
	w := j.Work
	if s == nil || j.FreshImport || w.Origin != h.instanceOrigin() || next == 0 || next <= j.Through {
		return ErrSavesNotAuthorized
	}
	if err := j.fold(ctx, s.db, j.Through, frames); err != nil {
		return err
	}
	if j.Shadow.Inactive {
		return saves.ErrInactive
	}
	// A reset may re-emit the same malformed record on a later replay page.
	// Only verified absence ends that identity's lifetime.
	for key := range j.Shadow.Malformed {
		if _, present := j.Shadow.Private[key]; !present {
			delete(j.Shadow.Malformed, key)
		}
	}
	data, err := j.Shadow.Encode()
	if err != nil {
		return err
	}
	// Publish consumes the pending sequences in the same transaction that
	// replaces the staged shadow. A rollback keeps the staged work intact.
	j.Shadow.Issues, j.Shadow.Candidates, j.Shadow.Retired = nil, nil, nil
	published, err := j.Shadow.Encode()
	if err != nil {
		return err
	}
	return h.publishSaves(ctx, j, next-1, data, published)
}

// CompleteSavesImport never accepts an archive prefix, including one staged by
// another attempt. Only the current provider snapshot supplies record values.
func (h *OAuthHandler) CompleteSavesImport(ctx context.Context, j SavesRecovery, frames []saves.Frame) error {
	if !j.FreshImport || h.streamStore() == nil || j.Work.Origin != h.instanceOrigin() {
		return ErrSavesNotAuthorized
	}
	data, err := savesindex.ImportSnapshot(j.Work, frames)
	if err != nil {
		return err
	}
	return h.publishSaves(ctx, j, j.Through, data, nil)
}

func (h *OAuthHandler) publishSaves(ctx context.Context, j SavesRecovery, boundary uint64, data, published []byte) error {
	s, w := h.streamStore(), j.Work
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = h.lockStreamGrant(ctx, tx, w); err != nil {
		return err
	}
	var cursor uint64
	// The recovery row below serializes this scope with live writes and
	// offline replacement. No origin lock is needed for a monotonic cursor.
	if err = tx.QueryRowContext(ctx, `SELECT cursor FROM saves_stream_checkpoints JOIN saves_archive_admissions a USING(origin,archive_id)
 WHERE origin=$1 AND archive_id=$2 AND backfill_verified FOR SHARE OF a`, w.Origin, j.Archive).Scan(&cursor); err != nil {
		return ErrSavesNotAuthorized
	}
	// Both writer gauges are exclusive. A lease gap is not a committed event.
	if cursor < boundary {
		return saves.ErrWaiting
	}
	if fenced, err := savesindex.Fenced(ctx, tx, w); err != nil || fenced != j.FreshImport {
		return ErrSavesNotAuthorized
	}
	var updated bool
	// Allow a minute for the next sweep and a worker budget after refresh is
	// due. A gap, failure or reset still invalidates readiness immediately.
	if err = tx.QueryRowContext(ctx, `UPDATE saves_stream_recovery SET sealed_inventory=NULL,shadow=$9,staged=CASE WHEN $10 THEN 0 ELSE target END,gap=false,pending=false,hidden=false,verified=nextval('saves_verification_order'),attempts=0,
 fresh_until=now()+CASE WHEN $10 THEN interval '150 seconds' ELSE interval '5 minutes' END,
 retry_at=now()+CASE WHEN $10 THEN interval '1 minute' ELSE interval '210 seconds' END WHERE `+recoveryMatch+` RETURNING true`, append(j.args(), published, j.FreshImport)...).Scan(&updated); err != nil {
		return err
	}
	publish := savesindex.Publish
	if j.FreshImport {
		// Missing keys are confirmed deletions, not a reset. Burn their
		// identities so a later provider scan cannot resurrect them.
		if _, err = tx.ExecContext(ctx, `UPDATE saves_record_keys SET cid=NULL,retired=true,import_rejected_cid=NULL WHERE `+recoveryScope+` AND (NOT retired OR import_rejected_cid IS NOT NULL) AND NOT ($5::jsonb ? rkey)`, append(j.args()[:4], string(data))...); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM saves_stream_issues WHERE `+recoveryScope, j.args()[:4]...); err != nil {
			return err
		}
		publish = savesindex.PublishImport
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM saves_records WHERE `+recoveryScope, j.args()[:4]...); err != nil {
		return err
	}
	if err = publish(ctx, tx, w, data); err != nil {
		return err
	}
	if j.FreshImport {
		// Import replaces the issue counts with the current snapshot only.
		_, err = tx.ExecContext(ctx, `UPDATE saves_stream_recovery SET verified_issues=(
 SELECT CASE WHEN bool_or(code='conflict') THEN 'conflict' WHEN count(*)>0 THEN 'malformed' ELSE 'clear' END
 FROM saves_stream_issues WHERE `+recoveryScope+`) WHERE `+recoveryScope, j.args()[:4]...)
	} else {
		// Replay counts are historical. Each non-malformed current key must
		// supply exactly one row after checking the immutable identity ledger.
		// Compaction can drop a prior accepted frame but not its ledger entry.
		malformed := slices.Collect(maps.Keys(j.Shadow.Malformed))
		_, err = tx.ExecContext(ctx, `UPDATE saves_stream_recovery SET verified_issues=CASE
 WHEN (SELECT count(*) FROM saves_records WHERE `+recoveryScope+`)<>$5 THEN 'conflict'
 WHEN EXISTS (SELECT FROM saves_record_keys WHERE `+recoveryScope+` AND rkey=ANY($6::text[]) AND accepted_seq IS NOT NULL) THEN 'conflict'
 WHEN cardinality($6)>0 THEN 'malformed' ELSE 'clear' END WHERE `+recoveryScope, append(j.args()[:4], len(j.Shadow.Private)-len(malformed), pq.Array(malformed))...)
	}
	if err != nil {
		return err
	}
	if h.saves.mode() == savesOff {
		return ErrSavesPilotOff
	}
	return tx.Commit()
}

func (j *SavesRecovery) fold(ctx context.Context, db *sql.DB, through uint64, frames []saves.Frame) error {
	// Inherited identities precede this archive. Merge this archive's live
	// acceptances at their actual sequence, even if compaction omitted the
	// corresponding frame after an earlier candidate was staged.
	var keys []string
	for _, f := range frames {
		if _, seen := j.Shadow.Keys[f.Key]; !seen && f.Key != "" {
			if _, err := syntax.ParseTID(f.Key); err == nil {
				keys = append(keys, f.Key)
			}
		}
	}
	identities := make(map[string]savesindex.Identity)
	if len(keys) != 0 || len(j.Shadow.Keys) != 0 {
		rows, err := db.QueryContext(ctx, `SELECT rkey,coalesce(inherited_cid,cid),coalesce(accepted_seq,0) FROM saves_record_keys WHERE `+recoveryScope+`
 AND coalesce(inherited_cid,cid) IS NOT NULL
 AND ((rkey=ANY($5) AND coalesce(accepted_seq,0)<=$6)
 OR accepted_seq>$6 AND accepted_seq<=$7)`, append(j.args()[:4], pq.Array(keys), j.Shadow.Through, through)...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var key string
			var id savesindex.Identity
			if err := rows.Scan(&key, &id.CID, &id.Seq); err != nil {
				return err
			}
			identities[key] = id
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return j.Shadow.Fold(ctx, j.Work, j.Archive, through, frames, identities)
}

func (h *OAuthHandler) SavesProgress(ctx context.Context, w SavesGrantWork) (saves.Progress, error) {
	var p saves.Progress
	s := h.streamStore()
	if s == nil || w.Origin != h.instanceOrigin() {
		return p, ErrSavesNotAuthorized
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return p, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = h.lockStreamGrant(ctx, tx, w); err != nil {
		return p, err
	}
	p.Authorized = true
	err = tx.QueryRowContext(ctx, `SELECT hidden OR verified<=$5 OR NOT backfill_verified,
 CASE WHEN fresh_until IS NULL THEN NOT pending AND retry_at>now() ELSE NOT gap AND attempts=0 AND fresh_until>now() END,verified>$5,attempts>=3,verified,
 (SELECT coalesce(sum(total),0) FROM saves_stream_issues WHERE `+recoveryScope+`),
 verified_issues IS NOT DISTINCT FROM 'clear', verified_issues IS NOT DISTINCT FROM 'conflict' OR verified_issues IS NULL
 FROM saves_stream_recovery JOIN saves_stream_checkpoints USING(origin,archive_id)
 JOIN saves_archive_admissions USING(origin,archive_id) WHERE `+recoveryScope, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation, h.saves.started.Load()).Scan(&p.Hidden, &p.Applied, &p.PreviouslyComplete, &p.Failed, &p.Verification, &p.Rejected, &p.IssuesCleared, &p.Ambiguous)
	if errors.Is(err, sql.ErrNoRows) {
		p.Hidden = true
		return p, nil
	}
	p.Backfilled = p.Applied
	return p, err
}

func (s *PostgresSavesAuthorizationStore) OverdueSavesFences(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM saves_stream_fences WHERE withdrawn_at IS NULL OR archive_id IS NULL OR origin IS NULL OR withdrawn_at<=now()-interval '24 hours'`).Scan(&n)
	return n, err
}
