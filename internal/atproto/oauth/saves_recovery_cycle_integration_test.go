//go:build integration

package oauth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/saves"
)

func TestSavesRecoveryRoutineRecheck(t *testing.T) {
	s := newRecoveryFixture(t)
	ctx, h := t.Context(), s.in.Handler
	require.NoError(t, s.recoveryChange(t, 1, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 2, nil))
	status := func() saves.SyncStatus {
		t.Helper()
		p, err := h.SavesProgress(ctx, s.owner)
		require.NoError(t, err)
		return p.Status()
	}
	ready := saves.SyncStatus{State: "ready", Visible: true}
	require.Equal(t, ready, status())
	_, err = s.db.Exec(`UPDATE saves_stream_recovery SET retry_at=now()`)
	require.NoError(t, err)
	require.NoError(t, h.ScheduleSavesRecovery(ctx))
	jobs, err = h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	job := jobs[0]
	if job.Work != s.owner {
		job = jobs[1]
	}
	require.Equal(t, s.owner, job.Work)
	assert.Equal(t, ready, status(), "scheduling a routine recheck is not lag")
	require.NoError(t, h.RetrySavesRecovery(ctx, job, saves.ErrScopeRetry))
	require.Equal(t, "lag", status().Reason, "failed verification invalidates readiness")
	// A replay gap resets the failure count, but is itself evidence of lag.
	require.NoError(t, s.recoveryChange(t, 2, "recover"))
	require.Equal(t, "lag", status().Reason)
}

func TestSavesRecoveryMalformedReplacementRemainsAmbiguous(t *testing.T) {
	for _, mode := range []string{"retained shadow", "compacted replay"} {
		t.Run(mode, func(t *testing.T) {
			s := newRecoveryFixture(t)
			ctx, h := t.Context(), s.in.Handler
			first := streamFrame(s.owner, 1, streamKey)
			s.process(t, s.owner, first, "")
			require.NoError(t, s.recoveryChange(t, 2, "recover"))
			jobs, err := h.PendingSavesRecovery(ctx)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 3, []saves.Frame{first}))
			_, progress, err := h.SavesReadState(ctx, s.owner)
			require.NoError(t, err)
			require.Equal(t, saves.SyncStatus{State: "ready", Visible: true}, progress.Status())
			s.records(t, s.owner, streamKey)

			seq, operation := uint64(3), "recover"
			if mode == "compacted replay" {
				require.NoError(t, s.recoveryChange(t, seq, "sync"))
				s.process(t, s.owner, streamFrame(s.owner, seq+1, streamKey), "")
				seq, operation = seq+2, "active"
			}
			replacement := streamFrame(s.owner, seq, streamKey)
			replacement.CID = "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
			replacement.Record["subject"] = "invalid"
			s.process(t, s.owner, replacement, "invalid_subject")
			require.NoError(t, s.recoveryChange(t, seq+1, operation))
			jobs, err = h.PendingSavesRecovery(ctx)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			require.NoError(t, h.LoadSavesRecovery(ctx, &jobs[0]))
			if mode == "compacted replay" {
				require.Empty(t, jobs[0].Shadow.Keys, "active discarded the earlier valid shadow")
			}
			require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], seq+2, []saves.Frame{replacement}))
			_, progress, err = h.SavesReadState(ctx, s.owner)
			require.NoError(t, err)
			status := progress.Status()
			assert.Equal(t, "delayed", status.State, "a malformed value cannot clear the immutable-key conflict")
			assert.Equal(t, "partial", status.Reason)
			assert.True(t, status.Visible)
			assert.Positive(t, status.Rejected)
			s.records(t, s.owner)
		})
	}
}

