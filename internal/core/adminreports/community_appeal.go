package adminreports

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// CommunityAppealRepository stores appeals of community marks.
type CommunityAppealRepository interface {
	// CreateCommunityAppeal stores report as an appeal of the community mark
	// active on its subject, populating ID, CreatedAt, TargetType,
	// AppealedActionID and CommunityDID. The repository finds the mark and
	// refuses with ErrSubjectNotIndexed, ErrNotSubjectAuthor,
	// ErrNoActiveLabel, ErrNotAppealable, ErrSubjectChanged,
	// ErrAppealAlreadyOpen or ErrAlreadyAppealed.
	CreateCommunityAppeal(ctx context.Context, report *Report) error
}

// WithCommunityAppealRepository supplies the repository SubmitCommunityAppeal
// uses.
func WithCommunityAppealRepository(repo CommunityAppealRepository) ServiceOption {
	return func(s *service) {
		s.communityAppeals = repo
	}
}

// SubmitCommunityAppeal stores an author's appeal of the community mark on
// their post or comment. The input is checked here; everything about the
// subject (authorship, the active mark, its community, the appealed version,
// an open appeal) is decided by the repository in one transaction. No
// operator alert is raised: a community appeal is for the community's
// moderators, not the instance admins.
func (s *service) SubmitCommunityAppeal(ctx context.Context, req AppealRequest) (*Report, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if s.communityAppeals == nil {
		return nil, ErrAppealsUnavailable
	}
	subjectCID := req.SubjectCID
	report := &Report{
		ReporterDID: req.ReporterDID,
		TargetURI:   req.SubjectURI,
		Reason:      ReasonAppeal,
		Explanation: req.Reason,
		Status:      StatusOpen,
		CreatedAt:   time.Now().UTC(),
		SubjectCID:  &subjectCID,
	}
	if err := s.communityAppeals.CreateCommunityAppeal(ctx, report); err != nil {
		return nil, err
	}
	return report, nil
}

// DenyCommunityAppealRequest is a community moderator's denial of an open
// community appeal.
type DenyCommunityAppealRequest struct {
	AppealID       string
	CallerDID      string
	IdempotencyKey string
}

// CommunityAppealDenialRepository reads and denies community appeals.
type CommunityAppealDenialRepository interface {
	// GetCommunityAppeal returns the community appeal with id; any other ID
	// is ErrReportNotFound.
	GetCommunityAppeal(ctx context.Context, id int64) (*Report, error)
	// DenyOpenCommunityAppeal resolves the undecided community appeal with id
	// as denied; false when no undecided community appeal has the ID.
	DenyOpenCommunityAppeal(ctx context.Context, id int64, moderatorDID, idempotencyKey string, now time.Time) (bool, error)
}

// CommunityAppealDenialService serves social.coves.community.denyAppeal.
type CommunityAppealDenialService struct {
	repo       CommunityAppealDenialRepository
	authorizer CommunityAuthorizer
}

// NewCommunityAppealDenialService builds the community appeal denial service.
func NewCommunityAppealDenialService(repo CommunityAppealDenialRepository, authorizer CommunityAuthorizer) *CommunityAppealDenialService {
	return &CommunityAppealDenialService{repo: repo, authorizer: authorizer}
}

// DenyAppeal resolves an undecided community appeal as denied by the caller,
// who must be a moderator or owner of the appeal's community, or an instance
// admin acting through it; the mark stays. A replay with the key the appeal
// was denied with returns the stored result; any other decision of a
// resolved appeal is ErrAppealAlreadyResolved. An instance appeal is
// ErrAppealNotFound.
func (s *CommunityAppealDenialService) DenyAppeal(ctx context.Context, req DenyCommunityAppealRequest) (*Report, error) {
	appealID, err := strconv.ParseInt(req.AppealID, 10, 64)
	if err != nil || appealID <= 0 {
		return nil, fmt.Errorf("%w: appealId must be a positive integer", ErrInvalidAppeal)
	}
	if req.IdempotencyKey == "" || len(req.IdempotencyKey) > maxDenyIdempotencyKeyBytes {
		return nil, fmt.Errorf("%w: idempotencyKey must be 1 to %d bytes", ErrInvalidAppeal, maxDenyIdempotencyKeyBytes)
	}
	if req.CallerDID == "" {
		return nil, fmt.Errorf("%w: no caller", ErrCommunityQueueForbidden)
	}

	getAppeal := func(ctx context.Context) (*Report, error) {
		appeal, err := s.repo.GetCommunityAppeal(ctx, appealID)
		if errors.Is(err, ErrReportNotFound) || (err == nil && (appeal.Reason != ReasonAppeal || appeal.CommunityDID == nil)) {
			return nil, fmt.Errorf("community appeal %d: %w", appealID, ErrAppealNotFound)
		}
		if err != nil {
			return nil, fmt.Errorf("reading community appeal %d: %w", appealID, err)
		}
		return appeal, nil
	}
	appeal, err := getAppeal(ctx)
	if err != nil {
		return nil, err
	}
	if err := authorizeCommunityModerator(ctx, s.authorizer, *appeal.CommunityDID, req.CallerDID); err != nil {
		if errors.Is(err, ErrCommunityQueueForbidden) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrCommunityAuthorityUnavailable, err)
	}
	return denyUndecidedAppeal(ctx, appeal, req.IdempotencyKey, getAppeal,
		func(ctx context.Context) (bool, error) {
			return s.repo.DenyOpenCommunityAppeal(ctx, appealID, req.CallerDID, req.IdempotencyKey, time.Now())
		})
}
