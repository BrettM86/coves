package saves

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

// GrantPause identifies a still-current but temporarily unusable grant.
// It carries no authority to continue the operation.
type GrantPause struct {
	Work  GrantWork
	Cause error
}

func (p *GrantPause) Error() string { return p.Cause.Error() }
func (p *GrantPause) Unwrap() error { return p.Cause }

func (s *SaveService) Unsave(ctx context.Context, owner syntax.DID, session, subject, version string) (PageItem, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	w, release, err := s.lockMutation(ctx, owner, session, subject)
	if err != nil {
		return PageItem{}, err
	}
	defer release()
	uri, err := syntax.ParseATURI(subject)
	if err != nil || !uri.Authority().IsDID() || uri.RecordKey() == "" ||
		(uri.Collection() != "social.coves.community.postv2" && uri.Collection() != "social.coves.community.comment" && uri.Collection() != "social.coves.community.post") {
		return PageItem{}, ErrInvalidSubject
	}
	if version == "" || s.Tokens == (PageTokens{}) {
		return PageItem{}, ErrStaleVersion
	}
	found, err := s.Provisioner.discover(ctx, w, session, ErrScopeRetry)
	if err != nil {
		return PageItem{}, err
	}
	var group Group
	if found {
		group, err = s.Observe(ctx, w, session, subject)
	}
	access := PageService{Access: s.Provisioner.Access}
	if err = access.RecheckGrant(ctx, w, session, err); err != nil {
		return PageItem{}, err
	}
	matched, err := s.matchRemoval(ctx, w, subject, version, group)
	if err = access.RecheckGrant(ctx, w, session, err); err != nil {
		return PageItem{}, err
	}
	for i, id := range matched {
		if err := s.removeBookmark(ctx, w, session, id, i > 0); err != nil {
			return PageItem{}, err
		}
	}
	return PageItem{Subject: subject, SaveVersion: version}, nil
}

// Authenticate the union: an indexed key may already be absent, and a
// confirmed Save may not have reached the stream. Only dispatch present keys.
func (s *SaveService) matchRemoval(ctx context.Context, w GrantWork, subject, version string, group Group) ([]Identity, error) {
	indexed, err := s.Indexed(ctx, w, []string{subject})
	if err != nil {
		return nil, ErrScopeRetry
	}
	known := slices.Clone(indexed[subject])
	for _, id := range known {
		if cid, ok := group.ObservedCIDs[id.Key]; ok && cid != id.CID {
			s.SyncIssue(ctx, w)
			return nil, ErrStaleVersion
		}
	}
	var rejected map[string]bool
	if len(group.Identities) > 0 {
		rejected, err = s.KeyHistory(ctx, w, group.Identities)
		if errors.Is(err, ErrBookmarkConflict) {
			s.SyncIssue(ctx, w)
			return nil, ErrStaleVersion
		}
		if err != nil {
			return nil, ErrScopeRetry
		}
	}
	if group.RejectedRecords > 0 || len(rejected) > 0 {
		s.SyncIssue(ctx, w)
	}
	keys := make(map[string]string, len(known))
	for _, id := range known {
		keys[id.Key] = id.CID
	}
	var present []Identity
	for _, id := range group.Identities {
		if rejected[id.Key] {
			continue
		}
		if cid, ok := keys[id.Key]; ok && cid != id.CID {
			s.SyncIssue(ctx, w)
			return nil, ErrStaleVersion
		}
		delete(keys, id.Key)
		present = append(present, id)
	}
	// Only unobserved indexed keys are absent. Filtering is not removal.
	for key := range keys {
		if _, observed := group.ObservedCIDs[key]; observed {
			return nil, ErrScopeRetry
		}
	}
	return present, s.Tokens.CheckVersion(w, subject, append(known, present...), version)
}

// A definite rejection only settles the call before the first removal. Once
// dispatched, reconcile this key only; never repeat the POST or scan again.
func (s *SaveService) removeBookmark(ctx context.Context, w GrantWork, session string, id Identity, partial bool) error {
	write, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := s.Delete(write, w, session, id.Key)
	cancel()
	access := PageService{Access: s.Provisioner.Access}
	removed := err == nil
	for checks := 0; ; checks++ {
		if grantErr := access.RecheckGrant(ctx, w, session, nil); grantErr != nil {
			pause, paused := errors.AsType[*GrantPause](grantErr)
			if paused && pause.Work != w {
				return ErrGrantReplaced
			}
			uncertain := partial || removed || checks > 0 || errors.Is(err, ErrOutcomeUnknown)
			if uncertain && (paused || errors.Is(grantErr, ErrScopeRetry)) && !errors.Is(grantErr, ErrGrantReplaced) {
				return ErrOutcomeUnknown
			}
			return grantErr
		}
		if removed && err == nil {
			return nil
		}
		if checks == 0 && !errors.Is(err, ErrOutcomeUnknown) {
			if partial {
				return ErrOutcomeUnknown
			}
			return err
		}
		if errors.Is(err, ErrBookmarkConflict) {
			s.SyncIssue(ctx, w)
			return ErrOutcomeUnknown
		}
		if checks >= 3 || ctx.Err() != nil || (checks > 0 && err != nil) {
			return ErrOutcomeUnknown
		}
		if checks > 0 {
			select {
			case <-ctx.Done():
				return ErrOutcomeUnknown
			case <-time.After(time.Duration(checks) * 100 * time.Millisecond):
			}
		}
		removed, err = s.CheckAbsent(ctx, w, session, id)
	}
}