func TestSavesRecoveryRoutineRecheckWaitingWithoutInventory(t *testing.T) {
	for _, mode := range []string{"unchanged target", "live target advancement"} {
		t.Run(mode, func(t *testing.T) {
			s := newRecoveryFixture(t)
			ctx, h := t.Context(), s.in.Handler
			first := streamFrame(s.owner, 1, streamKey)
			s.process(t, s.owner, first, "")
			require.NoError(t, s.recoveryChange(t, 2, "recover"))
			jobs, err := h.PendingSavesRecovery(ctx)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 3, []saves.Frame{first}))
			status := func() saves.SyncStatus {
				t.Helper()
				_, progress, err := h.SavesReadState(ctx, s.owner)
				require.NoError(t, err)
				return progress.Status()
			}
			ready := saves.SyncStatus{State: "ready", Visible: true}
			require.Equal(t, ready, status())
			_, err = s.db.Exec(`UPDATE saves_stream_recovery SET retry_at=now()`)
			require.NoError(t, err)
			require.NoError(t, h.ScheduleSavesRecovery(ctx))
			jobs, err = h.PendingSavesRecovery(ctx)
			require.NoError(t, err)
			var job SavesRecovery
			for _, candidate := range jobs {
				if candidate.Work == s.owner {
					job = candidate
				}
			}
			require.Equal(t, s.owner, job.Work)
			require.NoError(t, h.LoadSavesRecovery(ctx, &job))
			require.Nil(t, job.Inventory.Matched, "this is not a paginated inventory continuation")
			require.Equal(t, ready, status(), "ordinary scheduling alone does not invalidate a fresh view")

			// The source boundary is ahead of committed replay, even though the
			// previous verification has not expired and no live gap was reported.
			err = h.CompleteSavesRecovery(ctx, job, 4, nil)
			require.ErrorIs(t, err, saves.ErrWaiting)
			if mode == "live target advancement" {
				s.process(t, s.owner, streamFrame(s.owner, 3, streamKey), "")
				var target uint64
				var verified int64
				require.NoError(t, s.db.QueryRow(`SELECT target,verified FROM saves_stream_recovery WHERE owner_did=$1`, s.owner.OwnerDID.String()).Scan(&target, &verified))
				require.Greater(t, target, job.Through)
				require.Equal(t, job.prior, verified, "live advancement did not supersede the observed verification")
				require.Equal(t, ready, status())
			}
			require.NoError(t, h.RetrySavesRecovery(ctx, job, err))
			assert.Equal(t, saves.SyncStatus{State: "delayed", Visible: true, Reason: "lag", Retryable: true}, status())
			s.records(t, s.owner, streamKey)
		})
	}
}

func TestSavesRecoveryMalformedWithConflict(t *testing.T) {
	s := newRecoveryFixture(t)
	ctx, h := t.Context(), s.in.Handler
	verify := func(seq uint64, frames ...saves.Frame) {
		t.Helper()
		require.NoError(t, s.recoveryChange(t, seq, "recover"))
		jobs, err := h.PendingSavesRecovery(ctx)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		require.NoError(t, h.LoadSavesRecovery(ctx, &jobs[0]))
		require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], seq+1, frames))
	}
	status := func() saves.SyncStatus {
		t.Helper()
		_, p, err := h.SavesReadState(ctx, s.owner)
		require.NoError(t, err)
		return p.Status()
	}
	verify(1)
	require.Equal(t, "ready", status().State)
	bad := streamFrame(s.owner, 2, streamKey)
	bad.Record["subject"] = "invalid"
	s.process(t, s.owner, bad, "invalid_subject")
	require.Equal(t, "delayed", status().State, "previous verification cannot cover a new live rejection")
	verify(3, bad)
	assert.Equal(t, saves.SyncStatus{State: "ready", Visible: true, Reason: "partial", Rejected: 1}, status())

	conflict := streamFrame(s.owner, 4, streamOther)
	conflict.Operation = "update"
	s.process(t, s.owner, conflict, "conflict")
	verify(5, conflict)
	require.Equal(t, "delayed", status().State)
	removed := streamFrame(s.owner, 6, streamOther)
	removed.Operation, removed.CID, removed.Record = "delete", "", nil
	s.process(t, s.owner, removed, "")
	require.Equal(t, "delayed", status().State, "live deletion is not verified absence")
	verify(7, removed)
	assert.Equal(t, saves.SyncStatus{State: "ready", Visible: true, Reason: "partial", Rejected: 2}, status())
	health, err := s.in.Private.SavesHealth(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), health.Rejected)
}

