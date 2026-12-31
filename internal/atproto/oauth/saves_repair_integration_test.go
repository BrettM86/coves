//go:build integration

package oauth

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/spaces"
	"Coves/internal/core/saves"
	"Coves/tests/testkit"
)

func TestSavesRecoveryAdmission(t *testing.T) {
	s := newStreamFixture(t)
	h, ctx := s.in.Handler, t.Context()
	called := false
	op := func(ctx context.Context, host string, send SavesResourceRequest) error {
		called = true
		base := host + "/xrpc/com.atproto.space.listRecords?space=" + url.QueryEscape(discoverySpaceURI) + "&repo=" + savesOwnerDID + "&collection=social.coves.feed.bookmark&limit=100&excludeValues=true"
		for _, suffix := range []string{"&repo=other", "&excludeValues=false", "&cursor=a&cursor=b", "&cursor=page2", ""} {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+suffix, nil)
			require.NoError(t, err)
			resp, err := send(req)
			if suffix != "" && suffix != "&cursor=page2" {
				require.ErrorIs(t, err, ErrSavesNotAuthorized)
				continue
			}
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/xrpc/com.atproto.server.getSession", nil)
		require.NoError(t, err)
		resp, err := send(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return discoveryGetSpaceThrough(ctx, host, send)
	}
	require.ErrorIs(t, h.WithSavesInventory(ctx, s.owner, op), ErrSavesNotAuthorized)
	require.False(t, called)
	_, err := s.db.Exec(`UPDATE saves_archive_admissions SET backfill_verified=true`)
	require.NoError(t, err)
	require.NoError(t, h.WithSavesInventory(ctx, s.owner, op))
	require.True(t, called)
}

func TestSavesRecoveryBusyInventory(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	s.in.Ordinary.lockTimeout = 100 * time.Millisecond
	err := h.WithSavesInventory(ctx, s.owner, func(context.Context, string, SavesResourceRequest) error {
		w, err := h.SavesStreamWork(ctx, discoverySpaceURI)
		require.NoError(t, err)
		require.ErrorIs(t, h.WithSavesGrant(ctx, w, discoveryGetSpaceThrough), ErrSessionBusy)
		w.GrantSessionID = ""
		_, err = h.ApplySavesChange(ctx, "archive-a", w, saves.Change{Writer: savesOwnerDID, Space: discoverySpaceURI, Cursor: 1, Operation: "recover"})
		require.NoError(t, err)
		s.process(t, s.peer, streamFrame(s.peer, 2, streamKey), "")
		return nil
	})
	require.NoError(t, err)
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, s.owner, jobs[0].Work)
	s.records(t, s.peer, streamKey)
}

func TestSavesRecoveryFenceRace(t *testing.T) {
	s := newStreamFixture(t)
	h, ctx := s.in.Handler, t.Context()
	w, err := h.SavesLifecycleWork(ctx, discoverySpaceURI)
	require.NoError(t, err)
	require.NoError(t, withdrawalConfirm(ctx, s.in))
	_, err = s.db.Exec(`INSERT INTO deleted_accounts(did) VALUES ($1)`, savesOwnerDID)
	require.NoError(t, err)
	issue, err := h.ApplySavesChange(ctx, "archive-a", w, saves.Change{Writer: savesOwnerDID, Space: discoverySpaceURI, Cursor: 1, Operation: "accountDeleted"})
	require.NoError(t, err)
	require.Equal(t, "fenced", issue)
	s.process(t, s.peer, streamFrame(s.peer, 2, streamKey), "")
	_, err = s.db.Exec(`INSERT INTO deleted_accounts(did) VALUES ($1)`, savesModeratorDID)
	require.NoError(t, err)
	_, err = h.ApplySavesChange(ctx, "archive-a", s.peer, saves.Change{Writer: savesModeratorDID, Space: saves.SpaceURI(s.peer.OwnerDID), Cursor: 3, Operation: "accountDeleted"})
	require.Error(t, err, "erasure without withdrawal proof")
	s.progress(t, 2)
}

