package saves

import (
	"context"
	"errors"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

var (
	ErrInvalidSubject = errors.New("invalid save subject")
	ErrOutcomeUnknown = errors.New("save outcome unknown")
)

type Provisioner struct {
	Access    PageAccess
	Discovery func(session string) *Discovery
	Visible   func(ctx context.Context, subject, viewer string) (bool, error)
	Create    func(context.Context, GrantWork, string) error
}

// Prepare is for an explicit Save only. A resumed action must supply the
// same ordinary session as a direct Save, not a background discovery grant.
func (p Provisioner) Prepare(ctx context.Context, owner syntax.DID, session, subject string) (GrantWork, error) {
	w, err := p.Access.SavesReadGrant(ctx, owner, session)
	if err != nil {
		return GrantWork{}, err
	}
	if w.OwnerDID != owner {
		return GrantWork{}, ErrScopeRetry
	}
	return p.prepare(ctx, w, session, subject)
}

func (p Provisioner) prepare(ctx context.Context, w GrantWork, session, subject string) (GrantWork, error) {
	uri, err := syntax.ParseATURI(subject)
	if err != nil || !uri.Authority().IsDID() || uri.RecordKey() == "" ||
		(uri.Collection() != "social.coves.community.postv2" && uri.Collection() != "social.coves.community.comment") {
		return GrantWork{}, ErrInvalidSubject
	}
	if err := p.checkVisible(ctx, w, subject); err != nil {
		return GrantWork{}, err
	}
	found, err := p.discover(ctx, w, session, ErrScopeRetry)
	if err != nil {
		return GrantWork{}, err
	}
	if found {
		return w, nil
	}
	if p.Create == nil {
		return GrantWork{}, ErrScopeRetry
	}
	attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = p.Create(attempt, w, session)
	cancel()
	// An unavailable grant read cannot settle a lost create reply. A
	// confirmed denial or replacement still fences the original caller.
	grantErr := (PageService{Access: p.Access}).RecheckGrant(ctx, w, session, nil)
	if grantErr != nil {
		if errors.Is(err, ErrOutcomeUnknown) && errors.Is(grantErr, ErrScopeRetry) && !errors.Is(grantErr, ErrGrantReplaced) {
			return GrantWork{}, ErrOutcomeUnknown
		}
		return GrantWork{}, grantErr
	}
	lookupFailure := ErrScopeRetry
	if errors.Is(err, ErrOutcomeUnknown) {
		lookupFailure = ErrOutcomeUnknown
	} else if err != nil {
		return GrantWork{}, err
	}
	// Success and SpaceAlreadyExists are hints, not proof of the policy.
	// Never repeat the POST, even if the winner is not visible yet.
	found, err = p.discover(ctx, w, session, lookupFailure)
	if err != nil {
		return GrantWork{}, err
	}
	if !found {
		return GrantWork{}, ErrOutcomeUnknown
	}
	return w, nil
}

func (p Provisioner) checkVisible(ctx context.Context, w GrantWork, subject string) error {
	visible, err := p.Visible(ctx, subject, w.OwnerDID.String())
	if err != nil {
		return ErrScopeRetry
	}
	if !visible {
		return ErrInvalidSubject
	}
	return nil
}

func (p Provisioner) discover(ctx context.Context, w GrantWork, session string, lookupFailure error) (bool, error) {
	found, err := p.Discovery(session).refresh(ctx, w)
	if err != nil && !errors.Is(err, ErrSpacesUnsupported) {
		err = lookupFailure
	}
	return found, (PageService{Access: p.Access}).RecheckGrant(ctx, w, session, err)
}
