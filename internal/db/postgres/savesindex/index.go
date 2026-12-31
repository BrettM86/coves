// Package savesindex shares the caller's authorization transaction. It never
// opens a second connection or commits a change separately from its cursor.
package savesindex

import (
	"context"
	"database/sql"
	"errors"

	"Coves/internal/core/saves"
)

var errArchive = errors.New("private archive mismatch")

type reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func Fenced(ctx context.Context, q reader, w saves.GrantWork) (bool, error) {
	var fenced bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM saves_stream_fences WHERE fingerprint=sha256(convert_to($1,'UTF8')))`, w.Origin+" "+w.OwnerDID.String()).Scan(&fenced)
	return fenced, err
}

func Cursor(ctx context.Context, db *sql.DB, origin, archive string) (uint64, error) {
	var id string
	var seq uint64
	err := db.QueryRowContext(ctx, `SELECT archive_id,cursor FROM saves_stream_checkpoints WHERE origin=$1`, origin).Scan(&id, &seq)
	if err != nil {
		return 0, err
	}
	if archive != id {
		return 0, errArchive
	}
	return seq, nil
}

// Never auto-adopt a daemon. Only an independently admitted clean archive
// may have a progress row, including on upgrade and after a restore.
func Apply(ctx context.Context, tx *sql.Tx, archive string, w saves.GrantWork, c saves.Change) (string, error) {
	var seq uint64
	if err := tx.QueryRowContext(ctx, `SELECT cursor FROM saves_stream_checkpoints WHERE origin=$1 AND archive_id=$2 FOR UPDATE`, w.Origin, archive).Scan(&seq); err != nil {
		return "", err
	}
	fenced, err := Fenced(ctx, tx, w)
	if err != nil {
		return "", err
	}
	if !fenced && c.Issue == "fenced" {
		return "", errArchive
	}
	if c.Cursor <= seq {
		return "", nil
	}
	issue := c.Issue
	if fenced && c.Issue == "fenced" {
		// Never consume the payload. Invalidate even a scan already in flight;
		// initial scheduling shares the checkpoint lock if no job exists yet.
		_, err = tx.ExecContext(ctx, `UPDATE saves_stream_recovery r SET target=$4,pending=true,gap=true,
 sealed_inventory=NULL,hidden=r.hidden OR $5,retry_at=CASE WHEN r.attempts>0 THEN r.retry_at ELSE now() END
 FROM saves_enrollment_fences f WHERE r.owner_did=$1 AND r.origin=$2 AND r.archive_id=$3
 AND (r.owner_did,r.origin,r.incarnation,r.generation)=(f.owner_did,f.origin,f.incarnation,f.generation)`, w.OwnerDID.String(), w.Origin, archive, c.Cursor, c.Reset)
		if err != nil {
			return "", err
		}
	} else if fenced && c.Operation != "spaceDeleted" && c.Operation != "accountDeleted" {
		switch c.Operation {
		case "inactive", "active", "verify", "repoRemoved", "recover", "identity":
			if err = advanceScope(ctx, tx, w, archive, c); err != nil {
				return "", err
			}
		default:
			return "", errArchive
		}
	}
	if !fenced && c.Operation != "unmanaged" && c.Operation != "accountDeleted" && c.Operation != "spaceDeleted" {
		if err = advanceScope(ctx, tx, w, archive, c); err != nil {
			return "", err
		}
		issue, err = Fold(ctx, tx, w, c)
		if err != nil {
			return "", err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE saves_stream_checkpoints SET cursor=$2 WHERE origin=$1`, w.Origin, c.Cursor)
	return issue, err
}

func advanceScope(ctx context.Context, tx *sql.Tx, w saves.GrantWork, archive string, c saves.Change) error {
	args := []any{w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation, archive, c.Cursor}
	switch c.Operation {
	case "recover", "inactive", "active", "verify", "repoRemoved", "sync":
		_, err := tx.ExecContext(ctx, `INSERT INTO saves_stream_recovery AS r(owner_did,origin,incarnation,generation,archive_id,target,inactive,gap)
 VALUES($1,$2,$3,$4,$5,$6,$7='inactive',true) ON CONFLICT ON CONSTRAINT saves_stream_recovery_pkey DO UPDATE SET
 target=excluded.target,sealed_inventory=NULL,pending=true,gap=true,hidden=r.hidden OR $7<>'recover' OR $8,
 staged=CASE WHEN $7 IN ('active','verify') THEN 0 ELSE r.staged END,
 shadow=CASE WHEN $7 IN ('active','verify') THEN NULL ELSE r.shadow END,
 inactive=CASE WHEN $7 IN ('inactive','active','verify') THEN excluded.inactive ELSE r.inactive END,
 retry_at=now(), attempts=0`, append(args, c.Operation, c.Reset)...)
		return err
	default:
		_, err := tx.ExecContext(ctx, `UPDATE saves_stream_recovery SET target=$6,sealed_inventory=NULL,hidden=hidden OR gap,
 retry_at=CASE WHEN pending AND gap AND attempts=0 THEN now() ELSE retry_at END
 WHERE owner_did=$1 AND origin=$2 AND incarnation=$3 AND generation=$4 AND archive_id=$5`, args...)
		return err
	}
}

