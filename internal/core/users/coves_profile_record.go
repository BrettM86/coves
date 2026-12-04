package users

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"Coves/internal/atproto/pds"
)

// The profile record's collection and record key.
const (
	covesProfileCollection = "social.coves.actor.profile"
	covesProfileRecordKey  = "self"
)

// defaultCovesProfileRecordBackfillPageSize is the page size Backfill uses
// when none is given.
const defaultCovesProfileRecordBackfillPageSize = 100

// CovesProfileRecordOutcome is what one attempt to write a user's
// social.coves.actor.profile/self record came to.
type CovesProfileRecordOutcome string

const (
	CovesProfileRecordWritten        CovesProfileRecordOutcome = "written"
	CovesProfileRecordAlreadyExisted CovesProfileRecordOutcome = "already_existed"
	CovesProfileRecordSkipped        CovesProfileRecordOutcome = "skipped"
	CovesProfileRecordFailed         CovesProfileRecordOutcome = "failed"
)

// CovesProfileRecordClient is the PDS surface the profile record writer uses.
type CovesProfileRecordClient interface {
	CreateRecord(ctx context.Context, collection, rkey string, record any) (uri, cid string, err error)
	GetRecord(ctx context.Context, collection, rkey string) (*pds.RecordResponse, error)
}

// WriteCovesProfileRecord creates the user's social.coves.actor.profile/self
// record if it does not already exist.
//
// It only ever creates: the record body is exactly $type and createdAt (UTC,
// RFC 3339). A create refused as InvalidSwap means the record is already
// there. Any other create error, a bare 409 included, is settled by reading
// self: a record with a CID and a value is AlreadyExisted; absent, unreadable
// or an answer without a CID or value is Failed with an error. A failure is
// logged with the DID only, never with the PDS's error text.
func WriteCovesProfileRecord(ctx context.Context, client CovesProfileRecordClient, did string, createdAt time.Time) (CovesProfileRecordOutcome, error) {
	record := map[string]any{
		"$type":     covesProfileCollection,
		"createdAt": createdAt.UTC().Format(time.RFC3339),
	}
	_, _, createErr := client.CreateRecord(ctx, covesProfileCollection, covesProfileRecordKey, record)
	if createErr == nil {
		return CovesProfileRecordWritten, nil
	}
	if errors.Is(createErr, pds.ErrSwapConflict) {
		return CovesProfileRecordAlreadyExisted, nil
	}
	existing, readErr := client.GetRecord(ctx, covesProfileCollection, covesProfileRecordKey)
	if readErr == nil && existing != nil && existing.CID != "" && len(existing.Value) > 0 {
		return CovesProfileRecordAlreadyExisted, nil
	}
	slog.Warn("writing the Coves profile record failed", slog.String("did", did))
	if readErr == nil {
		readErr = errors.New("getRecord returned no record with a cid and value")
	}
	return CovesProfileRecordFailed, fmt.Errorf("write profile record: create: %w; read back: %w", createErr, readErr)
}

// CovesProfileRecordExclusion says why a user gets no profile record; empty
// means eligible.
type CovesProfileRecordExclusion string

const (
	CovesProfileRecordEligible        CovesProfileRecordExclusion = ""
	CovesProfileRecordAlreadySeen     CovesProfileRecordExclusion = "already_seen"
	CovesProfileRecordAuthorHydration CovesProfileRecordExclusion = "author_hydration"
	CovesProfileRecordBridged         CovesProfileRecordExclusion = "bridged"
	CovesProfileRecordAggregator      CovesProfileRecordExclusion = "aggregator"
)

// CovesProfileRecordCandidate is one user the profile record may be written for.
type CovesProfileRecordCandidate struct {
	DID       string
	SessionID string
	CreatedAt time.Time
	Exclusion CovesProfileRecordExclusion
}

// CovesProfileRecordRepository reads profile record candidates and records
// that a user's profile record has been seen.
type CovesProfileRecordRepository interface {
	GetCovesProfileRecordCandidate(ctx context.Context, did string) (*CovesProfileRecordCandidate, error)
	ListCovesProfileRecordCandidates(ctx context.Context, afterDID string, limit int) ([]CovesProfileRecordCandidate, error)
	MarkCovesProfileRecordSeen(ctx context.Context, did string, at time.Time) error
	ClearCovesProfileRecordSeen(ctx context.Context, did string) error
}

// CovesProfileRecordSessionClient is a PDS client acting as the user through
// their OAuth session.
type CovesProfileRecordSessionClient interface {
	CovesProfileRecordClient
	DeleteRecordWithSwap(ctx context.Context, collection, rkey, swapRecord string) error
}

// CovesProfileRecordSessionClientFactory builds a session client for a user's
// OAuth session.
type CovesProfileRecordSessionClientFactory func(ctx context.Context, did, sessionID string) (CovesProfileRecordSessionClient, error)

// CovesProfileRecords writes and removes users' profile records.
type CovesProfileRecords struct {
	repo    CovesProfileRecordRepository
	clients CovesProfileRecordSessionClientFactory
}

// NewCovesProfileRecords returns a CovesProfileRecords.
func NewCovesProfileRecords(repo CovesProfileRecordRepository, clients CovesProfileRecordSessionClientFactory) *CovesProfileRecords {
	return &CovesProfileRecords{repo: repo, clients: clients}
}

