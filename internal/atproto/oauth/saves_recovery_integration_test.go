//go:build integration

package oauth

import (
	"testing"
	"time"

	"Coves/internal/core/saves"
	"Coves/internal/db/postgres/savesindex"

	"github.com/stretchr/testify/require"
)

func (s *streamFixture) recoveryChange(t *testing.T, seq uint64, op string) error {
	t.Helper()
	_, err := s.in.Handler.ApplySavesChange(t.Context(), "archive-a", s.owner, saves.Change{Cursor: seq, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: op})
	return err
}

func newRecoveryFixture(t *testing.T) *streamFixture {
	t.Helper()
	s := newStreamFixture(t)
	_, err := s.db.Exec(`UPDATE saves_archive_admissions SET backfill_verified=true`)
	require.NoError(t, err)
	return s
}

func TestSavesRecoveryNewerChange(t *testing.T) {
	s := newRecoveryFixture(t)
	ctx := t.Context()
	h := s.in.Handler
	require.NoError(t, s.recoveryChange(t, 4, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	newer := streamFrame(s.owner, 8, streamOther)
	s.process(t, s.owner, newer, "")
	first := streamFrame(s.owner, 4, streamKey)
	require.Error(t, h.CompleteSavesRecovery(ctx, jobs[0], 9, []saves.Frame{first}), "stale shadow cannot replace newer history")
	jobs, err = h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, uint64(8), jobs[0].Through)
	require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 9, []saves.Frame{first, newer}))
	s.records(t, s.owner, streamKey, streamOther)
	s.progress(t, 8)
}

func TestSavesRecoveryScopedReplay(t *testing.T) {
	s := newRecoveryFixture(t)
	ctx := t.Context()
	first := streamFrame(s.owner, 1, streamKey)
	s.process(t, s.owner, first, "")
	_, err := s.db.Exec(`ALTER TABLE saves_stream_checkpoints ADD CONSTRAINT crash CHECK (cursor <> 4)`)
	require.NoError(t, err)
	require.Error(t, s.recoveryChange(t, 4, "recover"))
	s.progress(t, 1)
	jobs, err := s.in.Handler.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Empty(t, jobs, "a rolled-back delay cannot schedule work")
	_, err = s.db.Exec(`ALTER TABLE saves_stream_checkpoints DROP CONSTRAINT crash`)
	require.NoError(t, err)
	require.NoError(t, s.recoveryChange(t, 4, "recover"))
	s.progress(t, 4)
	s.process(t, s.peer, streamFrame(s.peer, 6, streamKey), "")
	s.records(t, s.peer, streamKey)
	restart := newSavesCycleInstance(t, s.in.f, s.db)
	h := restart.Handler
	// Only the owner's grant can refresh against this provider fixture.
	covered, err := h.CheckSavesGrantCoverage(ctx)
	require.Error(t, err)
	require.True(t, covered)
	jobs, err = h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1, "restart lost scoped delay or queued the peer")
	job := jobs[0]
	require.Equal(t, s.owner, job.Work)
	require.Equal(t, "archive-a", job.Archive)
	require.GreaterOrEqual(t, job.Through, uint64(4))
	p, err := h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.False(t, p.Applied)
	deleted := streamFrame(s.owner, 4, streamKey)
	deleted.Operation, deleted.CID, deleted.Record = "delete", "", nil
	bad := job
	bad.Archive = "archive-b"
	require.Error(t, h.CompleteSavesRecovery(ctx, bad, 7, []saves.Frame{first, deleted}))
	require.Error(t, h.CompleteSavesRecovery(ctx, job, 7, []saves.Frame{first, streamFrame(s.peer, 4, streamKey)}))
	s.records(t, s.owner, streamKey)
	require.ErrorIs(t, h.CompleteSavesRecovery(ctx, job, 8, []saves.Frame{first, deleted}), saves.ErrWaiting)
	require.NoError(t, h.CompleteSavesRecovery(ctx, job, 7, []saves.Frame{first, deleted}))
	s.records(t, s.owner)
	s.records(t, s.peer, streamKey)
	s.progress(t, 6)
	var retired bool
	require.NoError(t, s.db.QueryRow(`SELECT retired AND cid IS NULL FROM saves_record_keys WHERE owner_did=$1 AND rkey=$2`, savesOwnerDID, streamKey).Scan(&retired))
	require.True(t, retired, "recovery cannot forget the deleted identity")
	jobs, err = h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Empty(t, jobs)
}