// Fold projects a validated private event without touching the global cursor.
func Fold(ctx context.Context, tx *sql.Tx, w saves.GrantWork, c saves.Change) (string, error) {
	issue := c.Issue
	var err error
	switch c.Operation {
	case "recover", "identity", "inactive", "active", "verify":
		return "", nil
	case "repoRemoved":
		c.Operation = "sync"
	case "sync", "create", "update", "delete":
	default:
		return "", errArchive
	}
	if issue != "invalid_key" {
		issue, err = project(ctx, tx, w, c)
		if err != nil {
			return "", err
		}
	}
	if issue != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE saves_stream_recovery SET verified_issues=NULL
 WHERE owner_did=$1 AND origin=$2 AND incarnation=$3 AND generation=$4`, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation); err != nil {
			return "", err
		}
		if _, err = tx.ExecContext(ctx, `WITH issues(seq,code) AS (VALUES ($5::bigint,$6::text))`+countRejections, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation, c.Cursor, issue); err != nil {
			return "", err
		}
	}
	return issue, err
}

// Live and replay can each see rejections the other missed. Count only
// newly covered sequences, atomically with their scoped projection.
const countRejections = `, added AS (
 INSERT INTO saves_stream_rejections(owner_did,origin,incarnation,generation,seq,code)
 SELECT $1,$2,$3,$4,seq,code FROM issues WHERE seq > (
 SELECT legacy_through FROM saves_stream_checkpoints JOIN saves_archive_admissions USING(origin,archive_id) WHERE origin=$2
 ) ON CONFLICT DO NOTHING RETURNING code
 ) INSERT INTO saves_stream_issues AS i(owner_did,origin,incarnation,generation,code,total)
 SELECT $1,$2,$3,$4,code,count(*) FROM added GROUP BY code
 ON CONFLICT ON CONSTRAINT saves_stream_issues_pkey DO UPDATE SET total=i.total+excluded.total`

func project(ctx context.Context, tx *sql.Tx, w saves.GrantWork, c saves.Change) (string, error) {
	const scope = `owner_did=$1 AND origin=$2 AND incarnation=$3 AND generation=$4 AND space_uri=$5 AND writer_did=$6`
	args := []any{w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation, c.Space, c.Writer}
	if c.Operation == "sync" {
		_, err := tx.ExecContext(ctx, `DELETE FROM saves_records WHERE `+scope, args...)
		return "", err
	}
	args = append(args, c.Collection, c.Key)
	// A delete also burns an unseen key. Conflicts cannot be repaired by
	// replaying the original CID. Sync alone does not burn keys. Retirement
	// clears the CID but leaves the first acceptance sequence for recovery.
	var retired bool
	err := tx.QueryRowContext(ctx, `INSERT INTO saves_record_keys AS k
 (owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey,cid,retired,retired_seq,accepted_seq)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,CASE WHEN NOT $10 THEN $9::text END,$10,CASE WHEN $10 THEN $11::bigint END,CASE WHEN NOT $10 THEN $11 END)
 ON CONFLICT ON CONSTRAINT saves_record_keys_pkey DO UPDATE SET
 cid=CASE WHEN k.cid=excluded.cid THEN k.cid END,
 retired_seq=CASE WHEN k.retired THEN k.retired_seq WHEN excluded.retired OR k.cid<>excluded.cid THEN $11 END,
 retired=k.retired OR excluded.retired OR k.cid<>excluded.cid
 RETURNING retired`, append(args, c.CID, c.Operation != "create" || c.Issue != "", c.Cursor)...).Scan(&retired)
	if err != nil {
		return "", err
	}
	if retired {
		issue := c.Issue
		if issue == "" && c.Operation != "delete" {
			issue = "conflict"
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM saves_records WHERE `+scope+` AND collection=$7 AND rkey=$8`, args...)
		return issue, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO saves_records
 (owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey,cid,subject_uri,saved_at)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`, append(args, c.CID, c.Subject, c.SavedAt)...)
	return "", err
}