func TestSavesRecoveryRoutineLag(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	require.NoError(t, s.recoveryChange(t, 1, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 2, nil))
	_, err = s.db.Exec(`UPDATE saves_stream_recovery SET retry_at=now(),fresh_until=now()`)
	require.NoError(t, err)
	require.NoError(t, h.ScheduleSavesRecovery(ctx))
	s.process(t, s.owner, streamFrame(s.owner, 2, streamKey), "")
	p, err := h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.True(t, p.Status().Visible)
	require.Equal(t, "lag", p.Status().Reason)
	require.NoError(t, s.recoveryChange(t, 3, "recover"))
	s.process(t, s.owner, streamFrame(s.owner, 4, streamOther), "")
	p, err = h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.False(t, p.Status().Visible)
}

func TestSavesRecoveryInactiveAdvance(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	require.NoError(t, s.recoveryChange(t, 1, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 2, nil))
	_, err = s.db.Exec(`UPDATE saves_stream_recovery SET retry_at=now()`)
	require.NoError(t, err)
	require.NoError(t, h.ScheduleSavesRecovery(ctx))
	jobs, err = h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	for _, j := range jobs {
		if j.Work != s.owner {
			continue
		}
		for range 3 {
			require.NoError(t, h.RetrySavesRecovery(ctx, j, saves.ErrWaiting))
		}
		s.process(t, s.owner, streamFrame(s.owner, 3, streamOther), "")
		stale := j
		stale.Work.Generation++
		require.Error(t, h.RetrySavesRecovery(ctx, stale, saves.ErrInactive))
		p, err := h.SavesProgress(ctx, s.owner)
		require.NoError(t, err)
		require.True(t, p.Status().Visible)
		require.NoError(t, h.RetrySavesRecovery(ctx, j, saves.ErrInactive))
	}
	p, err := h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.False(t, p.Status().Visible)
}

func TestSavesRecoveryInactiveEvidence(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	require.NoError(t, s.recoveryChange(t, 1, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 2, nil))
	require.NoError(t, s.recoveryChange(t, 2, "recover"))
	jobs, err = h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	j := jobs[0]
	require.NoError(t, h.RetrySavesRecovery(ctx, j, saves.ErrWaiting))
	p, err := h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.True(t, p.Status().Visible)
	require.NoError(t, h.RetrySavesRecovery(ctx, j, saves.ErrInactive))
	p, err = h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.False(t, p.Status().Visible)
	require.Error(t, h.CompleteSavesRecovery(ctx, j, 3, nil))
}

func TestSavesRecoveryResume(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	require.NoError(t, s.recoveryChange(t, 5, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	j := jobs[0]
	require.NoError(t, h.StageSavesRecovery(ctx, &j, 3, []saves.Frame{streamFrame(s.owner, 2, streamKey)}))
	s.records(t, s.owner)
	jobs, err = h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	j = jobs[0]
	require.NoError(t, h.LoadSavesRecovery(ctx, &j))
	require.Equal(t, uint64(3), j.Shadow.Through)
	require.NoError(t, h.StageSavesRecovery(ctx, &j, 5, []saves.Frame{streamFrame(s.owner, 5, streamOther)}))
	j.Inventory = saves.InventoryProgress{Cursor: "page-two", Second: true, Matched: map[string]string{streamKey: streamCID}}
	require.NoError(t, h.RetrySavesRecovery(ctx, j, saves.ErrWaiting))
	_, err = s.db.Exec(`UPDATE saves_stream_recovery SET retry_at=now()`)
	require.NoError(t, err)
	jobs, err = h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.NoError(t, h.LoadSavesRecovery(ctx, &jobs[0]))
	require.Equal(t, j.Inventory, jobs[0].Inventory)
	require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 6, nil))
	s.records(t, s.owner, streamKey, streamOther)
}

func TestSavesRecoveryRestoredPrefix(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	require.NoError(t, s.recoveryChange(t, 5, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.NoError(t, h.StageSavesRecovery(ctx, &jobs[0], 5, nil))
	require.NoError(t, s.recoveryChange(t, 6, "inactive"))
	require.NoError(t, s.recoveryChange(t, 7, "active"))
	jobs, err = h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.NoError(t, h.LoadSavesRecovery(ctx, &jobs[0]))
	require.Zero(t, jobs[0].Shadow.Through)
	require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 8, []saves.Frame{streamFrame(s.owner, 2, streamKey)}))
	s.records(t, s.owner, streamKey)
}

