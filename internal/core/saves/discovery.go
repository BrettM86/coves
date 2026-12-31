package saves

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

// SpaceURI is determined by the enrollment, never by a client or provider.
func SpaceURI(owner syntax.DID) string {
	return "at:space/" + owner.String() + "/social.coves.feed.saves/self"
}

// GrantWork binds a lookup to one grant and enrollment, even across a
// withdrawal or account reinstatement during the provider round trip.
type GrantWork struct {
	OwnerDID       syntax.DID
	Origin         string
	Incarnation    string
	Generation     int64
	GrantSessionID string
}

type Catalogue interface {
	SavesDiscoveryWork(context.Context) ([]GrantWork, error)
	RecordSavesSpace(context.Context, GrantWork, string) error
}

var ErrSpacesUnsupported = errors.New("provider does not support Spaces")

type discoveryRetry struct {
	due      time.Time
	failures int
}

// Discovery runs serially. Resume partway through a slow scan next time
// rather than letting unreachable providers starve later enrollments.
type Discovery struct {
	Catalogue Catalogue
	Lookup    func(context.Context, GrantWork) (string, error)
	next      GrantWork
	retries   map[GrantWork]discoveryRetry
}

// refresh makes an independent, bounded lookup without touching the scanner's
// retry schedule. Only a successful exact lookup can establish absence.
func (d *Discovery) refresh(ctx context.Context, w GrantWork) (bool, error) {
	attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	space, err := d.Lookup(attempt, w)
	if err != nil || space == "" {
		return false, err
	}
	if space != SpaceURI(w.OwnerDID) {
		return false, errors.New("unexpected personal saves Space")
	}
	persist, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if err := d.Catalogue.RecordSavesSpace(persist, w, space); err != nil {
		return false, err
	}
	return true, nil
}

func (d *Discovery) Run(ctx context.Context) error {
	work, err := d.Catalogue.SavesDiscoveryWork(ctx)
	if err != nil {
		return err
	}
	// Selection may temporarily prefer a peer. Keep unexpired deadlines
	// even for unselected grants, and failure counts for due selected work.
	retries := make(map[GrantWork]discoveryRetry, len(work))
	now := time.Now()
	for w, retry := range d.retries {
		if now.Before(retry.due) {
			retries[w] = retry
		}
	}
	for _, w := range work {
		retries[w] = d.retries[w]
	}
	d.retries = retries
	start := max(0, slices.Index(work, d.next))
	d.next = GrantWork{}
	const lookupTimeout, persistTimeout = 10 * time.Second, 5 * time.Second
	var failures error
	for i := range work {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		w := work[(start+i)%len(work)]
		retry := retries[w]
		if time.Now().Before(retry.due) {
			continue
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < lookupTimeout+persistTimeout {
			d.next = w
			break
		}
		attempt, cancel := context.WithTimeout(ctx, lookupTimeout)
		space, err := d.Lookup(attempt, w)
		cancel()
		if err == nil && space != "" {
			persist, stop := context.WithTimeout(ctx, persistTimeout)
			err = d.Catalogue.RecordSavesSpace(persist, w, space)
			stop()
		}
		switch {
		case errors.Is(err, ErrSpacesUnsupported):
			// Recheck for provider upgrades, not on each consent wake.
			retries[w] = discoveryRetry{due: time.Now().Add(24 * time.Hour)}
		case err != nil:
			retry.failures++
			retry.due = time.Now().Add(Backoff(retry.failures))
			retries[w] = retry
			failures = errors.Join(failures, err)
		case space == "":
			retries[w] = discoveryRetry{due: time.Now().Add(time.Minute)}
		default:
			delete(retries, w)
		}
	}
	return failures
}
