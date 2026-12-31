//go:build e2e

package saves

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"
)

// TestPrivateBookmarkDelivery proves direct PDS delivery before exercising
// AppView writes in a separate subtest on the same single-use stack.
func TestPrivateBookmarkDelivery(t *testing.T) {
	start := time.Now()
	f := newDeliveryFixture(t)
	require.NotNil(t, f, "real private delivery fixture is required")
	require.NotEqual(t, f.reader.BaseURL, f.writer.BaseURL, "writer must address the PDS independently")
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	key := syntax.NewTIDNow(0).String()
	var baseline deliveryEvidence
	observe := func(ctx context.Context) deliveryEvidence {
		e, err := f.observe(ctx, key)
		if err != nil {
			t.Fatal("private daemon observation failed")
		}
		return e
	}
	testkit.WaitFor(t, 4*time.Minute, func() (bool, error) {
		baseline = observe(ctx)
		if !baseline.accountConnected || !baseline.registered || baseline.archive == "" {
			return false, nil
		}
		return f.matches(ctx, false)
	}, testkit.WithPollInterval(time.Second), testkit.WithDescription("registered empty library and visible unsaved post"))

	const checkpoint = `SELECT cursor FROM saves_stream_checkpoints WHERE origin=$1 AND archive_id=$2`
	cursor := func(ctx context.Context) uint64 {
		var seq uint64
		if err := f.db.QueryRowContext(ctx, checkpoint, f.reader.BaseURL, baseline.archive).Scan(&seq); err != nil {
			t.Fatal("cannot read the admitted private checkpoint")
		}
		return seq
	}
	const collection = "social.coves.feed.bookmark"
	space := "at:space/" + f.owner + "/social.coves.feed.saves/self"
	address := map[string]any{"space": space, "repo": f.owner, "collection": collection, "rkey": key}

	// Pin only the private checkpoint, not the serving tables. The consumer
	// has a 30s processing deadline; bound the entire pause below that.
	paused, release := context.WithTimeout(ctx, 20*time.Second)
	defer release()
	tx, err := f.db.BeginTx(paused, nil)
	if err != nil {
		t.Fatal("cannot start private checkpoint pause")
	}
	defer func() { _ = tx.Rollback() }()
	var before uint64
	if err := tx.QueryRowContext(paused, checkpoint+" FOR UPDATE", f.reader.BaseURL, baseline.archive).Scan(&before); err != nil {
		t.Fatal("cannot pause admitted private checkpoint")
	}
	address["record"] = map[string]string{"$type": collection, "subject": f.post, "createdAt": time.Now().UTC().Format(time.RFC3339Nano)}
	var ack struct{ URI, CID string }
	if err := f.writer.Procedure(paused, "com.atproto.space.createRecord", address, &ack); err != nil ||
		ack.CID == "" || ack.URI != space+"/"+f.owner+"/"+collection+"/"+key {
		t.Fatal("independent PDS create not confirmed for the requested bookmark")
	}
	var created deliveryEvidence
	testkit.WaitFor(t, 16*time.Second, func() (bool, error) {
		created = observe(paused)
		return created.archive == baseline.archive && created.acceptedUpdates > baseline.acceptedUpdates && created.createSeq > before, nil
	}, testkit.WithDescription("accepted notification and exact archive create while paused"))
	testkit.Holds(t, time.Second, func() (bool, error) {
		if cursor(paused) != before {
			return false, nil
		}
		return f.matches(paused, false)
	}, testkit.WithDescription("private checkpoint and both client views unchanged while paused"))
	if err := tx.Rollback(); err != nil {
		t.Fatal("cannot resume private delivery")
	}
	release()
	testkit.WaitFor(t, 30*time.Second, func() (bool, error) {
		if cursor(ctx) < created.createSeq {
			return false, nil
		}
		return f.matches(ctx, true)
	}, testkit.WithDescription("checkpoint covers create and both views agree"))

	prior := observe(ctx)
	priorCursor := cursor(ctx)
	delete(address, "record")
	if err := f.writer.Procedure(ctx, "com.atproto.space.deleteRecord", address, nil); err != nil {
		t.Fatal("independent PDS delete failed")
	}
	testkit.WaitFor(t, 30*time.Second, func() (bool, error) {
		removed := observe(ctx)
		if removed.archive != baseline.archive || removed.acceptedUpdates <= prior.acceptedUpdates ||
			removed.deleteSeq <= priorCursor || cursor(ctx) < removed.deleteSeq {
			return false, nil
		}
		return f.matches(ctx, false)
	}, testkit.WithDescription("new notification, archive delete, covering checkpoint and both views cleared"))
	testkit.Holds(t, time.Second, func() (bool, error) {
		return f.matches(ctx, false)
	}, testkit.WithDescription("deleted bookmark stays absent"))
	t.Logf("private delivery contract elapsed: %s", time.Since(start).Round(time.Millisecond))
	t.Run("Writes", f.checkWrites)
	// Only this owner's Space may contribute to the renewal counters.
	t.Run("Recovery", f.checkRecovery)
	t.Run("Privacy", f.checkPrivacy)
}

func (f *deliveryFixture) matches(ctx context.Context, saved bool) (bool, error) {
	var page struct {
		SyncState string
		Items     []struct {
			Subject, SaveVersion string
			View                 struct{ Post struct{ URI string } }
		}
	}
	if err := f.reader.Query(ctx, "social.coves.actor.getSaved", nil, &page); err != nil {
		return false, errors.New("getSaved failed")
	}
	var result struct {
		Posts []struct {
			URI    string
			Viewer struct {
				Saved       *bool
				SaveVersion *string
			}
		}
	}
	if err := f.reader.Query(ctx, "social.coves.community.post.get", url.Values{"uris": {f.post}}, &result); err != nil {
		return false, errors.New("post.get failed")
	}
	if page.SyncState != "ready" || page.Items == nil || len(result.Posts) != 1 || result.Posts[0].URI != f.post {
		return false, nil
	}
	v := result.Posts[0].Viewer
	if v.Saved == nil || *v.Saved != saved {
		return false, nil
	}
	if !saved {
		return len(page.Items) == 0 && v.SaveVersion == nil, nil
	}
	return len(page.Items) == 1 && page.Items[0].Subject == f.post && page.Items[0].View.Post.URI == f.post &&
		v.SaveVersion != nil && *v.SaveVersion != "" && page.Items[0].SaveVersion == *v.SaveVersion, nil
}