func TestSavesRecoveryDelayedSync(t *testing.T) {
	for _, phase := range []string{"verify", "apply"} {
		t.Run(phase, func(t *testing.T) {
			s := newRecoveryFixture(t)
			h, ctx := s.in.Handler, t.Context()
			require.NoError(t, s.recoveryChange(t, 1, "recover"))
			jobs, err := h.PendingSavesRecovery(ctx)
			require.NoError(t, err)
			require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 2, []saves.Frame{streamFrame(s.owner, 1, streamKey)}))
			p, err := h.SavesProgress(ctx, s.owner)
			require.NoError(t, err)
			require.True(t, p.Status().Visible)
			c := saves.Consumer{Verify: func(context.Context, string) (SavesGrantWork, string, error) {
				if phase == "verify" {
					return s.owner, "", saves.ErrScopeRetry
				}
				_, err := s.db.Exec(`UPDATE saves_authorizations SET checked_at=now()-interval '1 day' WHERE owner_did=$1`, savesOwnerDID)
				require.NoError(t, err)
				return s.owner, "com.atproto.personalspace.policy", nil
			}, Apply: h.ApplySavesChange, Alert: func() { t.Error("sync stopped stream") }}
			_, err = c.Process(ctx, "archive-a", saves.Frame{Cursor: 2, Operation: "sync", Writer: savesOwnerDID, Space: discoverySpaceURI})
			require.NoError(t, err)
			s.progress(t, 2)
			var hidden bool
			require.NoError(t, s.db.QueryRow(`SELECT hidden FROM saves_stream_recovery WHERE owner_did=$1 AND pending AND gap AND target=2`, savesOwnerDID).Scan(&hidden))
			require.True(t, hidden)
		})
	}
}

func TestSavesRecoveryLegacyRejections(t *testing.T) {
	db := testkit.DB(t)
	testkit.MigrateDownTo(t, db, 139)
	s := streamFixtureOn(t, db)
	h, ctx := s.in.Handler, t.Context()
	_, err := db.ExecContext(ctx, `INSERT INTO saves_stream_issues SELECT owner_did,origin,incarnation,generation,'conflict',1 FROM saves_catalogue WHERE owner_did=$1`, savesOwnerDID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE saves_stream_checkpoints SET cursor=1`)
	require.NoError(t, err)
	testkit.MigrateUp(t, db)
	_, err = db.ExecContext(ctx, `UPDATE saves_archive_admissions SET backfill_verified=true`)
	require.NoError(t, err)
	old := streamFrame(s.owner, 1, streamKey)
	old.Operation = "update"
	for _, seq := range []uint64{2, 3} {
		require.NoError(t, s.recoveryChange(t, seq, "active"))
		jobs, err := h.PendingSavesRecovery(ctx)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], seq+1, []saves.Frame{old}))
		p, err := h.SavesProgress(ctx, s.owner)
		require.NoError(t, err)
		require.Equal(t, uint64(1), p.Rejected)
	}
	s.process(t, s.owner, streamFrame(s.owner, 4, streamKey), "conflict")
	p, err := h.SavesProgress(ctx, s.owner)
	require.NoError(t, err)
	require.Equal(t, uint64(2), p.Rejected)
}

func TestSavesRecoveryDeletedCandidates(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	live := streamFrame(s.owner, 1, streamKey)
	live.Operation = "update"
	s.process(t, s.owner, live, "conflict")
	frames := []saves.Frame{streamFrame(s.owner, 2, streamKey), streamFrame(s.owner, 3, streamOther)}
	for _, f := range frames {
		f.Cursor += 2
		f.Operation, f.CID, f.Record = "delete", "", nil
		s.process(t, s.owner, f, "")
		frames = append(frames, f)
	}
	for _, seq := range []uint64{6, 7} {
		require.NoError(t, s.recoveryChange(t, seq, "active"))
		jobs, err := h.PendingSavesRecovery(ctx)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		staged := jobs[0]
		require.NoError(t, h.StageSavesRecovery(ctx, &staged, 3, frames[:2]))
		require.NoError(t, h.LoadSavesRecovery(ctx, &jobs[0]))
		require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], seq+1, frames[2:]))
		s.records(t, s.owner)
		p, err := h.SavesProgress(ctx, s.owner)
		require.NoError(t, err)
		require.Equal(t, uint64(2), p.Rejected)
		var rejected uint64
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT max(seq) FROM saves_stream_rejections`).Scan(&rejected))
		require.Equal(t, uint64(2), rejected, "the control create predates its delete")
	}
	require.NoError(t, s.recoveryChange(t, 8, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.NoError(t, h.LoadSavesRecovery(ctx, &jobs[0]))
	require.Empty(t, jobs[0].Shadow.Candidates)
	require.Empty(t, jobs[0].Shadow.Retired)
	require.Empty(t, jobs[0].Shadow.Issues)
}

func TestSavesRecoveryDisjointConflicts(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	live := streamFrame(s.owner, 1, streamKey)
	live.Operation = "update"
	s.process(t, s.owner, live, "conflict")
	replay := streamFrame(s.owner, 2, streamOther)
	replay.Operation = "update"
	for _, seq := range []uint64{2, 3} {
		require.NoError(t, s.recoveryChange(t, seq, "recover"))
		jobs, err := h.PendingSavesRecovery(ctx)
		require.NoError(t, err)
		require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], seq+1, []saves.Frame{replay}))
		p, err := h.SavesProgress(ctx, s.owner)
		require.NoError(t, err)
		require.Equal(t, uint64(2), p.Rejected)
	}
}

