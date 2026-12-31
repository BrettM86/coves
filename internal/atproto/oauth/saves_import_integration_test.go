//go:build integration

package oauth

import (
	"context"
	"testing"
	"time"

	"Coves/internal/core/saves"
	"Coves/internal/db/postgres/savesindex"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newReauthorizedOwner(t *testing.T) (*streamFixture, SavesGrantWork, func(saves.Frame)) {
	t.Helper()
	s := newRecoveryFixture(t)
	ctx, h := t.Context(), s.in.Handler
	old := streamFrame(s.owner, 1, streamKey)
	s.process(t, s.owner, old, "")
	s.records(t, s.owner, streamKey)
	require.NoError(t, withdrawalConfirm(ctx, s.in))
	_, erasures := withdrawalPending(t, s.in.Private)
	require.Len(t, erasures, 1)
	require.NoError(t, s.in.Private.EraseSaves(ctx, erasures[0]))
	s.records(t, s.owner)

	s.in.f.mu.Lock()
	s.in.f.TokenScope = loginBase + " " + savesNormalizedScope
	s.in.f.mu.Unlock()
	s.web = s.in.finishWeb(t, s.in.beginLogin(t, false))
	fresh, err := h.SavesReadGrant(ctx, s.web.DID, s.web.SessionID)
	require.NoError(t, err)
	require.Greater(t, fresh.Generation, s.owner.Generation)
	require.NoError(t, h.RecordSavesSpace(ctx, fresh, discoverySpaceURI))
	_, p, err := h.SavesReadState(ctx, fresh)
	require.NoError(t, err)
	require.False(t, p.Status().Visible)
	s.process(t, s.peer, streamFrame(s.peer, 2, streamKey), "")
	consumer := saves.Consumer{Lookup: h.SavesLifecycleWork, Verify: func(ctx context.Context, space string) (SavesGrantWork, string, error) {
		work, err := h.SavesStreamWork(ctx, space)
		return work, "com.atproto.personalspace.policy", err
	}, Apply: h.ApplySavesChange, Alert: func() { t.Error("owner stopped shared stream") }}
	return s, fresh, func(frame saves.Frame) {
		t.Helper()
		_, err := consumer.Process(ctx, "archive-a", frame)
		require.NoError(t, err)
		s.progress(t, frame.Cursor)
	}
}

func (s *streamFixture) importJob(t *testing.T, fresh SavesGrantWork) SavesRecovery {
	t.Helper()
	ctx, h := t.Context(), s.in.Handler
	require.NoError(t, h.ScheduleSavesRecovery(ctx))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	for _, j := range jobs {
		if j.Work == fresh {
			return j
		}
	}
	t.Fatal("no fresh import for reauthorized owner after erasure and cooldown")
	return SavesRecovery{}
}

func TestSavesFreshImport(t *testing.T) {
	s, fresh, deliver := newReauthorizedOwner(t)
	ctx, h := t.Context(), s.in.Handler
	require.Eventually(t, func() bool {
		members, err := h.SavesBrokerCatalogue(ctx)
		return err == nil && len(members) == 2
	}, 6*time.Minute, time.Second, "real broker cooldown")

	job := func() SavesRecovery { return s.importJob(t, fresh) }
	first := job()
	old := streamFrame(s.owner, 1, streamKey)
	require.Error(t, h.CompleteSavesRecovery(ctx, first, 3, []saves.Frame{old}), "archive replay cannot publish a fresh library")
	type publisher interface {
		CompleteSavesImport(context.Context, SavesRecovery, []saves.Frame) error
	}
	imports, ok := any(h).(publisher)
	require.True(t, ok, "missing provider-only publication boundary")
	// A create arrives while the provider scan still reports an empty Space.
	deliver(streamFrame(fresh, 3, streamOther))
	require.Error(t, imports.CompleteSavesImport(ctx, first, nil))
	current := streamFrame(fresh, 0, streamOther)
	require.NoError(t, imports.CompleteSavesImport(ctx, job(), []saves.Frame{current}))
	_, p, err := h.SavesReadState(ctx, fresh)
	require.NoError(t, err)
	require.Equal(t, "ready", p.Status().State)
	s.records(t, fresh, streamOther)

	// New sequence numbers defeat cursor deduplication. Neither payload is
	// authoritative for this generation, even after a successful import.
	deliver(streamFrame(s.owner, 4, streamKey))
	removed := streamFrame(s.owner, 5, streamOther)
	removed.Operation, removed.CID, removed.Record = "delete", "", nil
	deliver(removed)
	s.records(t, fresh, streamOther)
	fenced, err := savesindex.Fenced(ctx, s.db, fresh)
	require.NoError(t, err)
	require.True(t, fenced)
	held := job()
	deliver(saves.Frame{Cursor: 6, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "spaceDeleted"})
	_, err = h.SavesReadGrant(ctx, s.web.DID, s.web.SessionID)
	require.Error(t, err)
	_, erasures := withdrawalPending(t, s.in.Private)
	require.Len(t, erasures, 1)
	require.Equal(t, fresh.Generation, erasures[0].Generation)
	require.Error(t, imports.CompleteSavesImport(ctx, held, []saves.Frame{current}))
	peerChange := streamFrame(s.peer, 7, streamOther)
	peer, err := h.SavesStreamWork(ctx, peerChange.Space)
	require.NoError(t, err)
	require.Equal(t, s.peer, peer)
	s.process(t, peer, peerChange, "")
	s.records(t, s.peer, streamKey, streamOther)
}

func TestSavesFreshImportCooldownDeletion(t *testing.T) {
	s, fresh, deliver := newReauthorizedOwner(t)
	deliver(saves.Frame{Cursor: 3, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "spaceDeleted"})
	deliver(streamFrame(s.peer, 4, streamOther))
	s.records(t, s.peer, streamKey, streamOther)
	_, erasures := withdrawalPending(t, s.in.Private)
	require.Len(t, erasures, 1)
	require.Equal(t, fresh.Generation, erasures[0].Generation)
	_, err := s.in.Handler.SavesReadGrant(t.Context(), s.web.DID, s.web.SessionID)
	require.Error(t, err)
}

func TestSavesFreshImportRefresh(t *testing.T) {
	for _, scenario := range []string{"mixed", "future time ages within tolerance", "future time aged CID replacement", "changed CID", "changed CID invalid subject", "reappeared", "reset", "quiet", "failure", "event before failure", "stale publication", "continuation", "interrupted"} {
		t.Run(scenario, func(t *testing.T) {
			s, fresh, deliver := newReauthorizedOwner(t)
			ctx, h := t.Context(), s.in.Handler
			// The real cooldown is covered above; advance only this fixture's broker deadline.
			_, err := s.db.Exec(`UPDATE saves_broker_recovery SET retry_after=now() WHERE owner_did=$1`, savesOwnerDID)
			require.NoError(t, err)
			job := func() SavesRecovery { return s.importJob(t, fresh) }
			current := streamFrame(fresh, 0, streamOther)
			require.NoError(t, h.CompleteSavesImport(ctx, job(), []saves.Frame{current}))
			status := func() saves.SyncStatus {
				t.Helper()
				_, p, err := h.SavesReadState(ctx, fresh)
				require.NoError(t, err)
				return p.Status()
			}
			require.Equal(t, "ready", status().State)
			switch scenario {
			case "future time ages within tolerance", "future time aged CID replacement":
				future := streamFrame(fresh, 0, streamKey)
				future.Record["createdAt"] = "2024-04-04T01:02:03Z"
				require.Equal(t, "future_time", saves.ValidateBookmark(future).Issue)
				for _, seq := range []uint64{3, 4} {
					wantState := "ready"
					if seq == 4 {
						// The payload now validates normally against the advanced observation time.
						future.TimeUS = time.Date(2024, 4, 4, 0, 0, 0, 0, time.UTC).UnixMicro()
						if scenario == "future time aged CID replacement" {
							future.CID = "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"
							wantState = "delayed"
						}
						require.Empty(t, saves.ValidateBookmark(future).Issue, "aged payload is valid; only its key history excludes it")
					}
					deliver(streamFrame(fresh, seq, streamOther))
					if scenario == "future time aged CID replacement" && seq == 4 {
						history, err := h.SavesKeyHistory(ctx, fresh, []saves.Identity{{Key: streamKey, CID: streamCID}})
						require.NoError(t, err)
						require.Equal(t, map[string]bool{streamKey: true}, history, "unchanged original retains its clock rejection while present")
						_, err = h.SavesKeyHistory(ctx, fresh, []saves.Identity{{Key: streamKey, CID: future.CID}})
						assert.ErrorIs(t, err, saves.ErrBookmarkConflict, "new CID conflicts before fresh publication")
					}
					require.NoError(t, h.CompleteSavesImport(ctx, job(), []saves.Frame{current, future}))
					if scenario == "future time aged CID replacement" && seq == 4 {
						_, err := h.SavesKeyHistory(ctx, fresh, []saves.Identity{{Key: streamKey, CID: future.CID}})
						assert.ErrorIs(t, err, saves.ErrBookmarkConflict, "new CID conflicts after fresh publication")
					}
					got := status()
					require.Equal(t, wantState, got.State, "scan after stream sequence %d", seq)
					require.Equal(t, "partial", got.Reason)
					require.Equal(t, uint64(1), got.Rejected)
					require.True(t, got.Visible)
					require.False(t, got.Retryable)
					s.records(t, fresh, streamOther)
				}
				deliver(streamFrame(fresh, 5, streamOther))
				require.NoError(t, h.CompleteSavesImport(ctx, job(), []saves.Frame{current}))
				require.Equal(t, "ready", status().State)
				require.Empty(t, status().Reason)
				require.Zero(t, status().Rejected, "removing the rejected record clears its current issue")
				s.records(t, fresh, streamOther)
			case "quiet":
				// Refresh just became due between minute sweeps, without a gap or failure.
				_, err := s.db.Exec(`UPDATE saves_stream_recovery SET retry_at=now()-interval '5 seconds' WHERE owner_did=$1`, savesOwnerDID)
				require.NoError(t, err)
				require.Equal(t, "ready", status().State)
				_ = job()
			case "reset":
				deliver(saves.Frame{Cursor: 3, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "sync"})
				deliver(streamFrame(s.peer, 4, streamOther))
				s.records(t, s.peer, streamKey, streamOther)
				require.False(t, status().Visible)
				require.NoError(t, h.CompleteSavesImport(ctx, job(), nil))
				require.Equal(t, "ready", status().State)
				s.records(t, fresh)
			case "failure", "event before failure", "stale publication":
				deliver(streamFrame(fresh, 3, streamOther))
				j := job()
				if scenario != "failure" {
					deliver(streamFrame(fresh, 4, streamKey))
				}
				if scenario == "stale publication" {
					cause := h.CompleteSavesImport(ctx, j, []saves.Frame{current})
					require.Error(t, cause)
					require.NoError(t, h.RetrySavesRecovery(ctx, j, cause))
					next := job()
					require.Equal(t, uint64(4), next.Through)
					require.Zero(t, next.attempts)
					return
				}
				require.NoError(t, h.RetrySavesRecovery(ctx, j, context.DeadlineExceeded))
				if scenario == "failure" {
					deliver(streamFrame(fresh, 4, streamKey))
				}
				var target uint64
				var backedOff bool
				require.NoError(t, s.db.QueryRow(`SELECT target, pending AND attempts=1 AND retry_at>now() FROM saves_stream_recovery WHERE owner_did=$1`, savesOwnerDID).Scan(&target, &backedOff))
				require.Equal(t, uint64(4), target)
				require.True(t, backedOff)
			case "continuation", "interrupted":
				deliver(streamFrame(fresh, 3, streamOther))
				j := job()
				// A long-running scan may contain old frames even when the worker is healthy.
				keys := map[string]string{streamOther: streamCID}
				j.Inventory = saves.InventoryProgress{Provider: "https://provider.test", Second: true, First: keys, Cursor: "next", Matched: keys, Records: []saves.Frame{current}}
				require.NoError(t, h.RetrySavesRecovery(ctx, j, saves.ErrWaiting))
				// During downtime the provider may delete a scanned key before its event arrives.
				idle := 3
				if scenario == "interrupted" {
					idle = 600
				}
				_, err := s.db.Exec(`UPDATE saves_stream_recovery SET retry_at=now()-make_interval(secs=>$2) WHERE owner_did=$1`, savesOwnerDID, idle)
				require.NoError(t, err)
				resumed := job()
				require.NoError(t, h.LoadSavesRecovery(ctx, &resumed))
				if scenario == "interrupted" {
					require.Empty(t, resumed.Inventory, "restart both passes after an idle worker loses freshness")
					return
				}
				require.Equal(t, j.Inventory, resumed.Inventory)
				deliver(streamFrame(fresh, 4, streamKey))
				next := job()
				require.Equal(t, uint64(4), next.Through)
				require.NoError(t, h.LoadSavesRecovery(ctx, &next))
				require.Empty(t, next.Inventory)
			default:
				valid := streamFrame(fresh, 0, streamKey)
				frames := []saves.Frame{valid, current}
				want := uint64(1)
				switch scenario {
				case "mixed":
					bad := streamFrame(fresh, 0, "3l2rf77f6ww24")
					bad.Record["subject"] = "invalid"
					future := streamFrame(fresh, 0, "3l2rf77f6ww25")
					future.Record["createdAt"] = "2099-01-01T00:00:00Z"
					frames, want = []saves.Frame{bad, valid, future}, 2
				case "changed CID":
					frames[1].CID = "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"
					frames[1].Record["createdAt"] = "2024-04-03T01:02:03Z"
				case "changed CID invalid subject":
					// This key was valid in the published snapshot before its CID changed.
					frames[1].CID = "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"
					frames[1].Record["subject"] = "invalid"
				case "reappeared":
					deliver(streamFrame(fresh, 3, streamKey))
					require.NoError(t, h.CompleteSavesImport(ctx, job(), []saves.Frame{valid}))
				}
				for _, seq := range []uint64{4, 5} {
					deliver(streamFrame(fresh, seq, streamKey))
					require.NoError(t, h.CompleteSavesImport(ctx, job(), frames))
					s.records(t, fresh, streamKey)
					got := status()
					require.True(t, got.Visible)
					require.Equal(t, "partial", got.Reason)
					require.Equal(t, want, got.Rejected)
					if scenario == "mixed" {
						require.Equal(t, "ready", got.State)
						require.False(t, got.Retryable)
					} else {
						require.Equal(t, "delayed", got.State)
					}
				}
				deliver(streamFrame(fresh, 6, streamKey))
				require.NoError(t, h.CompleteSavesImport(ctx, job(), []saves.Frame{valid}))
				require.Equal(t, "ready", status().State, "only current snapshot issues count")
				if scenario == "changed CID invalid subject" {
					require.Empty(t, status().Reason)
					require.Zero(t, status().Rejected)
					s.records(t, fresh, streamKey)
				}
				if scenario == "mixed" {
					_, err := h.SavesKeyHistory(ctx, fresh, []saves.Identity{{Key: "3l2rf77f6ww25", CID: streamCID}})
					require.ErrorIs(t, err, saves.ErrBookmarkConflict, "confirmed deletion retires even a clock-rejected key")
				}
			}
		})
	}
}
