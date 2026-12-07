//go:build integration

package moderation_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/adminreports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B11: a community appeal's creation interleaved with a moderator's retraction
// of the mark it contests, both through production code against real
// Postgres. The test's own transaction holds admin_reports in SHARE mode, so
// whichever side reaches its admin_reports write first stalls there with its
// locks on the mark held; the other side is observed waiting on that side
// (pg_stat_activity, pg_blocking_pids), then the hold ends and both run on.

// appealInterleaving is one row's view of the fixture: the appeal service and
// the community action service over the fixture's pool, plus separate pools
// for the test's hold transaction and the lock observer.
type appealInterleaving struct {
	f    *communityAppealDBFixture
	race *erasureRace
}

func newAppealInterleaving(t *testing.T) *appealInterleaving {
	t.Helper()
	f := newCommunityAppealDBFixture(t)
	return &appealInterleaving{
		f: f,
		race: &erasureRace{
			hold:     openTestPool(t, f.db, "appeal-race-hold", 1),
			observer: openTestPool(t, f.db, "appeal-race-observer", 1),
		},
	}
}

// holdAppealWrites opens the test's transaction holding admin_reports in
// SHARE mode: reads pass, and the next INSERT or UPDATE of it waits until the
// hold ends. It returns the hold and its backend PID.
func (r *appealInterleaving) holdAppealWrites(ctx context.Context, t *testing.T) (*sql.Tx, int) {
	t.Helper()
	hold, pid := r.race.holdTransaction(ctx, t)
	_, err := hold.ExecContext(ctx, `LOCK TABLE admin_reports IN SHARE MODE`)
	require.NoError(t, err)
	return hold, pid
}

type appealOutcome struct {
	appeal *adminreports.Report
	err    error
}

// submit runs the author's community appeal of the subject in a goroutine.
func (r *appealInterleaving) submit(ctx context.Context, subject labelDBSubject) (<-chan appealOutcome, <-chan error) {
	outcome := make(chan appealOutcome, 1)
	pending := make(chan error, 1)
	go func() {
		appeal, err := r.f.appeals.SubmitCommunityAppeal(ctx, appealRequest(subject))
		outcome <- appealOutcome{appeal: appeal, err: err}
		pending <- err
	}()
	return outcome, pending
}

// retract runs M's retraction of the subject's mark in a goroutine.
func (r *appealInterleaving) retract(t *testing.T, subject labelDBSubject) <-chan error {
	version := r.f.labelVersion(t, subject)
	return raceGo(func() error {
		_, err := r.f.retractContentLabel(rosterModerator, subject, version, "retract-1")
		return err
	})
}

func TestCommunityAppealInterleavingDB_AppealAndRetractionOfTheSameMark(t *testing.T) {
	t.Parallel()

	t.Run("appeal holds the mark first: the retraction waits and grants it", func(t *testing.T) {
		t.Parallel()
		r := newAppealInterleaving(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		subject, labelActionID := r.f.markedAppealSubject(t)
		hold, holdPID := r.holdAppealWrites(ctx, t)

		appealed, appealPending := r.submit(ctx, subject)
		appealPID := r.race.awaitBlockedBy(ctx, t, holdPID, appealPending, "the appeal (past its mark read)")
		retracted := r.retract(t, subject)
		r.race.awaitBlockedBy(ctx, t, appealPID, retracted, "the retraction")
		require.NoError(t, hold.Rollback(), "end the hold")

		appealResult := <-appealed
		require.NoError(t, appealResult.err, "the appeal commits")
		require.NotNil(t, appealResult.appeal)
		require.NoError(t, raceResult(ctx, t, retracted, "the retraction"), "the retraction commits after it")

		assert.False(t, r.f.labelDecision(t, subject).Active, "the mark is no longer active")
		actionIDs := r.f.labelActionIDs(t, subject)
		require.Len(t, actionIDs, 2, "the action log holds the mark's label and one retract-label")
		assert.Equal(t, []storedAppeal{
			granted(openCommunityAppealOfThePost(appealResult.appeal.ID, labelActionID),
				validString("did:plc:troublemaker456"), actionIDs[1]),
		}, r.f.storedAppeals(t, subject), "the appeal is resolved granted by the retraction, not left open")
	})

	t.Run("retraction commits first: the appeal is refused", func(t *testing.T) {
		t.Parallel()
		r := newAppealInterleaving(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		subject, _ := r.f.markedAppealSubject(t)
		hold, holdPID := r.holdAppealWrites(ctx, t)

		retracted := r.retract(t, subject)
		retractionPID := r.race.awaitBlockedBy(ctx, t, holdPID, retracted, "the retraction (past its mark update)")
		appealed, appealPending := r.submit(ctx, subject)
		r.race.awaitBlockedBy(ctx, t, retractionPID, appealPending, "the appeal")
		require.NoError(t, hold.Rollback(), "end the hold")

		require.NoError(t, raceResult(ctx, t, retracted, "the retraction"), "the retraction commits")
		appealResult := <-appealed
		assert.ErrorIs(t, appealResult.err, adminreports.ErrNoActiveLabel)
		assert.Nil(t, appealResult.appeal, "a refused appeal returns nothing")

		assert.False(t, r.f.labelDecision(t, subject).Active, "the mark is no longer active")
		assert.Empty(t, r.f.storedAppeals(t, subject), "no appeal row exists")
	})
}
