package saves

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"sync"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

type Bookmark struct{ Key, Subject, CreatedAt string }

const BookmarkCollection = "social.coves.feed.bookmark"

// Use the same record rules for PDS observations and private stream events.
func BookmarkDate(key string, record map[string]any) (time.Time, bool) {
	change := ValidateBookmark(Frame{Key: key, Collection: BookmarkCollection, Record: record})
	return change.SavedAt, change.Issue == ""
}

// ValidateBookmark uses the provider observation time even across a resumed scan.
func ValidateBookmark(f Frame) Change {
	if f.TimeUS == 0 {
		f.TimeUS = time.Now().UnixMicro()
	}
	var change Change
	change.Issue = change.validate(f)
	return change
}

var bookmarkClock = func() *syntax.TIDClock {
	var id [2]byte
	_, _ = rand.Read(id[:])
	return syntax.NewTIDClock(uint(binary.BigEndian.Uint16(id[:]) % 1024))
}()

type SaveService struct {
	Provisioner Provisioner
	Tokens      PageTokens
	Observe     func(context.Context, GrantWork, string, string) (Group, error)
	Create      func(context.Context, GrantWork, string, Bookmark) (string, error)
	Verify      func(context.Context, GrantWork, string, Bookmark) (string, error)
	Delete      func(context.Context, GrantWork, string, string) error
	CheckAbsent func(context.Context, GrantWork, string, Identity) (bool, error)
	Indexed     func(context.Context, GrantWork, []string) (map[string][]Identity, error)
	KeyHistory  func(context.Context, GrantWork, []Identity) (map[string]bool, error)
	SyncIssue   func(context.Context, GrantWork)
	mutations   sync.Map // owner and subject -> completion of the active mutation
}

// Pin the caller before waiting. A new enrollment cannot inherit a queued
// action, even when the ordinary session survives withdrawal.
func (s *SaveService) lockMutation(ctx context.Context, owner syntax.DID, session, subject string) (GrantWork, func(), error) {
	access := PageService{Access: s.Provisioner.Access}
	w, err := access.Access.SavesReadGrant(ctx, owner, session)
	if err != nil {
		return GrantWork{}, nil, err
	}
	if w.OwnerDID != owner {
		return GrantWork{}, nil, ErrScopeRetry
	}
	key := [2]string{owner.String(), subject}
	done := make(chan struct{})
	for {
		active, loaded := s.mutations.LoadOrStore(key, done)
		if !loaded {
			break
		}
		select {
		case <-ctx.Done():
			return GrantWork{}, nil, ErrScopeRetry
		case <-active.(chan struct{}):
		}
	}
	release := func() { s.mutations.Delete(key); close(done) }
	if err := access.RecheckGrant(ctx, w, session, nil); err != nil {
		release()
		return GrantWork{}, nil, err
	}
	return w, release, nil
}

func (s *SaveService) Save(ctx context.Context, owner syntax.DID, session, subject string) (PageItem, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if s.Tokens == (PageTokens{}) {
		return PageItem{}, ErrScopeRetry
	}
	w, release, err := s.lockMutation(ctx, owner, session, subject)
	if err != nil {
		return PageItem{}, err
	}
	defer release()
	if _, err := s.Provisioner.prepare(ctx, w, session, subject); err != nil {
		return PageItem{}, err
	}
	access := PageService{Access: s.Provisioner.Access}
	group, err := s.Observe(ctx, w, session, subject)
	if err = access.RecheckGrant(ctx, w, session, err); err != nil {
		return PageItem{}, err
	}
	err = s.compareProjection(ctx, w, subject, &group)
	if err == nil && len(group.Identities) == 0 {
		err = s.Provisioner.checkVisible(ctx, w, subject)
	}
	if err = access.RecheckGrant(ctx, w, session, err); err != nil {
		return PageItem{}, err
	}
	if len(group.Identities) == 0 {
		group, err = s.create(ctx, w, session, subject)
		if err != nil {
			return PageItem{}, err
		}
	}
	return PageItem{Subject: subject, SavedAt: group.SavedAt, SaveVersion: s.Tokens.Version(w, subject, group.Identities)}, nil
}

