//go:build integration

package oauth

import (
	"context"
	"strings"
	"testing"
	"time"

	"Coves/internal/core/saves"
	"Coves/internal/db/migrations"
	"Coves/internal/db/postgres/savesindex"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivateStreamUpgrade(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	require.NoError(t, s.in.Private.DisconnectSavesEnrollment(ctx, s.owner.OwnerDID, s.owner.Origin, s.owner.Incarnation, s.owner.Generation))
	_, err := s.db.Exec(`UPDATE saves_broker_recovery SET retry_after=clock_timestamp()-interval '1 hour'`)
	require.NoError(t, err)
	_, err = s.in.Private.CleanupExpiredSavesAuthorizations(ctx, time.Hour)
	require.NoError(t, err)
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT count(*) FROM saves_broker_recovery`).Scan(&n))
	require.Zero(t, n)
	// Exercise the actual Up in an isolated namespace over pre-139 state.
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`CREATE SCHEMA upgrade; SET LOCAL search_path=upgrade,public; CREATE TABLE saves_broker_recovery (LIKE public.saves_broker_recovery INCLUDING ALL)`)
	require.NoError(t, err)
	source, err := migrations.FS.ReadFile("139_saves_stream.sql")
	require.NoError(t, err)
	up, _, _ := strings.Cut(string(source), "-- +goose Down")
	_, err = tx.Exec(up)
	require.NoError(t, err)
	fenced, err := savesindex.Fenced(ctx, tx, s.owner)
	require.NoError(t, err)
	require.True(t, fenced)
}

func TestPrivateStreamUpgradeLegacyRecovery(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	for _, inactive := range []bool{false, true} {
		name := "active"
		if inactive {
			name = "inactive"
		}
		t.Run(name, func(t *testing.T) {
			tx, err := s.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			// Clone only the migration's tables, without catalogue foreign keys.
			// Rollback removes this namespace and leaves the live fixture intact.
			_, err = tx.ExecContext(ctx, `CREATE SCHEMA upgrade;
				SET LOCAL search_path=upgrade,public;
				CREATE TABLE saves_stream_recovery (LIKE public.saves_stream_recovery INCLUDING ALL);
				ALTER TABLE saves_stream_recovery DROP COLUMN verified_issues;
				CREATE TABLE saves_record_keys (LIKE public.saves_record_keys INCLUDING ALL);
				ALTER TABLE saves_record_keys DROP COLUMN import_rejected_cid`)
			require.NoError(t, err)
			job := SavesRecovery{Work: s.owner, Archive: "archive-a", Through: 17}
			sealed, err := s.in.Private.seal(saves.InventoryProgress{
				Cursor: "legacy-next-page", Matched: map[string]string{streamKey: streamCID},
			}, job.inventoryContext())
			require.NoError(t, err)
			// Pre-144 shadows cannot prove current malformed-key membership.
			// Keep the old wire shape: serializing today's Shadow adds Malformed.
			legacyShadow := []byte(`{"Through":9,"Inactive":false,"Private":{"3l2rf77f6ww22":"legacy-cid"},"Keys":{},"Issues":{"8":"invalid_record"},"Candidates":{},"Retired":{}}`)
			_, err = tx.ExecContext(ctx, `INSERT INTO saves_stream_recovery
				(owner_did,origin,incarnation,generation,archive_id,target,inactive,
				 staged,shadow,sealed_inventory,pending,retry_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,9,$8,$9,true,now()+interval '1 hour')`,
				s.owner.OwnerDID.String(), s.owner.Origin, s.owner.Incarnation, s.owner.Generation,
				job.Archive, job.Through, inactive, legacyShadow, sealed)
			require.NoError(t, err)
			source, err := migrations.FS.ReadFile("144_saves_resolved_issues.sql")
			require.NoError(t, err)
			up, _, _ := strings.Cut(string(source), "-- +goose Down")
			_, err = tx.ExecContext(ctx, up)
			require.NoError(t, err)

			var target, staged uint64
			var pending, retainedInactive bool
			var shadow, inventory []byte
			require.NoError(t, tx.QueryRowContext(ctx, `SELECT target,staged,shadow,sealed_inventory,
				pending,inactive FROM saves_stream_recovery`).Scan(
				&target, &staged, &shadow, &inventory, &pending, &retainedInactive))
			assert.Equal(t, job.Through, target, "the captured archive boundary survives upgrade")
			assert.Equal(t, inactive, retainedInactive, "upgrade must not reactivate an inactive account")
			assert.True(t, pending, "legacy recovery must be queued for replay")
			assert.Zero(t, staged, "replay must restart from the beginning, not the legacy staged cursor")
			assert.Nil(t, shadow, "the old shadow lacks malformed-key evidence and cannot be reused")
			assert.Nil(t, inventory, "the sealed inventory continuation belongs to the discarded prefix")
		})
	}
}

func TestPrivateStreamCoverage(t *testing.T) {
	s := newStreamFixture(t)
	h := newSavesCycleInstance(t, s.in.f, s.db).Handler
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	complete, err := h.CheckSavesGrantCoverage(ctx)
	require.NoError(t, err, "an exhausted budget is not a failed grant")
	require.False(t, complete)
	cancel()
	complete, err = h.CheckSavesGrantCoverage(ctx)
	require.Error(t, err)
	require.False(t, complete, "failed listing cannot open startup")
	complete, err = h.CheckSavesGrantCoverage(t.Context())
	require.Error(t, err, "peer provider cannot refresh")
	require.True(t, complete)
	_, err = h.SavesStreamWork(t.Context(), discoverySpaceURI)
	require.NoError(t, err)
}

func TestPrivateStreamCoverageObsoleteConsent(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	_, err := s.db.ExecContext(ctx, `UPDATE saves_authorizations SET consent_version='previous' WHERE owner_did=$1`, s.peer.OwnerDID)
	require.NoError(t, err)
	h := newSavesCycleInstance(t, s.in.f, s.db).Handler
	complete, err := h.CheckSavesGrantCoverage(ctx)
	require.True(t, complete, "obsolete consent must not block the current owner")
	require.NoError(t, err)
	_, err = h.SavesStreamWork(ctx, discoverySpaceURI)
	require.NoError(t, err)
	_, err = h.SavesStreamWork(ctx, saves.SpaceURI(s.peer.OwnerDID))
	require.ErrorIs(t, err, ErrSavesNotAuthorized)
}

func TestPrivateStreamCoverageCoordination(t *testing.T) {
	s := newStreamFixture(t)
	restart := newSavesCycleInstance(t, s.in.f, s.db)
	require.NoError(t, restart.Ordinary.coordination.Close())
	h := restart.Handler
	complete, err := h.CheckSavesGrantCoverage(t.Context())
	require.Error(t, err)
	require.False(t, complete)
	h.store = s.in.Handler.store
	complete, err = h.CheckSavesGrantCoverage(t.Context())
	require.Error(t, err, "peer provider cannot refresh")
	require.True(t, complete)
	_, err = h.SavesStreamWork(t.Context(), discoverySpaceURI)
	require.NoError(t, err)
}

type oneCheckCycle struct {
	*PostgresOAuthStore
	used   bool
	before func()
}

func (s *oneCheckCycle) withSessionOperation(ctx context.Context, did syntax.DID, id string, fn func(context.Context) error) error {
	if s.used {
		return errCheckBudget
	}
	s.used = true
	if s.before != nil {
		s.before()
	}
	return s.PostgresOAuthStore.withSessionOperation(ctx, did, id, fn)
}

func TestPrivateStreamCoverageLostGrant(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	h := s.in.Handler
	s.provider.rejectNextRefresh()
	_, err := s.db.ExecContext(ctx, `UPDATE saves_authorizations SET checked_at=now()-interval '31 minutes' WHERE owner_did=$1`, s.peer.OwnerDID)
	require.NoError(t, err)
	require.ErrorIs(t, h.CheckDueSavesGrants(ctx), ErrRefreshRejected)
	var lost time.Time
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT lost_at FROM saves_authorizations WHERE owner_did=$1`, s.peer.OwnerDID).Scan(&lost))
	_, err = s.db.ExecContext(ctx, `UPDATE saves_authorizations SET checked_at=now()-interval '45 minutes' WHERE owner_did=$1`, s.peer.OwnerDID)
	require.NoError(t, err)
	for range 2 {
		_, err = s.db.ExecContext(ctx, `UPDATE saves_authorizations SET checked_at=now()-interval '31 minutes' WHERE owner_did=$1`, s.owner.OwnerDID)
		require.NoError(t, err)
		h.store = &oneCheckCycle{PostgresOAuthStore: s.in.Ordinary}
		require.NoError(t, h.CheckDueSavesGrants(ctx))
		var refreshed bool
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT checked_at>now()-interval '1 minute' FROM saves_authorizations WHERE owner_did=$1`, s.owner.OwnerDID).Scan(&refreshed))
		require.True(t, refreshed)
	}
	var retained time.Time
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT lost_at FROM saves_authorizations WHERE owner_did=$1`, s.peer.OwnerDID).Scan(&retained))
	require.Equal(t, lost, retained)
}

