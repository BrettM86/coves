package saves

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

var (
	ErrGrantReplaced    = fmt.Errorf("%w: grant replaced", ErrScopeRetry)
	ErrInvalidCursor    = errors.New("invalid saved cursor")
	ErrStaleVersion     = errors.New("stale save version")
	ErrBookmarkConflict = errors.New("conflicting bookmark identity")
)

type (
	Identity struct{ Key, CID string }
	Group    struct {
		Subject         string
		SavedAt         time.Time
		Identities      []Identity
		ObservedDates   map[string]time.Time
		ObservedCIDs    map[string]string // complete PDS scan, before schema and subject filtering
		RejectedRecords int               // semantic rejections across a complete PDS scan
	}
)

type Position struct {
	SavedAt time.Time
	Key     string
}
type PageItem struct {
	Subject     string
	SavedAt     time.Time
	SaveVersion string
}
type Page struct {
	Verification              int64 `json:"-"`
	Items                     []PageItem
	Cursor, SyncState, Reason string
	Retryable                 bool
}
type PageAccess interface {
	SavesReadGrant(context.Context, syntax.DID, string) (GrantWork, error)
	SavesReadState(context.Context, GrantWork) (bool, Progress, error)
}
type PageService struct {
	Access    PageAccess
	Discovery *Discovery
	Groups    func(context.Context, GrantWork, string, int, Position) ([]Group, Position, error)
	Tokens    PageTokens
}

func publicPage(status SyncStatus) Page {
	p := Page{SyncState: status.State, Retryable: status.Retryable}
	switch status.Reason {
	case "partial":
		p.Reason = "invalid-records"
	case "lag", "sync_failed":
		p.Reason = "provider-unavailable"
	}
	return p
}

// RecheckProjection guards a populated page after hydration. A grant can
// survive a reset that hides or replaces the records used for this page.
func (p *Page) RecheckProjection(member bool, current Progress) error {
	status := current.Status()
	if !member || !status.Visible || current.Verification != p.Verification {
		return ErrScopeRetry
	}
	if p.SyncState == "ready" || status.State != "ready" {
		latest := publicPage(status)
		p.SyncState, p.Reason, p.Retryable = latest.SyncState, latest.Reason, latest.Retryable
	}
	return nil
}

// Read does not infer library emptiness from a filter, cursor or item count.
// Only a ready first page of all subjects can establish an empty library.
func (s PageService) Read(ctx context.Context, did syntax.DID, session, filter string, limit int, cursor string) (Page, error) {
	page, _, err := s.ReadWithGrant(ctx, did, session, filter, limit, cursor)
	return page, err
}

// ReadWithGrant keeps the exact authorization separate from page data so a
// caller can hydrate and recheck it without selecting a replacement grant.
func (s PageService) ReadWithGrant(ctx context.Context, did syntax.DID, session, filter string, limit int, cursor string) (Page, GrantWork, error) {
	w, err := s.Access.SavesReadGrant(ctx, did, session)
	if err != nil {
		return Page{}, GrantWork{}, err
	}
	if w.OwnerDID != did {
		return Page{}, GrantWork{}, ErrScopeRetry
	}
	page, err := s.readPage(ctx, w, session, filter, limit, cursor)
	return page, w, err
}

// RecheckGrant gives withdrawal and reconnect precedence over lookup errors.
func (s PageService) RecheckGrant(ctx context.Context, w GrantWork, session string, lookupErr error) error {
	grant, err := s.Access.SavesReadGrant(ctx, w.OwnerDID, session)
	if err != nil {
		return err
	}
	if grant != w {
		return ErrGrantReplaced
	}
	return lookupErr
}

func (s PageService) readPage(ctx context.Context, w GrantWork, session, filter string, limit int, cursor string) (Page, error) {
	if s.Tokens == (PageTokens{}) || limit < 1 || limit > 100 || (filter != "all" && filter != "posts" && filter != "comments") {
		return Page{}, errors.New("invalid saved page request")
	}
	const order = "saved_at-desc,subject_uri-desc"
	var pos Position
	if cursor != "" {
		var err error
		pos, err = s.Tokens.openCursor(w, filter, order, cursor)
		if err != nil {
			return Page{}, err
		}
	}
	// Broker and discovery calls can fail because the grant changed. Let
	// the session check distinguish replacement, logout and paused access.
	member, progress, err := s.Access.SavesReadState(ctx, w)
	if err != nil {
		return Page{}, s.RecheckGrant(ctx, w, session, err)
	}
	if !progress.Authorized {
		return Page{}, ErrScopeRetry
	}
	var page Page
	var absent bool
	switch {
	case !member:
		found, err := s.Discovery.refresh(ctx, w)
		if err != nil {
			return Page{}, s.RecheckGrant(ctx, w, session, err)
		}
		absent = !found
	case progress.Status().Visible:
		groups, next, err := s.Groups(ctx, w, filter, limit, pos)
		if err != nil {
			return Page{}, err
		}
		for _, g := range groups {
			page.Items = append(page.Items, PageItem{Subject: g.Subject, SavedAt: g.SavedAt, SaveVersion: s.Tokens.Version(w, g.Subject, g.Identities)})
		}
		if next != (Position{}) {
			page.Cursor, err = s.Tokens.sealCursor(w, filter, order, next)
			if err != nil {
				return Page{}, err
			}
		}
	}
	// Discovery and grouping can outlive the grant, or race a recovery
	// barrier. Never publish results across either transition.
	known, current, stateErr := s.Access.SavesReadState(ctx, w)
	if err := s.RecheckGrant(ctx, w, session, stateErr); err != nil {
		return Page{}, err
	}
	if !current.Authorized {
		return Page{}, ErrScopeRetry
	}
	if !member || !known {
		if absent && !known && !current.Hidden && !progress.Hidden {
			if progress.Delayed || current.Delayed {
				return publicPage(SyncStatus{State: "delayed", Reason: "lag", Retryable: true}), nil
			}
			return Page{SyncState: "ready"}, nil
		}
		return Page{SyncState: "syncing"}, nil
	}
	status := current.Status()
	result := publicPage(status)
	if status.Visible {
		if !progress.Status().Visible || progress.Verification != current.Verification {
			return Page{}, ErrScopeRetry
		}
		if status.State == "ready" && progress.Status().State != "ready" {
			result = publicPage(progress.Status())
		}
		result.Items, result.Cursor = page.Items, page.Cursor
		result.Verification = current.Verification
	}
	return result, nil
}
