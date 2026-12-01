//go:build integration

package postgres_test

import (
	"database/sql"
	"testing"

	"Coves/internal/core/adminreports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const appealDenyAdmin = "did:plc:appealdenyadmin"

// I5: an admin's denial resolves the appeal denied and leaves the label
// active; the denied version cannot be appealed again, and an edit while the
// label remains can be.
func TestAdminReportAppeal_DenyKeepsTheLabelAndTheAppealedVersion(t *testing.T) {
	f := newAppealFixture(t)
	subject, authorDID, labelActionID := f.labelledComment(t)
	appeal, err := f.submit(t, authorDID, subject)
	require.NoError(t, err)
	require.NotNil(t, appeal)
	queueRepo, ok := f.repo.(adminreports.AppealQueueRepository)
	require.True(t, ok, "the admin report repository is the appeal queue repository")

	denied, err := adminreports.NewAppealQueueService(queueRepo).DenyAppeal(t.Context(), adminreports.DenyAppealRequest{
		AppealID: appeal.ID, AdminDID: appealDenyAdmin, IdempotencyKey: "deny-the-appeal",
	})

	require.NoError(t, err)
	require.NotNil(t, denied, "the denial returns the decided appeal")
	var active int
	require.NoError(t, f.db.QueryRowContext(t.Context(), `
		SELECT count(*) FROM moderation_decisions
		WHERE subject_uri = $1 AND kind = 'label' AND value = 'nsfw' AND active AND active_action_id = $2
	`, subject.URI, labelActionID).Scan(&active))
	assert.Equal(t, 1, active, "the label stays active")
	var (
		status                                 string
		outcome, resolvedBy, grantedByActionID sql.NullString
		resolvedAt                             sql.NullTime
	)
	require.NoError(t, f.db.QueryRowContext(t.Context(), `
		SELECT status, appeal_outcome, resolved_by, resolved_at, granted_by_action_id FROM admin_reports WHERE id = $1
	`, appeal.ID).Scan(&status, &outcome, &resolvedBy, &resolvedAt, &grantedByActionID))
	assert.Equal(t, "resolved", status)
	assert.Equal(t, sql.NullString{String: "denied", Valid: true}, outcome)
	assert.Equal(t, sql.NullString{String: appealDenyAdmin, Valid: true}, resolvedBy)
	assert.True(t, resolvedAt.Valid, "the denial has a resolution time")
	assert.False(t, grantedByActionID.Valid, "a denial names no granting action")

	again, err := f.submit(t, authorDID, subject)
	assert.ErrorIs(t, err, adminreports.ErrAlreadyAppealed, "the denied version cannot be appealed again")
	assert.Nil(t, again)

	reindexComment(t, f.db, subject.URI, appealEditedCID)
	subject.CID = appealEditedCID
	edited, err := f.submit(t, authorDID, subject)
	require.NoError(t, err, "an edit while the label remains can be appealed")
	assert.NotNil(t, edited)
	assert.Equal(t, 2, appealRows(t, f.db, subject.URI))
}

// A reviewing appeal is undecided, as it is to CreateAppeal and to a grant:
// it is listed in the queue and an admin's denial resolves it.
func TestAdminReportAppeal_ReviewingAppealIsListedAndDeniable(t *testing.T) {
	f := newAppealFixture(t)
	subject, authorDID, _ := f.labelledComment(t)
	appeal, err := f.submit(t, authorDID, subject)
	require.NoError(t, err)
	require.NotNil(t, appeal)
	_, err = f.db.ExecContext(t.Context(), `UPDATE admin_reports SET status = 'reviewing' WHERE id = $1`, appeal.ID)
	require.NoError(t, err)
	queueRepo, ok := f.repo.(adminreports.AppealQueueRepository)
	require.True(t, ok, "the admin report repository is the appeal queue repository")

	listed, _, err := queueRepo.ListOpenAppeals(t.Context(), 100, "")
	require.NoError(t, err)
	var listedIDs []int64
	for _, listedAppeal := range listed {
		listedIDs = append(listedIDs, listedAppeal.ID)
	}
	assert.Contains(t, listedIDs, appeal.ID, "a reviewing appeal is in the queue")

	denied, err := adminreports.NewAppealQueueService(queueRepo).DenyAppeal(t.Context(), adminreports.DenyAppealRequest{
		AppealID: appeal.ID, AdminDID: appealDenyAdmin, IdempotencyKey: "deny-the-reviewing-appeal",
	})

	require.NoError(t, err, "a reviewing appeal can be denied")
	require.NotNil(t, denied)
	var (
		status              string
		outcome, resolvedBy sql.NullString
	)
	require.NoError(t, f.db.QueryRowContext(t.Context(), `
		SELECT status, appeal_outcome, resolved_by FROM admin_reports WHERE id = $1
	`, appeal.ID).Scan(&status, &outcome, &resolvedBy))
	assert.Equal(t, "resolved", status)
	assert.Equal(t, sql.NullString{String: "denied", Valid: true}, outcome)
	assert.Equal(t, sql.NullString{String: appealDenyAdmin, Valid: true}, resolvedBy)
}