func TestPrivateStreamCoverageUnexplainedMissingSession(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	_, err := s.db.ExecContext(ctx, `DELETE FROM saves_grant_sessions WHERE session_id=$1`, s.peer.GrantSessionID)
	require.NoError(t, err)
	h := newSavesCycleInstance(t, s.in.f, s.db).Handler
	complete, err := h.CheckSavesGrantCoverage(ctx)
	require.ErrorIs(t, err, ErrSessionNotFound)
	require.False(t, complete, "missing credentials without a loss marker are not a known rejection")
}

func TestPrivateStreamCoverageSlowRead(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	require.NoError(t, s.in.Private.DisconnectSavesEnrollment(ctx, s.peer.OwnerDID, s.peer.Origin, s.peer.Incarnation, s.peer.Generation))
	h := newSavesCycleInstance(t, s.in.f, s.db).Handler
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	h.store = &oneCheckCycle{PostgresOAuthStore: s.in.Ordinary, before: func() {
		_, err := tx.ExecContext(ctx, `LOCK saves_grant_sessions IN ACCESS EXCLUSIVE MODE`)
		require.NoError(t, err)
		// The read succeeds, but too late to safely dispatch rotating credentials.
		time.AfterFunc(6*time.Second, func() { _ = tx.Rollback() })
	}}
	complete, err := h.CheckSavesGrantCoverage(ctx)
	require.Error(t, err)
	require.False(t, complete)
	var failures int
	require.NoError(t, s.db.QueryRow(`SELECT failed_checks FROM saves_authorizations WHERE grant_session_id=$1`, s.owner.GrantSessionID).Scan(&failures))
	require.Zero(t, failures)
	h.store = s.in.Handler.store
	complete, err = h.CheckSavesGrantCoverage(ctx)
	require.NoError(t, err)
	require.True(t, complete)
	_, err = h.SavesStreamWork(ctx, discoverySpaceURI)
	require.NoError(t, err)
}