// EnsureAtSignIn writes the profile record for an eligible user who signed in.
// Excluded users are skipped without building a session client. A written or
// already existing record marks the user seen; a failure leaves the user
// unmarked and is logged with the DID only. It never returns an error.
func (p *CovesProfileRecords) EnsureAtSignIn(ctx context.Context, did, sessionID string) CovesProfileRecordOutcome {
	candidate, err := p.repo.GetCovesProfileRecordCandidate(ctx, did)
	if err != nil {
		slog.Warn("reading the Coves profile record candidate at sign-in failed", slog.String("did", did))
		return CovesProfileRecordFailed
	}
	if candidate.Exclusion != CovesProfileRecordEligible {
		return CovesProfileRecordSkipped
	}
	return p.writeForSession(ctx, did, sessionID, candidate.CreatedAt)
}

// writeForSession builds the user's session client, writes the record and
// marks the user seen when the record exists afterwards.
func (p *CovesProfileRecords) writeForSession(ctx context.Context, did, sessionID string, createdAt time.Time) CovesProfileRecordOutcome {
	client, err := p.clients(ctx, did, sessionID)
	if err != nil {
		slog.Warn("building the session client for the Coves profile record failed", slog.String("did", did))
		return CovesProfileRecordFailed
	}
	outcome, err := WriteCovesProfileRecord(ctx, client, did, createdAt)
	if err != nil {
		return CovesProfileRecordFailed
	}
	if err := p.repo.MarkCovesProfileRecordSeen(ctx, did, time.Now()); err != nil {
		slog.Warn("marking the Coves profile record seen failed", slog.String("did", did))
	}
	return outcome
}

// CovesProfileRecordRemoval is what RemoveIfBare did.
type CovesProfileRecordRemoval string

const (
	CovesProfileRecordRemoved       CovesProfileRecordRemoval = "removed"
	CovesProfileRecordKept          CovesProfileRecordRemoval = "kept"
	CovesProfileRecordAbsent        CovesProfileRecordRemoval = "absent"
	CovesProfileRecordRemovalFailed CovesProfileRecordRemoval = "failed"
)

// RemoveIfBare deletes the user's profile record if it holds only $type and
// createdAt.
//
// The delete is guarded by the CID it read, so a record edited in between is
// never removed. Once the record is deleted the user's seen mark is cleared,
// so a user whose account deletion then fails gets the record again; a
// failure to clear is logged and the result is still Removed. Every other
// failure is reported as RemovalFailed and logged with the DID only; it
// never blocks the caller.
func (p *CovesProfileRecords) RemoveIfBare(ctx context.Context, did, sessionID string) CovesProfileRecordRemoval {
	client, err := p.clients(ctx, did, sessionID)
	if err != nil {
		slog.Warn("building the session client to remove the Coves profile record failed", slog.String("did", did))
		return CovesProfileRecordRemovalFailed
	}
	existing, err := client.GetRecord(ctx, covesProfileCollection, covesProfileRecordKey)
	if errors.Is(err, pds.ErrNotFound) {
		return CovesProfileRecordAbsent
	}
	if err != nil || existing == nil {
		slog.Warn("reading the Coves profile record for removal failed", slog.String("did", did))
		return CovesProfileRecordRemovalFailed
	}
	if !isBareCovesProfileRecord(existing.Value) {
		return CovesProfileRecordKept
	}
	if err := client.DeleteRecordWithSwap(ctx, covesProfileCollection, covesProfileRecordKey, existing.CID); err != nil {
		slog.Warn("removing the bare Coves profile record failed", slog.String("did", did))
		return CovesProfileRecordRemovalFailed
	}
	if err := p.repo.ClearCovesProfileRecordSeen(ctx, did); err != nil {
		slog.Warn("clearing the Coves profile record seen mark after removal failed", slog.String("did", did))
	}
	return CovesProfileRecordRemoved
}

// isBareCovesProfileRecord reports whether a profile record holds exactly
// $type and createdAt.
func isBareCovesProfileRecord(value map[string]any) bool {
	if len(value) != 2 {
		return false
	}
	_, hasType := value["$type"]
	_, hasCreatedAt := value["createdAt"]
	return hasType && hasCreatedAt
}

// CovesProfileRecordBackfillOptions configures Backfill.
type CovesProfileRecordBackfillOptions struct {
	DryRun   bool
	PageSize int
}

// CovesProfileRecordBackfillCounts counts Backfill's outcomes.
type CovesProfileRecordBackfillCounts struct {
	Written, AlreadyExisted, Skipped, Failed, WouldWrite int
}

// Backfill writes the profile record for every eligible signed-in user.
//
// It pages the candidates by DID. Excluded users count as Skipped. A dry run
// counts eligible users as WouldWrite and builds no client, writes nothing and
// marks no one. Otherwise each eligible user is written through their session
// with the users row's creation time; a per-user failure counts as Failed and
// the run continues. It returns an error only when listing fails.
func (p *CovesProfileRecords) Backfill(ctx context.Context, opts CovesProfileRecordBackfillOptions) (CovesProfileRecordBackfillCounts, error) {
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = defaultCovesProfileRecordBackfillPageSize
	}
	var counts CovesProfileRecordBackfillCounts
	afterDID := ""
	for {
		page, err := p.repo.ListCovesProfileRecordCandidates(ctx, afterDID, pageSize)
		if err != nil {
			return counts, fmt.Errorf("list profile record candidates after %q: %w", afterDID, err)
		}
		for _, candidate := range page {
			switch {
			case candidate.Exclusion != CovesProfileRecordEligible:
				counts.Skipped++
			case opts.DryRun:
				counts.WouldWrite++
			default:
				switch p.writeForSession(ctx, candidate.DID, candidate.SessionID, candidate.CreatedAt) {
				case CovesProfileRecordWritten:
					counts.Written++
				case CovesProfileRecordAlreadyExisted:
					counts.AlreadyExisted++
				default:
					counts.Failed++
				}
			}
		}
		if len(page) < pageSize {
			return counts, nil
		}
		afterDID = page[len(page)-1].DID
	}
}
