package adminreports

import "context"

// Repository defines the data access layer for admin reports
type Repository interface {
	// Create stores a new report in the database
	// Returns the report with ID populated after successful creation
	Create(ctx context.Context, report *Report) error

	// ListByStatus returns reports filtered by status with pagination
	ListByStatus(ctx context.Context, status string, limit, offset int) ([]*Report, error)

	// UpdateStatus updates a report's status and resolution details
	UpdateStatus(ctx context.Context, id int64, status, resolvedBy, notes string) error

	// CreateAppeal stores an appeal report, populating ID and CreatedAt.
	CreateAppeal(ctx context.Context, report *Report) error
}

// AppealSubject is the indexed state of an appealed subject.
type AppealSubject struct {
	URI        string
	CID        string
	AuthorDID  string
	TargetType TargetType
	// ActiveLabelActionID is the active instance nsfw label action; "" = none.
	ActiveLabelActionID string
}

// AppealSubjectReader reads the indexed state of an appealed subject.
type AppealSubjectReader interface {
	// AppealSubject returns ErrSubjectNotIndexed when uri is not indexed.
	AppealSubject(ctx context.Context, uri string) (*AppealSubject, error)
}

// AppealRequest is an author's appeal of an instance label on their subject.
type AppealRequest struct {
	ReporterDID string
	SubjectURI  string
	SubjectCID  string
	Reason      string
}

// SubmitReportResult contains the result of submitting a report
type SubmitReportResult struct {
	// ReportID is the ID of the created report
	ReportID int64
}

// Service defines the business logic layer for admin reports
type Service interface {
	// SubmitReport validates and creates a new report
	// Returns the report ID on success
	SubmitReport(ctx context.Context, req SubmitReportRequest) (*SubmitReportResult, error)

	// SubmitAppeal validates and stores an appeal of an instance label.
	SubmitAppeal(ctx context.Context, req AppealRequest) (*Report, error)

	// SubmitCommunityAppeal stores an appeal of a community mark.
	SubmitCommunityAppeal(ctx context.Context, req AppealRequest) (*Report, error)

	// SubmitOrdinaryReport files an ordinary labeler report on a reportable
	// subject.
	SubmitOrdinaryReport(ctx context.Context, req OrdinaryReportRequest) (*Report, error)
}

// OrdinaryReportRequest is an ordinary report filed through the instance
// labeler. Reason is the Coves reason: spam, harassment or other.
type OrdinaryReportRequest struct {
	ReporterDID string
	SubjectURI  string
	Reason      string
	Explanation string
}

// ReportableSubjectReader answers whether a subject may receive an ordinary
// labeler report.
type ReportableSubjectReader interface {
	ReportableSubject(ctx context.Context, uri string) (bool, error)
}