func TestSavesRecoveryDeletedInvalidRecord(t *testing.T) {
	s := newRecoveryFixture(t)
	ctx, h := t.Context(), s.in.Handler
	bad := streamFrame(s.owner, 1, streamKey)
	bad.Record["subject"] = "invalid"
	s.process(t, s.owner, bad, "invalid_subject")
	removed := streamFrame(s.owner, 2, streamKey)
	removed.Operation, removed.CID, removed.Record = "delete", "", nil
	s.process(t, s.owner, removed, "")
	require.NoError(t, s.recoveryChange(t, 3, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 4, []saves.Frame{bad, removed}))
	s.records(t, s.owner)
	health, err := s.in.Private.SavesHealth(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), health.Rejected, "retain the historical rejection without double counting replay")
	p, err := h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.Equal(t, saves.SyncStatus{State: "ready", Visible: true}, p.Status())
}

func TestSavesRecoveryAttempt(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	h := s.in.Handler
	require.NoError(t, h.ScheduleSavesRecovery(ctx))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	j := jobs[0]
	if j.Work != s.owner {
		j = jobs[1]
	}
	require.Error(t, h.CompleteSavesRecovery(ctx, j, 1, nil), "unverified admission")
	_, err = s.db.Exec(`UPDATE saves_archive_admissions SET backfill_verified=true`)
	require.NoError(t, err)
	require.Error(t, h.CompleteSavesRecovery(ctx, j, 0, nil))
	require.ErrorIs(t, h.CompleteSavesRecovery(ctx, j, 3, nil), saves.ErrWaiting)
	s.progress(t, 0)
	require.NoError(t, h.CompleteSavesRecovery(ctx, j, 1, nil))
	p, err := h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.Equal(t, "ready", p.Status().State)
	_, err = s.db.Exec(`UPDATE saves_stream_recovery SET retry_at=now()`)
	require.NoError(t, err)
	require.NoError(t, h.ScheduleSavesRecovery(ctx))
	require.Error(t, h.CompleteSavesRecovery(ctx, j, 1, nil), "prior attempt cannot publish over renewed verification at same boundary")
	require.NoError(t, s.recoveryChange(t, 2, "inactive"))
	require.NoError(t, s.recoveryChange(t, 4, "active"))
	jobs, err = h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	for _, job := range jobs {
		if job.Work == s.owner {
			j = job
		}
	}
	require.NoError(t, s.recoveryChange(t, 6, "inactive"))
	require.Error(t, h.CompleteSavesRecovery(ctx, j, 7, nil))
	p, err = h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.False(t, p.Status().Visible)
	w, err := h.SavesLifecycleWork(ctx, "at:space/did:web:other.example/social.coves.feed.saves/self")
	require.NoError(t, err)
	_, err = h.ApplySavesChange(ctx, "archive-a", w, saves.Change{Writer: "did:web:other.example", Space: "at:space/did:web:other.example/social.coves.feed.saves/self", Operation: "accountDeleted", Cursor: 8})
	require.NoError(t, err)
	s.progress(t, 8)
}