func TestSavesRecoveryQueueFailure(t *testing.T) {
	s := newStreamFixture(t)
	_, err := s.db.Exec(`ALTER TABLE saves_stream_recovery ADD CONSTRAINT crash CHECK (false) NOT VALID`)
	require.NoError(t, err)
	require.Error(t, s.recoveryChange(t, 4, "recover"))
	s.progress(t, 0)
}

func TestSavesRecoveryLifecycleStore(t *testing.T) {
	for _, op := range []string{"repoRemoved", "inactive", "accountDeleted", "spaceDeleted"} {
		t.Run(op, func(t *testing.T) {
			s := newStreamFixture(t)
			ctx := t.Context()
			s.process(t, s.owner, streamFrame(s.owner, 1, streamKey), "")
			s.process(t, s.peer, streamFrame(s.peer, 3, streamKey), "")
			require.NoError(t, s.recoveryChange(t, 5, op))
			s.progress(t, 5)
			s.records(t, s.peer, streamKey)
			h := s.in.Handler
			switch op {
			case "repoRemoved":
				s.records(t, s.owner)
				w, err := h.SavesStreamWork(ctx, discoverySpaceURI)
				require.NoError(t, err)
				require.Equal(t, s.owner, w)
			case "inactive":
				s.records(t, s.owner, streamKey)
				for _, seq := range []uint64{5, 9} {
					if seq == 9 {
						require.NoError(t, s.recoveryChange(t, seq, "active"))
					}
					p, err := h.SavesProgress(ctx, s.owner)
					require.NoError(t, err)
					require.True(t, p.Hidden, "activation alone is not historical recovery")
				}
				jobs, err := h.PendingSavesRecovery(ctx)
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				require.Equal(t, s.owner, jobs[0].Work)
			default:
				_, err := h.SavesStreamWork(ctx, discoverySpaceURI)
				require.Error(t, err, "deletion must withdraw enrollment even with a usable grant")
				require.Empty(t, discoveryDue(t, s.in), "deletion must not trigger recreation")
				jobs, err := s.in.Private.PendingSavesErasures(ctx)
				require.NoError(t, err)
				for _, job := range jobs {
					require.NoError(t, s.in.Private.EraseSaves(ctx, job))
				}
				s.records(t, s.owner)
				s.records(t, s.peer, streamKey)
			}
		})
	}
}