func TestPrivateStreamCoverageRoutineDue(t *testing.T) {
	s := newStreamFixture(t)
	h := newSavesCycleInstance(t, s.in.f, s.db).Handler
	h.store = &oneCheckCycle{PostgresOAuthStore: s.in.Ordinary}
	complete, err := h.CheckSavesGrantCoverage(t.Context())
	require.NoError(t, err)
	require.False(t, complete)
	// The first grant comes due again while the peer still needs its first check.
	_, err = s.db.Exec(`UPDATE saves_authorizations SET checked_at=clock_timestamp()-interval '31 minutes' WHERE owner_did=$1`, savesOwnerDID)
	require.NoError(t, err)
	h.store = &oneCheckCycle{PostgresOAuthStore: s.in.Ordinary}
	complete, err = h.CheckSavesGrantCoverage(t.Context())
	require.True(t, complete)
	require.Error(t, err, "peer provider cannot refresh")
}

func TestPrivateStreamUnadmittedArchive(t *testing.T) {
	s := newStreamFixture(t)
	_, err := s.db.Exec(`DELETE FROM saves_stream_checkpoints`)
	require.NoError(t, err)
	_, err = s.in.Handler.SavesStreamCursor(t.Context(), "archive-a")
	require.Error(t, err)
	_, err = s.in.Handler.ApplySavesChange(t.Context(), "archive-a", s.owner, saves.Change{Cursor: 1, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "sync"})
	require.Error(t, err)
}