func TestSavesRecoveryLiveChronology(t *testing.T) {
	for _, tc := range []struct {
		name, cid string
		deleted   bool
		retired   uint64
	}{
		{"deleted-conflict", "different", true, 2},
		{"deleted-match", streamCID, true, 2},
		{"conflict", "different", false, 3},
		{"match", streamCID, false, 0},
	} {
		for _, order := range []string{"stage-first", "live-first", "stage-first-compacted", "live-first-compacted"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				s := newRecoveryFixture(t)
				h, ctx := s.in.Handler, t.Context()
				require.NoError(t, s.recoveryChange(t, 1, "recover"))
				require.NoError(t, s.recoveryChange(t, 2, "recover"))
				prefix := []saves.Frame{streamFrame(s.owner, 1, streamKey)}
				if tc.deleted {
					del := streamFrame(s.owner, 2, streamKey)
					del.Operation, del.CID, del.Record = "delete", "", nil
					prefix = append(prefix, del)
				}
				live := streamFrame(s.owner, 3, streamKey)
				live.CID = tc.cid
				stageFirst := order == "stage-first" || order == "stage-first-compacted"
				if !stageFirst {
					s.process(t, s.owner, live, "")
				}
				jobs, err := h.PendingSavesRecovery(ctx)
				require.NoError(t, err)
				require.NoError(t, h.StageSavesRecovery(ctx, &jobs[0], 2, prefix))
				if stageFirst {
					s.process(t, s.owner, live, "")
				}
				tail := []saves.Frame{live}
				compacted := order == "stage-first-compacted" || order == "live-first-compacted"
				if compacted {
					require.NoError(t, s.recoveryChange(t, 4, "sync"))
					tail = []saves.Frame{{Cursor: 4, Operation: "sync", Writer: savesOwnerDID, Space: discoverySpaceURI}}
				}
				jobs, err = h.PendingSavesRecovery(ctx)
				require.NoError(t, err)
				require.NoError(t, h.LoadSavesRecovery(ctx, &jobs[0]))
				require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], jobs[0].Through+1, tail))
				var retired, count, rejected uint64
				require.NoError(t, s.db.QueryRowContext(ctx, `SELECT coalesce(retired_seq,0) FROM saves_record_keys WHERE rkey=$1`, streamKey).Scan(&retired))
				require.NoError(t, s.db.QueryRowContext(ctx, `SELECT count(*),coalesce(min(seq),0) FROM saves_stream_rejections`).Scan(&count, &rejected))
				if tc.retired == 0 && !compacted {
					s.records(t, s.owner, streamKey)
				} else {
					s.records(t, s.owner)
				}
				if tc.retired == 0 {
					require.Zero(t, count)
					s.process(t, s.owner, streamFrame(s.owner, 5, streamKey), "")
					var accepted uint64
					require.NoError(t, s.db.QueryRowContext(ctx, `SELECT accepted_seq FROM saves_record_keys WHERE rkey=$1`, streamKey).Scan(&accepted))
					require.Equal(t, uint64(1), accepted)
				} else {
					require.Equal(t, []uint64{tc.retired, 1, 3}, []uint64{retired, count, rejected})
				}
			})
		}
	}
}

