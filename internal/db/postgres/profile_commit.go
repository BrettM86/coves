package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"Coves/internal/core/users"
)

func (r *postgresUserRepo) ProfileProgress(ctx context.Context, did string) (users.ProfileProgress, error) {
	return readProfileProgress(ctx, r.db, did)
}

func readProfileProgress(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, did string,
) (users.ProfileProgress, error) {
	var p users.ProfileProgress
	err := q.QueryRowContext(ctx, `SELECT coalesce(g.rev,''),coalesce(p.completed_rev,''),coalesce(p.origin_rev,''),
		g.rev IS NOT NULL AND (p.did IS NULL OR p.live_after_delete),coalesce(p.live_after_delete,false),
		coalesce(a.source,''),coalesce(a.generation,0),
		COALESCE(u.origin_bot,false) OR NOT ((u.display_name,u.description,u.avatar_cid,u.banner_cid,u.origin,u.origin_username,u.origin_url,u.origin_software) IS NULL)
		FROM (SELECT $1::text AS did) subject LEFT JOIN users u USING(did)
		LEFT JOIN profile_applications a USING(did)
		LEFT JOIN profile_progress p USING(did)
		LEFT JOIN jetstream_record_revs g ON g.record_uri=$2`, did, "at://"+did+"/"+users.ProfileCollection+"/self").Scan(
		&p.Revision, &p.Completed, &p.OriginRevision, &p.Deleted, &p.LiveAfterDelete, &p.Source, &p.Generation, &p.Populated)
	if err != nil {
		return p, fmt.Errorf("read profile progress: %w", err)
	}
	return p, nil
}

type lockedProfile struct {
	users.ProfileDecision
	revision string
}

var (
	errProfileEndpointChanged = fmt.Errorf("profile confirmed at a different endpoint: %w", users.ErrIdentityChanged)
	errProfileProgressChanged = fmt.Errorf("profile progress changed during confirmation: %w", users.ErrIdentityChanged)
)

// The refresh session lock (events/reconciliation only) comes first. In SQL:
// erasure → moderation subject → DID state → profile URI → projection/blobs.
// The subject serializes even an absent gate. Do not call Create, promotion
// or any network operation from this transaction.
func lockProfile(ctx context.Context, tx *sql.Tx, did string, commit users.ProfileCommit) (accountState, lockedProfile, error) {
	a, err := lockAccount(ctx, tx, did, false)
	if err != nil {
		return a, lockedProfile{}, err
	}
	progress, err := readProfileProgress(ctx, tx, did)
	if err != nil {
		return a, lockedProfile{}, err
	}
	p := lockedProfile{progress.Decide(commit, a.AccountSnapshot), progress.Revision}
	if p.Action == users.IgnoreProfile {
		return a, p, users.ErrProfileAlreadyApplied
	}
	// Both matches and mismatches expire on intervening progress, even
	// when a replay changes only the application generation.
	if (commit.WriteEndpoint != "" || commit.ConfirmedAt != "" || p.Confirm) && progress != commit.Before {
		return a, p, errProfileProgressChanged
	}
	if commit.WriteEndpoint != "" && commit.WriteEndpoint != a.endpoint {
		return a, p, errProfileEndpointChanged
	}
	proof, fresh := users.ProfileVerification(ctx)
	if !a.observed || a.stale {
		return a, p, users.ErrIdentityChanged
	}
	endpoint := a.endpoint
	if fresh {
		if !users.MatchesAdmission(ctx, did, proof.Handle, proof.PDSURL) {
			return a, p, users.ErrIdentityChanged
		}
		endpoint = proof.PDSURL
	} else if !commit.Delete && (!a.HasUser || users.RequiresAccountIdentity(ctx)) {
		return a, p, users.ErrIdentityChanged
	} else if commit.RejectedDocument != nil {
		endpoint = commit.RejectedDocument.PDSURL
	}
	if p.Confirm && commit.ConfirmedAt == "" {
		return a, p, users.ErrIdentityChanged
	}
	if p.Confirm && commit.ConfirmedAt != endpoint {
		return a, p, errProfileEndpointChanged
	}
	return a, p, nil
}

func (r *postgresUserRepo) CheckProfileMismatch(ctx context.Context, did string, commit users.ProfileCommit) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin profile confirmation check: %w", err)
	}
	defer tx.Rollback()
	a, _, lockErr := lockProfile(ctx, tx, did, commit)
	// Intervening profile progress or a move invalidates confirmation, not
	// the independent observation against the original account version.
	if commit.RejectedDocument == nil || !a.observed || a.stale {
		return lockErr
	}
	if lockErr != nil && !errors.Is(lockErr, users.ErrProfileAlreadyApplied) &&
		!errors.Is(lockErr, errProfileEndpointChanged) && !errors.Is(lockErr, errProfileProgressChanged) {
		return lockErr
	}
	// Return the original decision after commit: acknowledge rejection or
	// supersession, but require fresh getRecord evidence after a move.
	if err := a.recordEndpoint(ctx, tx, commit.RejectedDocument, commit.RetainPair); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit rejected profile endpoint: %w", err)
	}
	return lockErr
}