func TestSavesRecoveryFirstWriter(t *testing.T) {
	for _, mode := range []string{"quiet", "waiting at sync"} {
		t.Run(mode, func(t *testing.T) {
			s := newRecoveryFixture(t)
			ctx, h := t.Context(), s.in.Handler
			ownerJob := func(target uint64) SavesRecovery {
				t.Helper()
				jobs, err := h.PendingSavesRecovery(ctx)
				require.NoError(t, err)
				for _, job := range jobs {
					if job.Work == s.owner {
						require.Equal(t, target, job.Through)
						require.NoError(t, h.LoadSavesRecovery(ctx, &job))
						return job
					}
				}
				t.Fatalf("owner recovery not due at committed target %d", target)
				return SavesRecovery{}
			}
			status := func(state string, visible bool) {
				t.Helper()
				p, err := h.SavesProgress(ctx, s.owner)
				require.NoError(t, err)
				require.Equal(t, state, p.Status().State)
				require.Equal(t, visible, p.Status().Visible)
			}
			require.NoError(t, h.ScheduleSavesRecovery(ctx))
			require.NoError(t, h.CompleteSavesRecovery(ctx, ownerJob(0), 1, nil))
			status("ready", true)
			s.records(t, s.owner)

			reset := saves.Frame{Cursor: 1, TimeUS: 1712102400000000, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "sync"}
			s.process(t, s.owner, reset, "")
			status("syncing", false)
			if mode == "waiting at sync" {
				// The worker observed the reset before the create committed.
				require.NoError(t, h.RetrySavesRecovery(ctx, ownerJob(1), saves.ErrWaiting))
				jobs, err := h.PendingSavesRecovery(ctx)
				require.NoError(t, err)
				for _, job := range jobs {
					require.NotEqual(t, s.owner, job.Work)
				}
			}
			create := streamFrame(s.owner, 2, streamKey)
			s.process(t, s.owner, create, "")
			status("syncing", false)
			job := ownerJob(2)
			require.NoError(t, h.StageSavesRecovery(ctx, &job, 2, []saves.Frame{reset, create}))
			job = ownerJob(2)
			require.Equal(t, map[string]string{streamKey: streamCID}, job.Shadow.Private)
			stale := job
			stale.Work.GrantSessionID = "superseded"
			require.Error(t, h.CompleteSavesRecovery(ctx, stale, 3, nil))
			status("syncing", false)
			require.NoError(t, h.CompleteSavesRecovery(ctx, job, 3, nil))
			status("ready", true)
			s.records(t, s.owner, streamKey)

			removed := streamFrame(s.owner, 3, streamKey)
			removed.Operation, removed.CID, removed.Record = "delete", "", nil
			s.process(t, s.owner, removed, "")
			status("ready", true)
			s.records(t, s.owner)
		})
	}
}

func TestSavesRecoveryQueuedPair(t *testing.T) {
	s := newRecoveryFixture(t)
	ctx, h := t.Context(), s.in.Handler
	require.NoError(t, h.ScheduleSavesRecovery(ctx))
	current := func() SavesRecovery {
		jobs, err := h.PendingSavesRecovery(ctx)
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		if jobs[0].Work == s.owner {
			return jobs[0]
		}
		require.Equal(t, s.owner, jobs[1].Work)
		return jobs[1]
	}
	initial := current()
	const next = 3 // offline create and delete already durable; both inventories empty
	require.ErrorIs(t, h.CompleteSavesRecovery(ctx, initial, next, nil), saves.ErrWaiting)
	first := streamFrame(s.owner, 1, streamKey)
	s.process(t, s.owner, first, "")
	s.records(t, s.owner, streamKey)
	require.ErrorIs(t, h.CompleteSavesRecovery(ctx, current(), next, []saves.Frame{first}), saves.ErrWaiting)
	p, err := h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.False(t, p.Status().Visible)
	removed := streamFrame(s.owner, 2, streamKey)
	removed.Operation, removed.CID, removed.Record = "delete", "", nil
	s.process(t, s.owner, removed, "")
	require.Error(t, h.CompleteSavesRecovery(ctx, initial, next, nil), "scope moved during verification")
	require.NoError(t, h.CompleteSavesRecovery(ctx, current(), next, []saves.Frame{first, removed}))
	p, err = h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.Equal(t, "ready", p.Status().State)
	s.records(t, s.owner)
}

func TestSavesRecoveryReplayTwice(t *testing.T) {
	s := newRecoveryFixture(t)
	ctx, h := t.Context(), s.in.Handler
	first := streamFrame(s.owner, 1, streamKey)
	removed := streamFrame(s.owner, 2, streamKey)
	removed.Operation, removed.CID, removed.Record = "delete", "", nil
	s.process(t, s.owner, first, "")
	for _, seq := range []uint64{2, 3} {
		require.NoError(t, s.recoveryChange(t, seq, "recover"))
		jobs, err := h.PendingSavesRecovery(ctx)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		frames := []saves.Frame{first, removed}
		if seq == 3 {
			frames = append(frames, streamFrame(s.owner, seq, streamOther))
		}
		require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], seq+1, frames))
		p, err := h.SavesProgress(ctx, s.owner)
		require.NoError(t, err)
		require.Equal(t, "ready", p.Status().State, "a historical create before its own delete is not a conflicting re-save")
	}
	s.records(t, s.owner, streamOther)
	s.process(t, s.owner, streamFrame(s.owner, 4, streamKey), "conflict")
}