func TestPrivateStreamReconnect(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	h := s.in.Handler
	w, err := h.SavesStreamWork(ctx, discoverySpaceURI)
	require.NoError(t, err)
	require.Equal(t, s.owner, w)
	require.NoError(t, s.in.Private.DisconnectSavesEnrollment(ctx, w.OwnerDID, w.Origin, w.Incarnation, w.Generation))
	var protected bool
	require.NoError(t, s.db.QueryRow(`SELECT archive_id='archive-a' AND withdrawn_at<=clock_timestamp() FROM saves_stream_fences`).Scan(&protected))
	require.True(t, protected)
	_, err = s.db.ExecContext(ctx, `UPDATE saves_broker_recovery SET retry_after=clock_timestamp()-interval '1 hour'`)
	require.NoError(t, err)
	_, err = s.in.Private.CleanupExpiredSavesAuthorizations(ctx, time.Hour)
	require.NoError(t, err)
	s.in.grant(t, s.in.session(t, savesOwnerDID, "fresh"))
	fresh := discoveryDue(t, s.in)[0]
	require.NoError(t, h.RecordSavesSpace(ctx, fresh, discoverySpaceURI))
	c := saves.Consumer{Verify: func(ctx context.Context, space string) (SavesGrantWork, string, error) {
		work, err := h.SavesStreamWork(ctx, space)
		return work, "com.atproto.personalspace.policy", err
	}, Apply: h.ApplySavesChange, Alert: func() { t.Error("fenced owner stopped peer") }}
	issue, err := c.Process(ctx, "archive-a", streamFrame(w, 5, streamKey))
	require.NoError(t, err)
	require.Equal(t, "fenced", issue)
	s.progress(t, 5)
	s.process(t, s.peer, streamFrame(s.peer, 9, streamKey), "")
	s.records(t, s.peer, streamKey)
	s.records(t, fresh)
}

func TestPrivateStreamWithdrawalRace(t *testing.T) {
	for _, first := range []string{"withdraw", "project"} {
		t.Run(first, func(t *testing.T) {
			s := newStreamFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			w := s.owner
			tx, err := s.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			if first == "project" {
				_, err = tx.ExecContext(ctx, `LOCK saves_records IN ACCESS EXCLUSIVE MODE`)
			} else {
				_, err = tx.ExecContext(ctx, `SELECT FROM saves_authorizations WHERE owner_did=$1 FOR UPDATE`, savesOwnerDID)
			}
			require.NoError(t, err)
			apply := make(chan error, 1)
			withdraw := make(chan error, 1)
			project := func() {
				_, err := s.in.Handler.ApplySavesChange(ctx, "archive-a", w, saves.Change{Cursor: 3, Writer: savesOwnerDID, Space: discoverySpaceURI, Operation: "create", Collection: "social.coves.feed.bookmark", Key: streamKey, CID: streamCID, Subject: streamSubject, SavedAt: time.Date(2024, 4, 2, 1, 2, 3, 0, time.UTC)})
				apply <- err
			}
			disconnect := func() {
				withdraw <- s.in.Private.DisconnectSavesEnrollment(ctx, w.OwnerDID, w.Origin, w.Incarnation, w.Generation)
			}
			wait := func(n int) {
				require.Eventually(t, func() bool {
					var count int
					return s.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0`).Scan(&count) == nil && count >= n
				}, 2*time.Second, 10*time.Millisecond)
			}
			if first == "project" {
				go project()
				wait(1)
				go disconnect()
			} else {
				go disconnect()
				wait(1)
				go project()
			}
			wait(2)
			require.NoError(t, tx.Rollback())
			require.NoError(t, <-withdraw)
			require.NoError(t, <-apply)
			s.progress(t, 3)
			if first == "withdraw" {
				s.records(t, w)
			}
			_, jobs := withdrawalPending(t, s.in.Private)
			require.NoError(t, s.in.Private.EraseSaves(ctx, jobs[0]))
			s.records(t, w)
		})
	}
}

func TestPrivateStreamGrantFence(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	w := s.owner
	// The fixture's token endpoint refreshes only the owner's DID.
	require.NoError(t, s.in.Private.DisconnectSavesEnrollment(ctx, s.peer.OwnerDID, s.peer.Origin, s.peer.Incarnation, s.peer.Generation))
	restart := newSavesCycleInstance(t, s.in.f, s.db)
	change := saves.Change{Cursor: 4, Writer: savesOwnerDID, Space: discoverySpaceURI, Operation: "sync"}
	_, err := restart.Handler.ApplySavesChange(ctx, "archive-a", w, change)
	require.Error(t, err)
	require.NoError(t, restart.Handler.RevalidateSavesGrants(ctx))
	_, err = restart.Handler.ApplySavesChange(ctx, "archive-a", w, change)
	require.NoError(t, err)
	data, err := s.in.Private.GetSession(ctx, w.OwnerDID, w.GrantSessionID)
	require.NoError(t, err)
	data.Scopes = []string{"atproto"}
	require.NoError(t, s.in.Private.SaveSession(ctx, *data))
	change.Cursor++
	_, err = restart.Handler.ApplySavesChange(ctx, "archive-a", w, change)
	require.Error(t, err)
	s.progress(t, 4)
}
