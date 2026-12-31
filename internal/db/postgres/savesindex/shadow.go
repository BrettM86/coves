package savesindex

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"time"

	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

// Shadow is a compact fold of a drained private prefix, never raw frames or
// PDS values. A blank CID burns the key; a blank subject omits the live row.
type Shadow struct {
	Through   uint64
	Inactive  bool
	Private   map[string]string
	Malformed map[string]string // first rejected CID, while still present
	Keys      map[string]shadowKey
	// Only unpublished sequences survive staging. Never keep a deleted
	// candidate's CID, subject or timestamp for rejection accounting.
	Issues     map[uint64]string
	Candidates map[string][]uint64
	Retired    map[string]uint64
}

type shadowKey struct {
	CID, Subject string
	SavedAt      time.Time
}

func (s Shadow) Encode() ([]byte, error) { return json.Marshal(s) }

// ImportSnapshot builds only current keys. There are no replay candidates or
// archive sequence numbers to credit to this generation.
func ImportSnapshot(w saves.GrantWork, frames []saves.Frame) ([]byte, error) {
	type entry struct {
		CID, Subject, Issue string
		SavedAt             time.Time
	}
	keys := make(map[string]entry, len(frames))
	for _, f := range frames {
		_, duplicate := keys[f.Key]
		if _, err := syntax.ParseRecordKey(f.Key); err != nil || duplicate || f.Cursor != 0 || f.Operation != "create" || f.CID == "" || f.Collection != saves.BookmarkCollection || f.Space != saves.SpaceURI(w.OwnerDID) || f.Writer != w.OwnerDID.String() {
			return nil, errArchive
		}
		change := saves.ValidateBookmark(f)
		keys[f.Key] = entry{f.CID, change.Subject, change.Issue, change.SavedAt}
	}
	return json.Marshal(keys)
}

// PublishImport replaces snapshot counts, not replay sequence history. A key
// rejected at first sight stays retired even if its timestamp ages into range.
func PublishImport(ctx context.Context, tx *sql.Tx, w saves.GrantWork, data []byte) error {
	_, err := tx.ExecContext(ctx, `WITH incoming AS (
 SELECT key,value->>'CID' cid,value->>'Subject' subject,value->>'SavedAt' saved,nullif(value->>'Issue','') issue
 FROM json_each($6::json)
 ), ledger AS (
 INSERT INTO saves_record_keys AS k(owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey,cid,retired,import_rejection,import_rejected_cid)
 SELECT $1,$2,$3,$4,$5,$1,'social.coves.feed.bookmark',key,CASE WHEN issue IS NULL THEN cid END,issue IS NOT NULL,issue,CASE WHEN issue IS NOT NULL THEN cid END FROM incoming
 ON CONFLICT ON CONSTRAINT saves_record_keys_pkey DO UPDATE SET
 import_rejected_cid=CASE WHEN k.import_rejected_cid=coalesce(excluded.cid,excluded.import_rejected_cid) THEN k.import_rejected_cid END,
 cid=CASE WHEN k.cid=excluded.cid THEN k.cid END,retired=k.retired OR excluded.retired OR k.cid<>excluded.cid
 RETURNING rkey,retired,CASE WHEN import_rejected_cid IS NOT NULL THEN import_rejection END AS rejection
 ), projected AS (
 INSERT INTO saves_records(owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey,cid,subject_uri,saved_at)
 SELECT $1,$2,$3,$4,$5,$1,'social.coves.feed.bookmark',key,cid,subject,saved::timestamptz FROM incoming JOIN ledger ON key=rkey WHERE NOT retired
 ) INSERT INTO saves_stream_issues(owner_did,origin,incarnation,generation,code,total)
 SELECT $1,$2,$3,$4,coalesce(rejection,'conflict'),count(*) FROM ledger WHERE retired GROUP BY rejection`,
		w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation, saves.SpaceURI(w.OwnerDID), string(data))
	return err
}

type Identity struct {
	CID string
	Seq uint64
}

// observe merges an immutable identity, never a projected row. A compacted
// live create can itself conflict with a recovered prefix.
func (s *Shadow) observe(key string, id Identity) {
	if old, seen := s.Keys[key]; !seen {
		s.Keys[key] = shadowKey{CID: id.CID}
	} else if old.CID != id.CID {
		if old.CID != "" {
			s.Retired[key] = id.Seq
		}
		s.Keys[key] = shadowKey{}
		s.Issues[id.Seq] = "conflict"
	}
}

