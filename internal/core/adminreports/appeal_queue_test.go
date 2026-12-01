package adminreports_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/adminreports"
)

const (
	appealQueueAdmin      = "did:plc:appealqueueadmin"
	appealQueueOtherAdmin = "did:plc:appealqueueotheradmin"
	appealQueueSubject    = "at://did:plc:appealauthor/social.coves.community.comment/3kappeal"
)

// appealQueueRepository is an in-memory appeal store. GetAppeal answers
// ErrReportNotFound for an unknown ID. beforeDeny, when set, runs inside
// DenyOpenAppeal before the open check, as a concurrent decision would.
type appealQueueRepository struct {
	reports    map[int64]*adminreports.Report
	beforeDeny func(report *adminreports.Report)
}

func copyReport(report *adminreports.Report) *adminreports.Report {
	copied := *report
	return &copied
}

func (r *appealQueueRepository) ListOpenAppeals(context.Context, int, string) ([]*adminreports.Report, string, error) {
	return nil, "", nil
}

func (r *appealQueueRepository) GetAppeal(_ context.Context, id int64) (*adminreports.Report, error) {
	report, ok := r.reports[id]
	if !ok {
		return nil, fmt.Errorf("appeal %d: %w", id, adminreports.ErrReportNotFound)
	}
	return copyReport(report), nil
}

func (r *appealQueueRepository) DenyOpenAppeal(_ context.Context, id int64, adminDID, idempotencyKey string, now time.Time) (bool, error) {
	report, ok := r.reports[id]
	if !ok {
		return false, nil
	}
	if r.beforeDeny != nil {
		r.beforeDeny(report)
		r.beforeDeny = nil
	}
	undecided := report.Status == adminreports.StatusOpen || report.Status == adminreports.StatusReviewing
	if report.Reason != adminreports.ReasonAppeal || !undecided {
		return false, nil
	}
	resolvedAt := now
	report.Status = adminreports.StatusResolved
	report.AppealOutcome = stringPointer(adminreports.AppealOutcomeDenied)
	report.ResolvedBy = stringPointer(adminDID)
	report.ResolvedAt = &resolvedAt
	report.ResolutionIdempotencyKey = stringPointer(idempotencyKey)
	return true, nil
}

func stringPointer(value string) *string { return &value }

var appealQueueCreatedAt = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

func openAppeal(id int64) *adminreports.Report {
	return &adminreports.Report{
		ID: id, ReporterDID: "did:plc:appealauthor", TargetURI: appealQueueSubject,
		TargetType: adminreports.TargetTypeComment, Reason: adminreports.ReasonAppeal,
		Explanation: "the image is a painting", Status: adminreports.StatusOpen, CreatedAt: appealQueueCreatedAt,
		SubjectCID:       stringPointer("bafyreigj3fwnwjuzr35k2kuzmb5dixxczrzjhqkr5srlqplsh6gq3bj3si"),
		AppealedActionID: stringPointer("3lappeallabel"),
	}
}

// resolveAppeal marks report decided by appealQueueOtherAdmin with outcome
// and, for a denial, key.
func resolveAppeal(report *adminreports.Report, outcome, key string) {
	resolvedAt := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	report.Status = adminreports.StatusResolved
	report.AppealOutcome = stringPointer(outcome)
	report.ResolvedBy = stringPointer(appealQueueOtherAdmin)
	report.ResolvedAt = &resolvedAt
	if key != "" {
		report.ResolutionIdempotencyKey = stringPointer(key)
	}
}

