package adminreports

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Appeal outcomes recorded on a resolved appeal.
const (
	AppealOutcomeGranted = "granted"
	AppealOutcomeDenied  = "denied"
)

var (
	// ErrAppealNotFound indicates no appeal has the given ID.
	ErrAppealNotFound = errors.New("appeal not found")

	// ErrAppealAlreadyResolved indicates the appeal was already decided.
	ErrAppealAlreadyResolved = errors.New("appeal already resolved")
)

// ListAppealsRequest is one page of the open appeal queue.
type ListAppealsRequest struct {
	Limit  int
	Cursor string
}

// AppealPage is a page of open appeals, newest first.
type AppealPage struct {
	Appeals []*Report
	Cursor  string
}

// DenyAppealRequest is an instance admin's denial of an open appeal.
type DenyAppealRequest struct {
	AppealID       int64
	AdminDID       string
	IdempotencyKey string
}

// AppealQueueService serves the instance admins' appeal queue.
type AppealQueueService interface {
	ListOpenAppeals(ctx context.Context, req ListAppealsRequest) (*AppealPage, error)
	DenyAppeal(ctx context.Context, req DenyAppealRequest) (*Report, error)
}

// AppealQueueRepository stores the appeal queue's reads and denials.
type AppealQueueRepository interface {
	ListOpenAppeals(ctx context.Context, limit int, cursor string) ([]*Report, string, error)
	GetAppeal(ctx context.Context, id int64) (*Report, error)
	DenyOpenAppeal(ctx context.Context, id int64, adminDID, idempotencyKey string, now time.Time) (bool, error)
}

// Appeal queue page sizes.
const (
	DefaultAppealQueueLimit = 50
	MaxAppealQueueLimit     = 100
)

// maxDenyIdempotencyKeyBytes is the longest idempotency key a denial takes
// (denyAppeal#input).
const maxDenyIdempotencyKeyBytes = 128

type appealQueueService struct {
	repo AppealQueueRepository
	now  func() time.Time
}

// NewAppealQueueService builds the appeal queue service over repo.
func NewAppealQueueService(repo AppealQueueRepository) AppealQueueService {
	return &appealQueueService{repo: repo, now: time.Now}
}

// ListOpenAppeals returns one page of undecided (open or reviewing) appeals,
// newest first. A limit below one is the default page size; one above the
// maximum is the maximum.
func (s *appealQueueService) ListOpenAppeals(ctx context.Context, req ListAppealsRequest) (*AppealPage, error) {
	limit := req.Limit
	if limit < 1 {
		limit = DefaultAppealQueueLimit
	}
	limit = min(limit, MaxAppealQueueLimit)
	appeals, cursor, err := s.repo.ListOpenAppeals(ctx, limit, req.Cursor)
	if err != nil {
		return nil, fmt.Errorf("listing open appeals: %w", err)
	}
	return &AppealPage{Appeals: appeals, Cursor: cursor}, nil
}

// DenyAppeal resolves an undecided (open or reviewing) appeal as denied by
// the admin, keeping the appealed label. A replay with the key the appeal was denied with returns
// the stored result and writes nothing; any other decision of a resolved
// appeal is ErrAppealAlreadyResolved.
func (s *appealQueueService) DenyAppeal(ctx context.Context, req DenyAppealRequest) (*Report, error) {
	if req.AppealID <= 0 {
		return nil, fmt.Errorf("%w: appealId must be a positive integer", ErrInvalidAppeal)
	}
	if req.IdempotencyKey == "" || len(req.IdempotencyKey) > maxDenyIdempotencyKeyBytes {
		return nil, fmt.Errorf("%w: idempotencyKey must be 1 to %d bytes", ErrInvalidAppeal, maxDenyIdempotencyKeyBytes)
	}
	if req.AdminDID == "" {
		return nil, fmt.Errorf("%w: the denying admin is required", ErrInvalidAppeal)
	}

	getAppeal := func(ctx context.Context) (*Report, error) { return s.getAppeal(ctx, req.AppealID) }
	appeal, err := getAppeal(ctx)
	if err != nil {
		return nil, err
	}
	return denyUndecidedAppeal(ctx, appeal, req.IdempotencyKey, getAppeal,
		func(ctx context.Context) (bool, error) {
			return s.repo.DenyOpenAppeal(ctx, req.AppealID, req.AdminDID, req.IdempotencyKey, s.now())
		})
}

// denyUndecidedAppeal denies appeal, read by getAppeal, with deny: an appeal
// no longer undecided answers deniedReplay; after a denial the stored appeal
// is reread and returned. When another decision resolved it between the read
// and the denial, the reread answers deniedReplay.
func denyUndecidedAppeal(ctx context.Context, appeal *Report, key string,
	getAppeal func(context.Context) (*Report, error), deny func(context.Context) (bool, error),
) (*Report, error) {
	if appeal.Status != StatusOpen && appeal.Status != StatusReviewing {
		return deniedReplay(appeal, key)
	}
	denied, err := deny(ctx)
	if err != nil {
		return nil, fmt.Errorf("denying appeal %d: %w", appeal.ID, err)
	}
	appeal, err = getAppeal(ctx)
	if err != nil {
		return nil, err
	}
	if denied {
		return appeal, nil
	}
	// Another decision resolved the appeal between the read and the update.
	return deniedReplay(appeal, key)
}

// getAppeal reads the appeal with id; an unknown ID or a report that is not
// an appeal is ErrAppealNotFound.
func (s *appealQueueService) getAppeal(ctx context.Context, id int64) (*Report, error) {
	appeal, err := s.repo.GetAppeal(ctx, id)
	if errors.Is(err, ErrReportNotFound) || (err == nil && appeal.Reason != ReasonAppeal) {
		return nil, fmt.Errorf("appeal %d: %w", id, ErrAppealNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("reading appeal %d: %w", id, err)
	}
	return appeal, nil
}

// deniedReplay answers a denial of an appeal that is no longer open: the
// stored report when it was denied with key, else ErrAppealAlreadyResolved.
func deniedReplay(appeal *Report, key string) (*Report, error) {
	if appeal.Status == StatusResolved &&
		appeal.AppealOutcome != nil && *appeal.AppealOutcome == AppealOutcomeDenied &&
		appeal.ResolutionIdempotencyKey != nil && *appeal.ResolutionIdempotencyKey == key {
		return appeal, nil
	}
	return nil, fmt.Errorf("appeal %d: %w", appeal.ID, ErrAppealAlreadyResolved)
}