func (s *Shadow) Fold(ctx context.Context, w saves.GrantWork, archive string, through uint64, frames []saves.Frame, identities map[string]Identity) error {
	if through < s.Through {
		return errArchive
	}
	if s.Keys == nil {
		s.Keys = make(map[string]shadowKey)
	}
	if s.Private == nil {
		s.Private = make(map[string]string)
	}
	if s.Malformed == nil {
		s.Malformed = make(map[string]string)
	}
	if s.Issues == nil {
		s.Issues = make(map[uint64]string)
		s.Candidates = make(map[string][]uint64)
		s.Retired = make(map[string]uint64)
	}
	consumer := saves.Consumer{Verify: func(context.Context, string) (saves.GrantWork, string, error) {
		return w, "com.atproto.personalspace.policy", nil
	}, Alert: func() {}, Apply: func(_ context.Context, _ string, _ saves.GrantWork, c saves.Change) (string, error) {
		switch c.Operation {
		case "identity":
			return "", nil
		case "inactive", "active", "verify":
			s.Inactive = c.Operation == "inactive"
			return "", nil
		case "sync", "repoRemoved":
			clear(s.Private)
			for key, k := range s.Keys {
				s.Keys[key] = shadowKey{CID: k.CID}
			}
			return "", nil
		case "create", "update":
			s.Private[c.Key] = c.CID
		case "delete":
			delete(s.Private, c.Key)
			delete(s.Malformed, c.Key)
		default:
			return "", errArchive
		}
		if s.Malformed[c.Key] != c.CID {
			delete(s.Malformed, c.Key)
		}
		if c.Issue != "" {
			s.Issues[c.Cursor] = c.Issue
		}
		if c.Issue == "invalid_key" {
			if c.Operation != "delete" {
				s.Malformed[c.Key] = c.CID
			}
			return "", nil
		}
		if id, ok := identities[c.Key]; ok && id.Seq <= c.Cursor {
			if id.Seq < c.Cursor {
				s.observe(c.Key, id)
			}
			delete(identities, c.Key) // At equality the frame itself supplies the identity.
		}
		old, seen := s.Keys[c.Key]
		// A malformed replacement still conflicts with a prior identity.
		if !seen && c.Operation == "create" && c.Issue != "" {
			s.Malformed[c.Key] = c.CID
		}
		if c.Operation == "create" && c.Issue == "" && (!seen || old.CID == c.CID) {
			s.Keys[c.Key] = shadowKey{c.CID, c.Subject, c.SavedAt}
			s.Candidates[c.Key] = append(s.Candidates[c.Key], c.Cursor)
		} else {
			if !seen || old.CID != "" {
				s.Retired[c.Key] = c.Cursor
			}
			s.Keys[c.Key] = shadowKey{}
			if c.Issue == "" && c.Operation != "delete" {
				s.Issues[c.Cursor] = "conflict"
			}
		}
		return "", nil
	}}
	for _, f := range frames {
		if ctx.Err() != nil || f.Cursor <= s.Through || f.Cursor > through || f.Writer != w.OwnerDID.String() {
			return errArchive
		}
		if _, err := consumer.Process(ctx, archive, f); err != nil {
			return err
		}
		s.Through = f.Cursor
	}
	for key, id := range identities {
		if _, seen := s.Keys[key]; seen {
			s.observe(key, id)
		}
	}
	s.Through = through
	return nil
}

// Reconcile the independently replayed history against immutable identities
// retained across resets. Only surviving keys can supply a projected row.
// Compare both replay candidates and the first live acceptance against the
// merged retirement: compaction can hide that acceptance from replay entirely.
func Publish(ctx context.Context, tx *sql.Tx, w saves.GrantWork, data []byte) error {
	_, err := tx.ExecContext(ctx, `WITH candidates(key,seqs) AS (
 SELECT key,value FROM json_each($6::json->'Candidates')
 ), incoming AS (
 SELECT key, nullif(value->>'CID','') cid, value->>'Subject' subject, value->>'SavedAt' saved,
 retirement.seq::bigint retired_seq, (seqs->>0)::bigint accepted_seq FROM json_each($6::json->'Keys')
 LEFT JOIN candidates USING(key)
 LEFT JOIN json_each_text($6::json->'Retired') retirement(key,seq) USING(key)
 ), ledger AS (
 INSERT INTO saves_record_keys AS k(owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey,cid,retired,retired_seq,accepted_seq)
 SELECT $1,$2,$3,$4,$5,$1,'social.coves.feed.bookmark',key,cid,cid IS NULL,retired_seq,CASE WHEN cid IS NOT NULL THEN accepted_seq END FROM incoming
 ON CONFLICT ON CONSTRAINT saves_record_keys_pkey DO UPDATE SET
 accepted_seq=CASE WHEN k.cid=excluded.cid THEN least(k.accepted_seq,excluded.accepted_seq) ELSE k.accepted_seq END,
 retired_seq=least(k.retired_seq,excluded.retired_seq,
 CASE WHEN k.cid<>excluded.cid THEN excluded.accepted_seq END),
 cid=CASE WHEN k.cid=excluded.cid THEN k.cid END,retired=k.retired OR excluded.retired OR k.cid<>excluded.cid
 RETURNING rkey,retired,retired_seq,accepted_seq
 ), projected AS (
 INSERT INTO saves_records(owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey,cid,subject_uri,saved_at)
 SELECT $1,$2,$3,$4,$5,$1,'social.coves.feed.bookmark',key,cid,subject,saved::timestamptz FROM incoming JOIN ledger ON key=rkey WHERE NOT retired AND subject<>''
 ), issues(seq,code) AS (
 SELECT key::bigint,value FROM json_each_text($6::json->'Issues')
 UNION ALL
 SELECT accepted_seq,'conflict' FROM ledger WHERE accepted_seq>=retired_seq
 UNION ALL
 SELECT seq::bigint,'conflict' FROM candidates JOIN ledger ON key=rkey
 CROSS JOIN LATERAL json_array_elements_text(seqs) candidate(seq) WHERE seq::bigint>=retired_seq
 )`+countRejections, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation, saves.SpaceURI(w.OwnerDID), string(data))
	return err
}