func TestSavesRecoveryReconnect(t *testing.T) {
	s := newRecoveryFixture(t)
	ctx := t.Context()
	require.NoError(t, s.recoveryChange(t, 2, "recover"))
	h := s.in.Handler
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.NoError(t, withdrawalConfirm(ctx, s.in))
	_, erasures := withdrawalPending(t, s.in.Private)
	require.Len(t, erasures, 1)
	_, err = s.db.Exec(`UPDATE saves_broker_recovery SET retry_after=clock_timestamp()-interval '1 hour'`)
	require.NoError(t, err)
	_, err = s.in.Private.CleanupExpiredSavesAuthorizations(ctx, time.Hour)
	require.NoError(t, err)
	s.in.grant(t, s.in.session(t, savesOwnerDID, "fresh"))
	fresh := discoveryDue(t, s.in)[0]
	require.NoError(t, h.RecordSavesSpace(ctx, fresh, discoverySpaceURI))
	require.NoError(t, s.in.Private.EraseSaves(ctx, erasures[0]))
	require.Error(t, h.CompleteSavesRecovery(ctx, jobs[0], 3, []saves.Frame{streamFrame(s.owner, 2, streamKey)}))
	p, err := h.SavesProgress(ctx, fresh)
	require.NoError(t, err)
	require.True(t, p.Hidden)
	require.Equal(t, "syncing", p.Status().State)
	s.records(t, fresh)
	s.process(t, s.peer, streamFrame(s.peer, 8, streamKey), "")
	s.records(t, s.peer, streamKey)
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT count(*) FROM saves_stream_recovery WHERE incarnation=$1 AND generation=$2`, s.owner.Incarnation, s.owner.Generation).Scan(&n))
	require.Zero(t, n)
}

func TestSavesRecoveryOverdue(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	require.NoError(t, withdrawalConfirm(ctx, s.in))
	_, jobs := withdrawalPending(t, s.in.Private)
	require.Len(t, jobs, 1)
	require.NoError(t, s.in.Private.EraseSaves(ctx, jobs[0]))
	_, err := s.db.Exec(`UPDATE saves_broker_recovery SET retry_after=clock_timestamp()-interval '1 hour'; UPDATE saves_stream_fences SET withdrawn_at=clock_timestamp()-interval '25 hours'; INSERT INTO saves_stream_fences(fingerprint) VALUES ('unknown')`)
	require.NoError(t, err)
	_, err = s.in.Private.CleanupExpiredSavesAuthorizations(ctx, time.Hour)
	require.NoError(t, err)
	restart := newSavesCycleInstance(t, s.in.f, s.db)
	n, err := restart.Private.OverdueSavesFences(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), n, "count overdue and unverifiable history without exposing owners")
	fenced, err := savesindex.Fenced(ctx, s.db, s.owner)
	require.NoError(t, err)
	require.True(t, fenced, "age is not retirement evidence")
}

func TestSavesRecoveryReplacement(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	s.process(t, s.peer, streamFrame(s.peer, 7, streamKey), "")
	require.NoError(t, withdrawalConfirm(ctx, s.in))
	_, err := s.db.Exec(`INSERT INTO saves_stream_fences(fingerprint) VALUES ('unknown')`)
	require.NoError(t, err)
	// Offline operator boundary after independent clean admission, destruction
	// of archive-a and fencing its delegations and workers. Never called on status.
	_, err = s.db.Exec(`SELECT saves_replace_verified_archive($1,'archive-a','archive-b')`, savesOrigin)
	require.NoError(t, err)
	h := s.in.Handler
	cursor, err := h.SavesStreamCursor(ctx, "archive-b")
	require.NoError(t, err)
	require.Zero(t, cursor)
	s.records(t, s.peer)
	p, err := h.SavesProgress(ctx, s.peer)
	require.NoError(t, err)
	require.Equal(t, "syncing", p.Status().State)
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT count(*) FROM saves_stream_fences WHERE archive_id IS NULL`).Scan(&n))
	require.Equal(t, 1, n)
	fenced, err := savesindex.Fenced(ctx, s.db, s.owner)
	require.NoError(t, err)
	require.False(t, fenced)
	change := saves.Change{Cursor: 1, Writer: savesModeratorDID, Space: "at:space/" + savesModeratorDID + "/social.coves.feed.saves/self", Operation: "sync"}
	_, err = h.ApplySavesChange(ctx, "archive-b", s.peer, change)
	require.NoError(t, err)
	change.Cursor = 10
	_, err = h.ApplySavesChange(ctx, "archive-a", s.peer, change)
	require.Error(t, err)
	_, err = s.db.Exec(`SELECT saves_replace_verified_archive($1,'archive-a','archive-c')`, savesOrigin)
	require.Error(t, err, "stale operator work cannot reset the replacement")
	cursor, err = h.SavesStreamCursor(ctx, "archive-b")
	require.NoError(t, err)
	require.Equal(t, uint64(1), cursor)
	// The old archive's sequence 7 precedes every new-archive create.
	_, err = s.db.Exec(`UPDATE saves_archive_admissions SET backfill_verified=true WHERE archive_id='archive-b'`)
	require.NoError(t, err)
	change.Cursor, change.Operation = 3, "recover"
	_, err = h.ApplySavesChange(ctx, "archive-b", s.peer, change)
	require.NoError(t, err)
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	create := streamFrame(s.peer, 2, streamKey)
	create.CID = "different"
	del := streamFrame(s.peer, 3, streamKey)
	del.Operation, del.CID, del.Record = "delete", "", nil
	require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 4, []saves.Frame{create, del}))
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT seq FROM saves_stream_rejections WHERE code='conflict'`).Scan(&n))
	require.Equal(t, 2, n)
}
