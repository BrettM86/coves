package communities

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"Coves/internal/atproto/pds"
)

// HostingCollection is the NSID of the hosting record the server writes into
// its own repo, one per hosted community, keyed by the community DID.
const HostingCollection = "social.coves.community.hosting"

// HostingRecordClient reads and writes records in the server account's repo.
// It has the same shape as feedgen.RecordClient.
type HostingRecordClient interface {
	GetRecord(ctx context.Context, collection, rkey string) (*pds.RecordResponse, error)
	PutRecord(ctx context.Context, collection, rkey string, record any, swapRecord string) (uri, cid string, err error)
}

// EnsureHostingRecords makes the server repo hold a hosting record for every
// community DID given. A missing record is created with createdAt now; a record
// whose community differs from its key is rewritten, keeping its stored
// createdAt, guarded by the CID that was read; a correct record is left alone.
// Records are never deleted. Just before creating a missing record the sweep
// asks isUnhosted again and skips a community whose hosting record was deleted
// after communityDIDs was read; a failed check fails that DID without writing.
// Only did:plc DIDs are written as keys; any other
// DID is logged and skipped. A failure for one DID is collected and the
// remaining DIDs are still processed; once ctx ends the sweep stops, adding one
// error that says how many DIDs it completed in place of the interrupted DID's
// failure.
func EnsureHostingRecords(ctx context.Context, client HostingRecordClient, communityDIDs []string, isUnhosted func(ctx context.Context, communityDID string) (bool, error), now time.Time) error {
	var errs []error
	for i, communityDID := range communityDIDs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("hosting record sweep stopped after %d of %d: %w", i, len(communityDIDs), err))
			break
		}
		if !strings.HasPrefix(communityDID, "did:plc:") {
			slog.Warn("community DID is not did:plc; no hosting record written",
				"community_did", communityDID)
			continue
		}
		if err := ensureHostingRecord(ctx, client, communityDID, isUnhosted, now); err != nil {
			// A failure caused by ctx ending is reported once, as the sweep
			// stopping; i DIDs were completed before this one.
			if ctxErr := ctx.Err(); ctxErr != nil {
				errs = append(errs, fmt.Errorf("hosting record sweep stopped after %d of %d: %w", i, len(communityDIDs), ctxErr))
				break
			}
			errs = append(errs, fmt.Errorf("ensure hosting record %q: %w", communityDID, err))
		}
	}
	return errors.Join(errs...)
}

// ensureHostingRecord creates or repairs the hosting record keyed by
// communityDID.
func ensureHostingRecord(ctx context.Context, client HostingRecordClient, communityDID string, isUnhosted func(ctx context.Context, communityDID string) (bool, error), now time.Time) error {
	stored, err := client.GetRecord(ctx, HostingCollection, communityDID)
	if errors.Is(err, pds.ErrNotFound) {
		unhosted, err := isUnhosted(ctx, communityDID)
		if err != nil {
			return fmt.Errorf("check unhosted: %w", err)
		}
		if unhosted {
			slog.Info("community was unhosted during the hosting record sweep; no hosting record written",
				"community_did", communityDID)
			return nil
		}
		record := hostingRecord(communityDID, now.UTC().Format(time.RFC3339))
		if _, _, err := client.PutRecord(ctx, HostingCollection, communityDID, record, ""); err != nil {
			return fmt.Errorf("create record: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read record: %w", err)
	}
	if stored == nil {
		return fmt.Errorf("read record: empty response")
	}

	if storedCommunity, _ := stored.Value["community"].(string); storedCommunity == communityDID {
		return nil
	}

	createdAt, _ := stored.Value["createdAt"].(string)
	if createdAt == "" {
		createdAt = now.UTC().Format(time.RFC3339)
	}
	if _, _, err := client.PutRecord(ctx, HostingCollection, communityDID, hostingRecord(communityDID, createdAt), stored.CID); err != nil {
		return fmt.Errorf("update record: %w", err)
	}
	return nil
}

// hostingRecord is the hosting record body for communityDID.
func hostingRecord(communityDID, createdAt string) map[string]any {
	return map[string]any{
		"$type":     HostingCollection,
		"community": communityDID,
		"createdAt": createdAt,
	}
}

// ServerRecordLogin opens a client on the server account's repo.
type ServerRecordLogin func(ctx context.Context) (HostingRecordClient, error)

// ErrHostingRecordUnavailable is the create failure when the hosting record
// cannot be read or written.
var ErrHostingRecordUnavailable = errors.New("community hosting record unavailable")

// WithServerRecordLogin gives the community service the login to the server
// account's repo, where CreateCommunity writes the hosting record. Without it
// every create fails with ErrHostingRecordUnavailable.
func WithServerRecordLogin(login ServerRecordLogin) PDSClientOption {
	return func(c *pdsClientConfig) { c.serverRecordLogin = login }
}

// writeCreateHostingRecord writes the hosting record for a community being
// created, before its profile. An existing record for that key (a resumed
// create) is left alone. Every failure wraps ErrHostingRecordUnavailable, so
// the create fails retryably and the retry resumes the provisioning account.
func (s *communityService) writeCreateHostingRecord(ctx context.Context, communityDID string) error {
	if !strings.HasPrefix(communityDID, "did:plc:") {
		return fmt.Errorf("%w: community DID %q is not did:plc", ErrHostingRecordUnavailable, communityDID)
	}
	if s.serverRecordLogin == nil {
		return fmt.Errorf("%w: server record login not configured (SERVER_HANDLE / SERVER_REPO_PASSWORD)", ErrHostingRecordUnavailable)
	}
	client, err := s.serverRecordLogin(ctx)
	if err != nil {
		return fmt.Errorf("%w: server account login: %w", ErrHostingRecordUnavailable, err)
	}
	_, err = client.GetRecord(ctx, HostingCollection, communityDID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, pds.ErrNotFound) {
		return fmt.Errorf("%w: read hosting record: %w", ErrHostingRecordUnavailable, err)
	}
	record := hostingRecord(communityDID, time.Now().UTC().Format(time.RFC3339))
	if _, _, err := client.PutRecord(ctx, HostingCollection, communityDID, record, ""); err != nil {
		return fmt.Errorf("%w: write hosting record: %w", ErrHostingRecordUnavailable, err)
	}
	return nil
}

// HostingRecord is one indexed social.coves.community.hosting record: the host
// whose repo holds it and the community DID it names.
type HostingRecord struct {
	HostDID      string
	CommunityDID string
	RecordURI    string
	RecordCID    string
}

// HostingRecordRepository stores indexed hosting records and the unhosted
// mark (communities.unhosted_at) a deleted hosting record sets. The mark
// methods touch only the community whose DID is communityDID and whose
// hosted_by_did is hostDID.
type HostingRecordRepository interface {
	UpsertHostingRecord(ctx context.Context, record HostingRecord) error
	DeleteHostingRecord(ctx context.Context, hostDID, communityDID string) error
	HostingRecordExists(ctx context.Context, hostDID, communityDID string) (bool, error)
	// MarkCommunityUnhosted sets unhosted_at unless exempt reports true for the
	// community's stored handle and PDS URL. A community already unhosted
	// keeps its first unhosted_at.
	MarkCommunityUnhosted(ctx context.Context, hostDID, communityDID string, exempt func(handle, pdsURL string) bool) error
	// ClearCommunityUnhosted clears unhosted_at.
	ClearCommunityUnhosted(ctx context.Context, hostDID, communityDID string) error
}