func TestSavesRecoveryRetiredLive(t *testing.T) {
	for _, order := range []string{"stage-first", "delete-first"} {
		t.Run(order, func(t *testing.T) {
			s := newRecoveryFixture(t)
			h, ctx := s.in.Handler, t.Context()
			require.NoError(t, s.recoveryChange(t, 2, "recover"))
			live := streamFrame(s.owner, 3, streamKey)
			live.CID = "different"
			s.process(t, s.owner, live, "")
			require.NoError(t, s.recoveryChange(t, 4, "sync"))
			del := streamFrame(s.owner, 2, streamKey)
			del.Operation, del.CID, del.Record = "delete", "", nil
			stage := func() {
				jobs, err := h.PendingSavesRecovery(ctx)
				require.NoError(t, err)
				require.NoError(t, h.StageSavesRecovery(ctx, &jobs[0], 4, []saves.Frame{
					streamFrame(s.owner, 1, streamKey), del,
					{Cursor: 4, Operation: "sync", Writer: savesOwnerDID, Space: discoverySpaceURI},
				}))
			}
			if order == "stage-first" {
				stage()
			}
			live.Cursor = 5
			s.process(t, s.owner, live, "")
			remove := del
			remove.Cursor = 6
			s.process(t, s.owner, remove, "")
			if order == "delete-first" {
				stage()
			}
			jobs, err := h.PendingSavesRecovery(ctx)
			require.NoError(t, err)
			require.NoError(t, h.LoadSavesRecovery(ctx, &jobs[0]))
			require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 7, []saves.Frame{live, remove}))
			s.records(t, s.owner)
			var seqs string
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT array_agg(seq ORDER BY seq)::text FROM saves_stream_rejections WHERE code='conflict'`).Scan(&seqs))
			require.Equal(t, "{3,5}", seqs)
			var shadow []byte
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT shadow FROM saves_stream_recovery JOIN saves_record_keys USING(owner_did,origin,incarnation,generation)
 WHERE rkey=$1 AND retired AND cid IS NULL AND inherited_cid IS NULL`, streamKey).Scan(&shadow))
			require.NotContains(t, string(shadow), live.CID)
			require.NotContains(t, string(shadow), streamSubject)
		})
	}
}