// Compare before creating: an acknowledged write is expected to be missing
// from the stream. A reused key, unlike ordinary lag, cannot safely be deleted.
func (s *SaveService) compareProjection(ctx context.Context, w GrantWork, subject string, group *Group) error {
	if len(group.Identities) != 0 {
		rejected, err := s.KeyHistory(ctx, w, group.Identities)
		if err != nil {
			if errors.Is(err, ErrBookmarkConflict) {
				s.SyncIssue(ctx, w)
			}
			return ErrScopeRetry
		}
		if len(rejected) > 0 {
			// An event-time rejection remains invalid even when a later
			// wall-clock check would accept the original timestamp.
			observed := group.Identities
			group.Identities = nil
			group.SavedAt = time.Time{}
			for _, id := range observed {
				if rejected[id.Key] {
					group.RejectedRecords++
					continue
				}
				date, ok := group.ObservedDates[id.Key]
				if !ok {
					return ErrScopeRetry
				}
				if len(group.Identities) == 0 || date.Before(group.SavedAt) {
					group.SavedAt = date
				}
				group.Identities = append(group.Identities, id)
			}
		}
	}
	// Only the private stream counts rejections. A scan can signal trouble
	// without incrementing those totals again on every Save.
	if group.RejectedRecords > 0 {
		s.SyncIssue(ctx, w)
	}
	member, progress, err := s.Provisioner.Access.SavesReadState(ctx, w)
	if err != nil {
		return ErrScopeRetry
	}
	if !member || !progress.Status().Visible {
		return nil
	}
	indexed, err := s.Indexed(ctx, w, []string{subject})
	if err != nil {
		return ErrScopeRetry
	}
	old := indexed[subject]
	if s.Tokens.Version(w, subject, old) == s.Tokens.Version(w, subject, group.Identities) {
		return nil
	}
	current := make(map[string]string, len(group.Identities))
	for _, id := range group.Identities {
		current[id.Key] = id.CID
	}
	for _, id := range old {
		if cid, ok := current[id.Key]; ok && cid != id.CID {
			s.SyncIssue(ctx, w)
			return ErrScopeRetry
		}
	}
	if progress.Status().State == "ready" {
		s.SyncIssue(ctx, w)
	}
	return nil
}

func (s *SaveService) create(ctx context.Context, w GrantWork, session, subject string) (Group, error) {
	now := time.Now().UTC()
	attempt := Bookmark{Key: bookmarkClock.Next().String(), Subject: subject, CreatedAt: now.Format(time.RFC3339Nano)}
	write, cancel := context.WithTimeout(ctx, 10*time.Second)
	cid, err := s.Create(write, w, session, attempt)
	cancel()
	access := PageService{Access: s.Provisioner.Access}
	for checks := 0; ; checks++ {
		grantErr := access.RecheckGrant(ctx, w, session, nil)
		if grantErr != nil {
			pause, paused := errors.AsType[*GrantPause](grantErr)
			if paused && pause.Work != w {
				return Group{}, ErrGrantReplaced
			}
			uncertain := checks > 0 || err == nil || errors.Is(err, ErrOutcomeUnknown)
			if uncertain && (paused || errors.Is(grantErr, ErrScopeRetry)) && !errors.Is(grantErr, ErrGrantReplaced) {
				return Group{}, ErrOutcomeUnknown
			}
			return Group{}, grantErr
		}
		if err == nil && cid != "" {
			return Group{Subject: subject, SavedAt: now, Identities: []Identity{{Key: attempt.Key, CID: cid}}}, nil
		}
		if checks == 0 && err != nil && !errors.Is(err, ErrOutcomeUnknown) {
			return Group{}, err
		}
		if checks > 0 && errors.Is(err, ErrBookmarkConflict) {
			s.SyncIssue(ctx, w)
			return Group{}, ErrOutcomeUnknown
		}
		if checks >= 3 || ctx.Err() != nil || (checks > 0 && err != nil) {
			return Group{}, ErrOutcomeUnknown
		}
		if checks > 0 {
			select {
			case <-ctx.Done():
				return Group{}, ErrOutcomeUnknown
			case <-time.After(time.Duration(checks) * 100 * time.Millisecond):
			}
		}
		cid, err = s.Verify(ctx, w, session, attempt)
	}
}