func recordProfileApplication(ctx context.Context, tx *sql.Tx, did string, commit users.ProfileCommit, ordered bool) error {
	source := "write"
	if ordered {
		source = "ordered"
		if commit.Revision == "" {
			source = "revisionless"
		} else if commit.WriteEndpoint == "" && commit.Before.Guarded() {
			// Current content and absence are both undated. Materialize the
			// legacy guard before a clear or a new bound hides its evidence.
			source = cmp.Or(commit.Before.Source, "backfill")
			// A verified delivery has now applied the current origin.
			// Keep the existing undated backfill guard on the text, but
			// stop treating a revisionless API projection as pending.
			if source == "revisionless" && commit.ConfirmedAt != "" && !commit.Delete {
				source = "backfill"
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO profile_applications(did, source) VALUES ($1, $2)
		ON CONFLICT (did) DO UPDATE SET source = EXCLUDED.source, generation = profile_applications.generation + 1`, did, source); err != nil {
		return fmt.Errorf("record profile application: %w", err)
	}
	return nil
}

func claimProfile(ctx context.Context, tx *sql.Tx, did string, commit users.ProfileCommit) (bool, error) {
	a, p, err := lockProfile(ctx, tx, did, commit)
	if err != nil {
		return false, err
	}
	// The subject lock covers both bounds. Order only the delivered origin;
	// neither a getRecord result nor an origin match dates the text.
	// Equal completion from a prior lifetime cannot complete restored text.
	if p.Action == users.RecoverOrigin {
		if _, err := tx.ExecContext(ctx, `INSERT INTO profile_progress(did,origin_rev,live_after_delete) VALUES($1,$2,$3)
			ON CONFLICT(did) DO UPDATE SET origin_rev=excluded.origin_rev, live_after_delete=excluded.live_after_delete,
			completed_rev=NULLIF(profile_progress.completed_rev,excluded.origin_rev)`,
			did, commit.Revision, commit.Before.Deleted); err != nil {
			return false, fmt.Errorf("record profile origin progress: %w", err)
		}
	}
	if p.Action == users.CompleteProfile || p.Action == users.ClearProfile || p.Action == users.RetainLiveProfile || p.Action == users.ProjectProfileText {
		var claimed string
		err := tx.QueryRowContext(ctx, `INSERT INTO jetstream_record_revs(record_uri,rev)
			VALUES($1,$2) ON CONFLICT(record_uri) DO UPDATE SET rev=excluded.rev, updated_at=now()
			WHERE jetstream_record_revs.rev=$3 RETURNING rev`, "at://"+did+"/"+users.ProfileCollection+"/self", commit.Revision, p.revision).Scan(&claimed)
		if errors.Is(err, sql.ErrNoRows) {
			return false, users.ErrIdentityChanged
		}
		if err != nil {
			return false, fmt.Errorf("claim profile revision: %w", err)
		}
		switch p.Action {
		case users.ClearProfile:
			_, err = tx.ExecContext(ctx, `DELETE FROM profile_progress WHERE did=$1`, did)
		case users.ProjectProfileText:
			// Empty is never a valid revision. It distinguishes a known live,
			// incomplete save from migration 129's unknown (NULL) legacy gate
			// after erasure removes the application. Deletes remove the row.
			_, err = tx.ExecContext(ctx, `INSERT INTO profile_progress(did,completed_rev) VALUES($1,'')
				ON CONFLICT(did) DO UPDATE SET completed_rev='', live_after_delete=false, origin_rev=NULL`, did)
		case users.CompleteProfile:
			_, err = tx.ExecContext(ctx, `INSERT INTO profile_progress(did,completed_rev) VALUES($1,$2)
				ON CONFLICT(did) DO UPDATE SET completed_rev=excluded.completed_rev, live_after_delete=false, origin_rev=NULL`, did, claimed)
		}
		if err != nil {
			return false, fmt.Errorf("record profile completion: %w", err)
		}
	}
	// A confirmed revisionless save proves a legacy profile is live, not
	// when it was written. Keep the bound and any completed or origin work.
	if p.Action == users.ProjectWithoutRevision && commit.WriteEndpoint != "" && p.revision != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE profile_progress SET completed_rev=''
			WHERE did=$1 AND completed_rev IS NULL AND NOT live_after_delete`, did); err != nil {
			return false, fmt.Errorf("record live legacy profile: %w", err)
		}
	}
	// Keep the delete revision ineligible even after observing live content.
	// This evidence survives erasure without preserving a CID or payload.
	if p.Action == users.RetainLiveProfile || p.Action == users.ReplaceGuardedDeletion {
		if _, err := tx.ExecContext(ctx, `INSERT INTO profile_progress(did,live_after_delete) VALUES($1,true)
			ON CONFLICT(did) DO UPDATE SET completed_rev=NULL, live_after_delete=true,
			origin_rev=CASE WHEN $2 THEN NULL ELSE profile_progress.origin_rev END`, did, commit.Delete); err != nil {
			return false, fmt.Errorf("record live profile after delete: %w", err)
		}
		if p.Action == users.RetainLiveProfile {
			// No projection follows to persist the inferred guard.
			if commit.Before.Source == "" && commit.Before.Guarded() {
				return false, recordProfileApplication(ctx, tx, did, commit, true)
			}
			return false, nil
		}
	}
	if commit.RejectedDocument != nil {
		if err := a.recordEndpoint(ctx, tx, commit.RejectedDocument, commit.RetainPair); err != nil {
			return false, err
		}
	}
	proof, fresh := users.ProfileVerification(ctx)
	if fresh {
		if err := a.accept(ctx, tx, proof.Handle, proof.PDSURL, true, true); err != nil {
			return false, err
		}
		if !a.HasUser {
			if _, err := tx.ExecContext(ctx, `INSERT INTO users(did,handle,pds_url,index_source) VALUES($1,$2,$3,'account')`, did, proof.Handle, proof.PDSURL); err != nil {
				return false, fmt.Errorf("project profile account: %w", err)
			}
		}
	}
	return a.HasUser || fresh, nil
}