func TestSavesRecoveryLargeDistinct(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	const n = 30000
	t.Logf("publishing %d distinct keys", n)
	require.NoError(t, s.recoveryChange(t, n, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	frames := make([]saves.Frame, n)
	for i := range frames {
		seq := uint64(i + 1)
		frames[i] = streamFrame(s.owner, seq, syntax.NewTIDFromInteger(seq).String())
	}
	attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	require.NoError(t, h.CompleteSavesRecovery(attempt, jobs[0], n+1, frames))
	var count int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT count(DISTINCT accepted_seq) FROM saves_record_keys JOIN saves_records USING(rkey)`).Scan(&count))
	require.Equal(t, n, count)
}

func TestSavesRecoveryCompactedCreateThenDelete(t *testing.T) {
	for _, tc := range []struct {
		name, cid     string
		want, retired uint64
	}{{"conflict", "different", 1, 3}, {"matching", streamCID, 0, 4}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRecoveryFixture(t)
			h, ctx := s.in.Handler, t.Context()
			s.process(t, s.owner, streamFrame(s.owner, 1, streamKey), "")
			require.NoError(t, s.recoveryChange(t, 2, "sync"))
			require.NoError(t, s.recoveryChange(t, 3, "recover"))
			require.NoError(t, s.recoveryChange(t, 4, "recover"))
			create := streamFrame(s.owner, 3, streamKey)
			create.CID = tc.cid
			del := streamFrame(s.owner, 4, streamKey)
			del.Operation, del.CID, del.Record = "delete", "", nil
			for _, seq := range []uint64{4, 5} {
				if seq == 5 {
					require.NoError(t, s.recoveryChange(t, seq, "active"))
				}
				jobs, err := h.PendingSavesRecovery(ctx)
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				staged := jobs[0]
				require.NoError(t, h.StageSavesRecovery(ctx, &staged, 2, nil))
				require.NoError(t, h.StageSavesRecovery(ctx, &staged, 3, []saves.Frame{create}))
				require.NoError(t, h.LoadSavesRecovery(ctx, &jobs[0]))
				require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], seq+1, []saves.Frame{del}))
				s.records(t, s.owner)
				p, err := h.SavesProgress(ctx, s.owner)
				require.NoError(t, err)
				require.Equal(t, tc.want, p.Rejected)
				var retired uint64
				require.NoError(t, s.db.QueryRowContext(ctx, `SELECT retired_seq FROM saves_record_keys WHERE retired AND cid IS NULL AND rkey=$1`, streamKey).Scan(&retired))
				require.Equal(t, tc.retired, retired)
				var shadow []byte
				require.NoError(t, s.db.QueryRowContext(ctx, `SELECT shadow FROM saves_stream_recovery WHERE owner_did=$1`, savesOwnerDID).Scan(&shadow))
				require.NotContains(t, string(shadow), tc.cid)
				require.NotContains(t, string(shadow), streamSubject)
			}
		})
	}
}

func TestSavesRecoveryCompaction(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	s.process(t, s.owner, streamFrame(s.owner, 1, streamKey), "")
	require.NoError(t, s.recoveryChange(t, 2, "sync"))
	b := streamFrame(s.owner, 3, streamKey)
	b.CID = "different"
	s.process(t, s.owner, b, "conflict")
	for _, seq := range []uint64{4, 5} {
		require.NoError(t, s.recoveryChange(t, seq, "active"))
		jobs, err := h.PendingSavesRecovery(ctx)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], seq+1, []saves.Frame{b}))
		s.records(t, s.owner)
		p, err := h.SavesProgress(ctx, s.owner)
		require.NoError(t, err)
		require.Equal(t, uint64(1), p.Status().Rejected)
	}
}

func TestSavesRecoveryConflicts(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	a := streamFrame(s.owner, 1, streamKey)
	b := streamFrame(s.owner, 2, streamKey)
	b.Operation = "update"
	c := streamFrame(s.owner, 3, streamOther)
	d := streamFrame(s.owner, 4, streamOther)
	d.CID = "different"
	e := streamFrame(s.owner, 5, streamOther)
	e.Operation, e.CID, e.Record = "delete", "", nil
	frames := []saves.Frame{a, b, c, d, e}
	for i, f := range frames {
		issue := ""
		if i == 1 || i == 3 {
			issue = "conflict"
		}
		s.process(t, s.owner, f, issue)
		if i == 1 {
			require.NoError(t, h.ScheduleSavesRecovery(ctx))
			jobs, err := h.PendingSavesRecovery(ctx)
			require.NoError(t, err)
			for _, job := range jobs {
				if job.Work == s.owner {
					require.NoError(t, h.CompleteSavesRecovery(ctx, job, 3, frames[:2]))
				}
			}
			p, err := h.SavesProgress(ctx, s.owner)
			require.NoError(t, err)
			require.Equal(t, uint64(1), p.Rejected)
		}
	}
	for _, seq := range []uint64{6, 7} {
		require.NoError(t, s.recoveryChange(t, seq, "recover"))
		jobs, err := h.PendingSavesRecovery(ctx)
		require.NoError(t, err)
		for _, job := range jobs {
			if job.Work == s.owner {
				require.NoError(t, h.CompleteSavesRecovery(ctx, job, seq+1, frames))
			}
		}
		p, err := h.SavesProgress(ctx, s.owner)
		require.NoError(t, err)
		require.Equal(t, uint64(2), p.Rejected)
	}
	_, err := s.db.Exec(`SELECT saves_replace_verified_archive($1,'archive-a','archive-b')`, savesOrigin)
	require.NoError(t, err)
	require.NoError(t, h.ScheduleSavesRecovery(ctx))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	for _, j := range jobs {
		if j.Work == s.owner {
			require.Error(t, h.CompleteSavesRecovery(ctx, j, 1, nil))
			_, err = s.db.Exec(`UPDATE saves_archive_admissions SET backfill_verified=true WHERE archive_id='archive-b'`)
			require.NoError(t, err)
			require.NoError(t, h.CompleteSavesRecovery(ctx, j, 1, nil))
		}
	}
	issue, err := h.ApplySavesChange(ctx, "archive-b", s.owner, saves.Change{Operation: "create", Cursor: 1, Writer: a.Writer, Space: a.Space, Key: a.Key, Collection: a.Collection, CID: a.CID, Subject: streamSubject, SavedAt: time.Now()})
	require.NoError(t, err)
	require.Equal(t, "conflict", issue)
	for i, op := range []string{"create", "create", "delete", "delete"} {
		seq := uint64(i + 1)
		f := streamFrame(s.owner, seq, streamKey)
		if op == "delete" {
			f.Operation, f.CID, f.Record = op, "", nil
		}
		if i > 0 {
			_, err = h.ApplySavesChange(ctx, "archive-b", s.owner, saves.Change{Operation: op, Cursor: seq, Writer: f.Writer, Space: f.Space, Key: f.Key, Collection: f.Collection, CID: f.CID, Subject: streamSubject, SavedAt: time.Now()})
			require.NoError(t, err)
		}
		_, err = s.db.Exec(`UPDATE saves_stream_recovery SET retry_at=now()`)
		require.NoError(t, err)
		require.NoError(t, h.ScheduleSavesRecovery(ctx))
		jobs, err = h.PendingSavesRecovery(ctx)
		require.NoError(t, err)
		for _, job := range jobs {
			if job.Work == s.owner {
				require.NoError(t, h.LoadSavesRecovery(ctx, &job))
				require.NoError(t, h.StageSavesRecovery(ctx, &job, seq, []saves.Frame{f}))
				require.NoError(t, h.CompleteSavesRecovery(ctx, job, seq+1, nil))
			}
		}
		p, err := h.SavesProgress(ctx, s.owner)
		require.NoError(t, err)
		require.Equal(t, min(seq, 2), p.Rejected)
		if op == "delete" {
			require.Equal(t, "ready", p.Status().State)
		} else {
			require.Equal(t, "delayed", p.Status().State)
			require.Equal(t, "partial", p.Status().Reason)
		}
	}
}

func TestSavesRecoveryLifecycleSchedule(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	_, err := s.db.Exec(`CREATE FUNCTION pause_schedule() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(412); RETURN NEW; END $$;
	CREATE TRIGGER pause_schedule BEFORE INSERT ON saves_stream_recovery FOR EACH ROW EXECUTE FUNCTION pause_schedule()`)
	require.NoError(t, err)
	tx, err := s.db.Begin()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`SELECT pg_advisory_xact_lock(412)`)
	require.NoError(t, err)
	done := make(chan error, 2)
	go func() { done <- h.ScheduleSavesRecovery(ctx) }()
	wait := func(n int) {
		require.Eventually(t, func() bool {
			var count int
			return s.db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&count) == nil && count == n
		}, time.Second, 10*time.Millisecond)
	}
	wait(1)
	go func() { done <- s.recoveryChange(t, 1, "identity") }()
	wait(2)
	require.NoError(t, tx.Rollback())
	first, second := <-done, <-done
	require.NoError(t, first)
	require.NoError(t, second)
	s.progress(t, 1)
}

func TestSavesRecoveryLookupFailure(t *testing.T) {
	s := newStreamFixture(t)
	h, ctx := s.in.Handler, t.Context()
	require.NoError(t, h.ScheduleSavesRecovery(ctx))
	_, err := s.db.Exec(`ALTER TABLE saves_authorizations RENAME TO original_auth; CREATE FUNCTION broken_auth(text) RETURNS boolean LANGUAGE plpgsql VOLATILE AS $$ BEGIN IF $1='` + savesOwnerDID + `' THEN RAISE EXCEPTION 'lookup failed'; END IF; RETURN true; END $$; CREATE VIEW saves_authorizations AS SELECT * FROM original_auth WHERE broken_auth(owner_did)`)
	require.NoError(t, err)
	_, err = h.SavesStreamWork(ctx, discoverySpaceURI)
	require.ErrorIs(t, err, spaces.ErrUnavailable)
	_, err = h.SavesProgress(ctx, s.owner)
	require.ErrorIs(t, err, spaces.ErrUnavailable)
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, s.peer, jobs[0].Work)
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT attempts FROM saves_stream_recovery WHERE owner_did=$1`, savesOwnerDID).Scan(&n))
	require.Equal(t, 1, n)
}