// TestDenyAppealRules: an open appeal is denied once; a replay with the same
// key returns the stored result without writing; any other decision of an
// already-resolved appeal is a named conflict; an unknown ID or a report that
// is not an appeal is not found; an empty key or a non-positive ID is invalid.
func TestDenyAppealRules(t *testing.T) {
	tests := []struct {
		name string
		// setup returns the stored reports; deny is called on ID 7.
		setup      func() map[int64]*adminreports.Report
		beforeDeny func(report *adminreports.Report)
		request    adminreports.DenyAppealRequest
		wantErr    error
		// wantOutcome and wantResolvedBy describe the returned report.
		wantOutcome    string
		wantResolvedBy string
	}{
		{
			name:        "open appeal is denied",
			setup:       func() map[int64]*adminreports.Report { return map[int64]*adminreports.Report{7: openAppeal(7)} },
			request:     adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"},
			wantOutcome: adminreports.AppealOutcomeDenied, wantResolvedBy: appealQueueAdmin,
		},
		{
			name: "reviewing appeal is denied",
			setup: func() map[int64]*adminreports.Report {
				report := openAppeal(7)
				report.Status = adminreports.StatusReviewing
				return map[int64]*adminreports.Report{7: report}
			},
			request:     adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"},
			wantOutcome: adminreports.AppealOutcomeDenied, wantResolvedBy: appealQueueAdmin,
		},
		{
			name: "appeal granted since is already resolved",
			setup: func() map[int64]*adminreports.Report {
				report := openAppeal(7)
				resolveAppeal(report, adminreports.AppealOutcomeGranted, "")
				return map[int64]*adminreports.Report{7: report}
			},
			request: adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"},
			wantErr: adminreports.ErrAppealAlreadyResolved,
		},
		{
			name: "appeal denied with another key is already resolved",
			setup: func() map[int64]*adminreports.Report {
				report := openAppeal(7)
				resolveAppeal(report, adminreports.AppealOutcomeDenied, "deny-other")
				return map[int64]*adminreports.Report{7: report}
			},
			request: adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"},
			wantErr: adminreports.ErrAppealAlreadyResolved,
		},
		{
			name: "appeal denied with the same key is the stored result",
			setup: func() map[int64]*adminreports.Report {
				report := openAppeal(7)
				resolveAppeal(report, adminreports.AppealOutcomeDenied, "deny-1")
				return map[int64]*adminreports.Report{7: report}
			},
			request:     adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"},
			wantOutcome: adminreports.AppealOutcomeDenied, wantResolvedBy: appealQueueOtherAdmin,
		},
		{
			name:  "lost race to a grant is already resolved",
			setup: func() map[int64]*adminreports.Report { return map[int64]*adminreports.Report{7: openAppeal(7)} },
			beforeDeny: func(report *adminreports.Report) {
				resolveAppeal(report, adminreports.AppealOutcomeGranted, "")
			},
			request: adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"},
			wantErr: adminreports.ErrAppealAlreadyResolved,
		},
		{
			name:  "lost race to a denial with the same key is the stored result",
			setup: func() map[int64]*adminreports.Report { return map[int64]*adminreports.Report{7: openAppeal(7)} },
			beforeDeny: func(report *adminreports.Report) {
				resolveAppeal(report, adminreports.AppealOutcomeDenied, "deny-1")
			},
			request:     adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"},
			wantOutcome: adminreports.AppealOutcomeDenied, wantResolvedBy: appealQueueOtherAdmin,
		},
		{
			name:    "unknown appeal",
			setup:   func() map[int64]*adminreports.Report { return map[int64]*adminreports.Report{} },
			request: adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"},
			wantErr: adminreports.ErrAppealNotFound,
		},
		{
			name: "report that is not an appeal",
			setup: func() map[int64]*adminreports.Report {
				return map[int64]*adminreports.Report{7: {
					ID: 7, ReporterDID: "did:plc:reporter", TargetURI: appealQueueSubject,
					TargetType: adminreports.TargetTypeComment, Reason: adminreports.ReasonSpam,
					Status: adminreports.StatusOpen, CreatedAt: appealQueueCreatedAt,
				}}
			},
			request: adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"},
			wantErr: adminreports.ErrAppealNotFound,
		},
		{
			name:    "empty idempotency key",
			setup:   func() map[int64]*adminreports.Report { return map[int64]*adminreports.Report{7: openAppeal(7)} },
			request: adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin},
			wantErr: adminreports.ErrInvalidAppeal,
		},
		{
			name:    "non-positive appeal ID",
			setup:   func() map[int64]*adminreports.Report { return map[int64]*adminreports.Report{7: openAppeal(7)} },
			request: adminreports.DenyAppealRequest{AppealID: 0, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"},
			wantErr: adminreports.ErrInvalidAppeal,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repo := &appealQueueRepository{reports: test.setup(), beforeDeny: test.beforeDeny}
			var before *adminreports.Report
			if stored, ok := repo.reports[7]; ok {
				before = copyReport(stored)
			}
			service := adminreports.NewAppealQueueService(repo)

			result, err := service.DenyAppeal(t.Context(), test.request)

			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				assert.Nil(t, result)
				if before != nil && test.beforeDeny == nil {
					assert.Equal(t, before, repo.reports[7], "a refused denial must not change the appeal")
				}
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result, "a denial returns the decided appeal")
			assert.Equal(t, int64(7), result.ID)
			assert.Equal(t, adminreports.StatusResolved, result.Status)
			require.NotNil(t, result.AppealOutcome)
			assert.Equal(t, test.wantOutcome, *result.AppealOutcome)
			require.NotNil(t, result.ResolvedBy)
			assert.Equal(t, test.wantResolvedBy, *result.ResolvedBy)
			assert.NotNil(t, result.ResolvedAt)
			assert.Equal(t, repo.reports[7], result, "the result is the stored appeal")
		})
	}
}

// TestDenyAppealReplay: denying with K, replaying K and then denying with K2
// returns the first result unchanged, leaves the stored appeal as the first
// denial wrote it, and refuses K2 as already resolved.
func TestDenyAppealReplay(t *testing.T) {
	repo := &appealQueueRepository{reports: map[int64]*adminreports.Report{7: openAppeal(7)}}
	service := adminreports.NewAppealQueueService(repo)
	request := adminreports.DenyAppealRequest{AppealID: 7, AdminDID: appealQueueAdmin, IdempotencyKey: "deny-1"}

	first, err := service.DenyAppeal(t.Context(), request)
	require.NoError(t, err)
	require.NotNil(t, first, "the first denial returns the decided appeal")
	firstCopy := copyReport(first)
	storedAfterFirst := copyReport(repo.reports[7])

	replay, err := service.DenyAppeal(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, firstCopy, replay, "a replay returns the stored result")
	assert.Equal(t, storedAfterFirst, repo.reports[7], "a replay writes nothing")

	conflict, err := service.DenyAppeal(t.Context(), adminreports.DenyAppealRequest{
		AppealID: 7, AdminDID: appealQueueOtherAdmin, IdempotencyKey: "deny-2",
	})
	require.ErrorIs(t, err, adminreports.ErrAppealAlreadyResolved)
	assert.Nil(t, conflict)
	assert.Equal(t, storedAfterFirst, repo.reports[7], "a conflicting denial writes nothing")
}
