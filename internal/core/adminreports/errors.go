package adminreports

import "errors"

var (
	// ErrInvalidReason indicates the report reason is not a valid category
	ErrInvalidReason = errors.New("invalid report reason: must be one of csam, doxing, harassment, spam, illegal, other")

	// ErrInvalidStatus indicates the report status is not a valid value
	ErrInvalidStatus = errors.New("invalid report status: must be one of open, reviewing, resolved, dismissed")

	// ErrInvalidTarget indicates the target URI is malformed or invalid
	ErrInvalidTarget = errors.New("invalid target URI: must be a valid AT Protocol URI starting with at://")

	// ErrExplanationTooLong indicates the explanation exceeds the maximum length
	ErrExplanationTooLong = errors.New("explanation exceeds maximum length of 1000 characters")

	// ErrReporterRequired indicates the reporter DID was not provided
	ErrReporterRequired = errors.New("reporter DID is required")

	// ErrReportNotFound indicates the requested report does not exist
	ErrReportNotFound = errors.New("report not found")

	// ErrReporterErased indicates the reporter's account has been erased, so
	// no report by it may be stored.
	ErrReporterErased = errors.New("reporter account has been erased")

	// ErrInvalidTargetType indicates the target type is not a valid value
	ErrInvalidTargetType = errors.New("invalid target type: must be one of post, comment")

	// ErrInvalidAppeal indicates an appeal request failed input validation.
	ErrInvalidAppeal = errors.New("invalid appeal request")

	// ErrAppealsUnavailable indicates the service was built without an
	// appeal subject reader, a wiring fault rather than a caller error.
	ErrAppealsUnavailable = errors.New("appeal intake is not configured")

	// ErrSubjectNotIndexed indicates the appealed subject is not indexed.
	ErrSubjectNotIndexed = errors.New("appeal subject is not indexed")

	// ErrNotSubjectAuthor indicates the appellant did not author the subject.
	ErrNotSubjectAuthor = errors.New("caller is not the author of the appealed subject")

	// ErrNoActiveLabel indicates the subject carries no active instance nsfw label.
	ErrNoActiveLabel = errors.New("appeal subject has no active instance nsfw label")

	// ErrSubjectChanged indicates the appealed CID is not the indexed CID.
	ErrSubjectChanged = errors.New("appeal subject has changed since the given CID")

	// ErrAppealAlreadyOpen indicates an appeal for the subject URI is still
	// undecided (open or reviewing).
	ErrAppealAlreadyOpen = errors.New("an appeal for this subject is already open")

	// ErrAlreadyAppealed indicates this subject version was already appealed.
	ErrAlreadyAppealed = errors.New("this subject version has already been appealed")

	// ErrNotAppealable indicates the subject's community mark cannot be
	// appealed here.
	ErrNotAppealable = errors.New("community mark is not appealable here")

	// ErrCommunityAuthorityUnavailable indicates community authority could
	// not be decided.
	ErrCommunityAuthorityUnavailable = errors.New("community authority temporarily unavailable")

	// ErrSubjectNotReportable indicates the subject may not receive an
	// ordinary labeler report.
	ErrSubjectNotReportable = errors.New("subject is not reportable")
)

// IsValidationError checks if an error is a validation error
func IsValidationError(err error) bool {
	return errors.Is(err, ErrInvalidReason) ||
		errors.Is(err, ErrInvalidStatus) ||
		errors.Is(err, ErrInvalidTarget) ||
		errors.Is(err, ErrExplanationTooLong) ||
		errors.Is(err, ErrReporterRequired) ||
		errors.Is(err, ErrInvalidTargetType) ||
		errors.Is(err, ErrInvalidAppeal)
}

// IsNotFound checks if an error is a "not found" error
func IsNotFound(err error) bool {
	return errors.Is(err, ErrReportNotFound)
}