func TestSavesRecoveryPeerDuringFold(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	require.NoError(t, s.recoveryChange(t, 1, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	tx, err := s.db.Begin()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`LOCK saves_record_keys IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		done <- h.CompleteSavesRecovery(ctx, jobs[0], 2, []saves.Frame{streamFrame(s.owner, 1, streamKey)})
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		return s.db.QueryRow(`SELECT EXISTS(SELECT FROM pg_locks WHERE relation='saves_record_keys'::regclass AND NOT granted)`).Scan(&waiting) == nil && waiting
	}, time.Second, 10*time.Millisecond)
	peer, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err = h.ApplySavesChange(peer, "archive-a", s.peer, saves.Change{Operation: "inactive", Cursor: 2, Writer: s.peer.OwnerDID.String(), Space: saves.SpaceURI(s.peer.OwnerDID)})
	require.NoError(t, tx.Rollback())
	require.NoError(t, <-done)
	require.NoError(t, err)
}

func TestSavesRecoveryPaused(t *testing.T) {
	s := newStreamFixture(t)
	h, ctx := s.in.Handler, t.Context()
	_, err := s.db.Exec(`UPDATE saves_authorizations SET checked_at=now()-interval '1 day' WHERE owner_did=$1`, savesOwnerDID)
	require.NoError(t, err)
	c := saves.Consumer{Verify: func(ctx context.Context, space string) (SavesGrantWork, string, error) {
		w, err := h.SavesStreamWork(ctx, space)
		return w, "com.atproto.personalspace.policy", err
	}, Apply: h.ApplySavesChange, Alert: func() { t.Error("paused owner stopped peers") }}
	_, err = c.Process(ctx, "archive-a", streamFrame(s.owner, 1, streamKey))
	require.NoError(t, err)
	s.records(t, s.owner)
	s.progress(t, 1)
	_, err = c.Process(ctx, "archive-a", streamFrame(s.peer, 2, streamKey))
	require.NoError(t, err)
	s.records(t, s.peer, streamKey)
	// The check can expire after selection, before dispatch or even after the request.
	err = h.WithSavesGrant(ctx, s.owner, discoveryGetSpaceThrough)
	require.ErrorIs(t, err, saves.ErrScopeRetry)
	s.process(t, s.owner, streamFrame(s.owner, 3, streamKey), "")
	s.records(t, s.owner)
	var target int
	require.NoError(t, s.db.QueryRow(`SELECT target FROM saves_stream_recovery WHERE owner_did=$1`, savesOwnerDID).Scan(&target))
	require.Equal(t, 3, target)
}

func TestSavesRecoveryCapture(t *testing.T) {
	s := newStreamFixture(t)
	h, ctx := s.in.Handler, t.Context()
	tx, err := s.db.Begin()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`LOCK saves_records IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	done := make(chan error, 2)
	go func() {
		_, err := h.ApplySavesChange(ctx, "archive-a", s.owner, saves.Change{Cursor: 1, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "create", Collection: "social.coves.feed.bookmark", Key: streamKey, CID: streamCID, Subject: streamSubject, SavedAt: time.Now()})
		done <- err
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		return s.db.QueryRow(`SELECT EXISTS(SELECT FROM pg_locks WHERE relation='saves_records'::regclass AND NOT granted)`).Scan(&waiting) == nil && waiting
	}, time.Second, 10*time.Millisecond)
	go func() { done <- h.ScheduleSavesRecovery(ctx) }()
	require.Eventually(t, func() bool {
		var started bool
		return s.db.QueryRow(`SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND query LIKE '%INSERT INTO saves_stream_recovery%')`).Scan(&started) == nil && started
	}, time.Second, 10*time.Millisecond)
	require.NoError(t, tx.Rollback())
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	var target int
	require.NoError(t, s.db.QueryRow(`SELECT target FROM saves_stream_recovery WHERE owner_did=$1`, savesOwnerDID).Scan(&target))
	require.Equal(t, 1, target)
	s.process(t, s.owner, streamFrame(s.owner, 2, streamOther), "")
	require.NoError(t, s.db.QueryRow(`SELECT target FROM saves_stream_recovery WHERE owner_did=$1`, savesOwnerDID).Scan(&target))
	require.Equal(t, 2, target)
}
