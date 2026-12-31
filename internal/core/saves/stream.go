package saves

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

type Frame struct {
	Cursor                                         uint64
	TimeUS                                         int64
	Space, Writer, Operation, Collection, Key, CID string
	Record                                         map[string]any
}

type Change struct {
	Cursor                                                         uint64
	Space, Writer, Operation, Collection, Key, CID, Subject, Issue string
	SavedAt                                                        time.Time
	Reset                                                          bool
}

// RecoveryMarker drops all record data, but a missed sync invalidates the
// last complete view even when the grant cannot currently be verified.
func (c Change) RecoveryMarker() Change {
	return Change{Cursor: c.Cursor, Space: c.Space, Writer: c.Writer, Operation: "recover", Reset: c.Operation == "sync" || c.Reset}
}

type Consumer struct {
	Lookup func(context.Context, string) (GrantWork, error)
	Verify func(context.Context, string) (GrantWork, string, error)
	Apply  func(context.Context, string, GrantWork, Change) (string, error)
	Alert  func()
}

var ErrFenced = errors.New("private Space has withdrawn history")

// Process never passes through errors from the provider, SDK or database.
func (c Consumer) Process(ctx context.Context, archive string, f Frame) (string, error) {
	stop := func() (string, error) { c.Alert(); return "", errors.New("private stream stopped") }
	owner, err := syntax.ParseDID(f.Writer)
	if err != nil || f.Space != SpaceURI(owner) || f.Cursor == 0 || archive == "" {
		return stop()
	}
	lifecycle := false
	switch f.Operation {
	case "identity", "inactive", "active", "verify", "repoRemoved", "spaceDeleted", "accountDeleted":
		lifecycle = true
		fallthrough
	case "sync", "withdrawal":
		if f.Collection != "" || f.Key != "" || f.CID != "" || f.Record != nil {
			return stop()
		}
	case "create", "update", "delete":
		if f.Collection != "social.coves.feed.bookmark" || f.TimeUS <= 0 || (f.Operation == "delete") != (f.CID == "") || (f.Operation == "delete" && f.Record != nil) {
			return stop()
		}
	default:
		return stop()
	}
	var w GrantWork
	var policy string
	if lifecycle && c.Lookup != nil {
		w, err = c.Lookup(ctx, f.Space)
	} else {
		// Keep half the event budget for archive identity and the durable marker.
		verify := ctx
		if deadline, ok := ctx.Deadline(); ok {
			var cancel context.CancelFunc
			verify, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
			defer cancel()
		}
	retries:
		for attempt := 0; ; attempt++ {
			next, p, e := c.Verify(verify, f.Space)
			w.GrantSessionID = next.GrantSessionID
			if attempt > 0 && next != w && !errors.Is(e, ErrFenced) {
				return stop()
			}
			w, policy, err = next, p, e
			if !errors.Is(err, ErrScopeRetry) || attempt == 2 || w.OwnerDID != owner || w.Origin == "" || w.GrantSessionID == "" {
				break
			}
			select {
			case <-verify.Done():
				break retries
			case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
			}
		}
	}
	if w.OwnerDID != owner || w.Origin == "" {
		return stop()
	}
	change := Change{Cursor: f.Cursor, Space: f.Space, Writer: f.Writer, Operation: f.Operation, Collection: f.Collection, Key: f.Key, CID: f.CID}
	switch {
	case errors.Is(err, ErrFenced):
		// Never associate an ambiguous event with a new grant. The store
		// independently verifies withdrawal before moving the global cursor.
		change = Change{Cursor: f.Cursor, Space: f.Space, Writer: f.Writer, Issue: "fenced", Reset: f.Operation == "sync"}
	case lifecycle && err == nil:
	// Lifecycle fences must also work when the Space or grant is gone.
	case w.Generation < 1 || w.Incarnation == "" || f.Operation == "withdrawal":
		return stop()
	case errors.Is(err, ErrScopeRetry) && ctx.Err() == nil:
		change = change.RecoveryMarker()
	case err != nil || w.GrantSessionID == "" || policy != "com.atproto.personalspace.policy":
		return stop()
	case f.Operation != "sync":
		change.Issue = change.validate(f)
	}
	issue, err := c.Apply(ctx, archive, w, change)
	if err != nil {
		return stop()
	}
	return issue, nil
}

func (c *Change) validate(f Frame) string {
	if _, err := syntax.ParseTID(f.Key); err != nil {
		return "invalid_key"
	}
	if f.Operation == "delete" {
		return ""
	}
	if f.Record["$type"] != f.Collection {
		return "invalid_record"
	}
	for key := range f.Record {
		if key != "$type" && key != "subject" && key != "createdAt" {
			return "invalid_record"
		}
	}
	subject, _ := f.Record["subject"].(string)
	uri, err := syntax.ParseATURI(subject)
	if err != nil || !uri.Authority().IsDID() || uri.RecordKey() == "" {
		return "invalid_subject"
	}
	switch uri.Collection() {
	case "social.coves.community.postv2", "social.coves.community.comment", "social.coves.community.post":
	default:
		return "invalid_subject"
	}
	date, _ := f.Record["createdAt"].(string)
	saved, err := syntax.ParseDatetimeTime(date)
	if err != nil || (!strings.HasSuffix(date, "Z") && !strings.HasSuffix(date, "+00:00")) {
		return "invalid_time"
	}
	// Allow ordinary clock drift; replay must never age an invalid save into validity.
	if saved.After(time.UnixMicro(f.TimeUS).Add(24 * time.Hour)) {
		return "future_time"
	}
	c.Subject, c.SavedAt = subject, saved.UTC()
	return ""
}
