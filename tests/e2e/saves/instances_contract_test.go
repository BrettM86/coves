//go:build e2e

package saves

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"Coves/tests/testkit"
)

// TestPrivateBookmarkInstances needs a fresh stack of its own. Only the PDS,
// identity directory and public feeds are common to the two installations.
func TestPrivateBookmarkInstances(t *testing.T) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 26*time.Minute)
	defer cancel()
	b := startDeliveryInstance(t, "INSTANCE_B_")
	// An empty public consumer has no resume cursor. Subscribe before A posts.
	testkit.WaitFor(t, 30*time.Second, func() (bool, error) {
		report, err := b.reader.ConsumerHealth(ctx)
		if err != nil {
			return false, errors.New("B public consumer health unavailable")
		}
		for _, c := range report.Consumers {
			if !c.Connected {
				return false, nil
			}
		}
		return len(report.Consumers) > 0, nil
	}, testkit.WithPollInterval(time.Second), testkit.WithDescription("B subscribed to public records"))
	a := newDeliveryFixture(t)
	if a.reader.BaseURL == b.reader.BaseURL || a.archive == b.archive || a.broker == b.broker || a.debug == b.debug {
		t.Fatal("expected independent AppView origins, private archives and metrics")
	}
	b.account, b.owner, b.post = a.account, a.owner, a.post
	space := "at:space/" + a.owner + "/social.coves.feed.saves/self"
	create := func() spaceBookmark {
		t.Helper()
		r, err := a.directBookmark(ctx, space, a.post, time.Now().UTC().Truncate(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		a.checkInventory(t, ctx, space, map[string]spaceBookmark{a.post: r})
		return r
	}
	original := create()
	versionA := a.waitBookmark(t, ctx, &original, "A before B approval")
	b.checkLoggedOut(t, ctx, b.post)
	var private bool
	err := b.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM saves_authorizations WHERE owner_did=$1)
		OR EXISTS (SELECT FROM saves_enrollment_fences WHERE owner_did=$1)
		OR EXISTS (SELECT FROM saves_records WHERE owner_did=$1)
		OR EXISTS (SELECT FROM saves_grant_sessions WHERE did=$1)`, b.owner).Scan(&private)
	metrics, metricErr := b.daemonMetrics(ctx)
	if err != nil || private || metricErr != nil || metrics["jetstream_spaces_account_connected"] != 1 ||
		metrics["jetstream_spaces_active_notify_registrations"] != 0 || metrics["jetstream_ingest_next_seq"] != 1 {
		t.Fatal("B must be connected but have no owner authorization, private state or delivery before approval")
	}
	approve := func(f *deliveryFixture) {
		t.Helper()
		f.signInStart = time.Now()
		token, err := f.reader.SignInE(ctx, a.account.Handle, a.account.Password)
		if err != nil || token == "" || token == a.reader.Bearer || token == b.reader.Bearer {
			t.Fatal("expected fresh independent ordinary approval")
		}
		f.reader = f.reader.As(token)
	}
	approve(b)
	versionB := b.waitBookmark(t, ctx, &original, "B cold import")
	if versionA == versionB || a.activeGrant(t, ctx) == b.activeGrant(t, ctx) {
		t.Fatal("instances shared a version or grant")
	}
	unsave := func(version string) error {
		return b.reader.Procedure(ctx, bookmarkCollection+".delete", map[string]string{"subject": b.post, "saveVersion": version}, nil)
	}
	var status *testkit.StatusError
	if err := unsave(versionA); !errors.As(err, &status) || status.StatusCode != http.StatusConflict || status.XRPCError != "StaleVersion" {
		t.Fatalf("B did not reject A's foreign version as stale: HTTP %d", testkit.StatusOf(err))
	}
	a.checkInventory(t, ctx, space, map[string]spaceBookmark{a.post: original})
	waitRenewal(t, ctx, a, b)
	a.waitBookmark(t, ctx, &original, "A after renewal")
	logout(t, ctx, a.reader)
	a.checkLoggedOut(t, ctx, a.post)
	var retained bool
	err = a.db.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT FROM saves_grant_sessions WHERE did=$1)
		AND EXISTS (SELECT FROM saves_authorizations WHERE owner_did=$1 AND origin=$2 AND phase='retired' AND expires_at>now())`, a.owner, a.reader.BaseURL).Scan(&retained)
	if err != nil || !retained {
		t.Fatal("logout must end A credentials without ending authorized custody")
	}
	a.checkIndexedInventory(t, ctx, map[string]spaceBookmark{a.post: original}, "A retained after logout")
	a.stopApp(t, ctx)
	frozen := a.instanceCursor(t, ctx)
	if err := unsave(versionB); err != nil {
		t.Fatalf("B unsave after A logout: HTTP %d", testkit.StatusOf(err))
	}
	a.checkInventory(t, ctx, space, nil)
	b.waitBookmark(t, ctx, nil, "B unsaved while A offline")
	// A write through B could update B locally without a functioning callback.
	// Require a new identity from the independent PDS writer before restarting A.
	b.watchArchive(t)
	before := b.instanceCursor(t, ctx)
	replacement := create()
	b.waitDelivery(t, ctx, replacement.Rkey, before, false)
	b.waitBookmark(t, ctx, &replacement, "B live replacement while A offline")
	if a.instanceCursor(t, ctx) != frozen {
		t.Fatal("A checkpoint moved while its reader was stopped")
	}
	a.launch(t)
	approve(a)
	a.waitBookmark(t, ctx, &replacement, "A catch-up after new approval")
	b.waitBookmark(t, ctx, &replacement, "B still authorized after A returned")
	if a.activeGrant(t, ctx) == b.activeGrant(t, ctx) {
		t.Fatal("shared grant after A returned")
	}
	// Refresh the SDK observer after the long renewal wait; do not rely on
	// the original subscription still being open or on matching sequence spaces.
	a.watchArchive(t)
	priorA, priorB := a.instanceCursor(t, ctx), b.instanceCursor(t, ctx)
	body := map[string]string{"space": space, "repo": a.owner, "collection": bookmarkCollection, "rkey": replacement.Rkey}
	if err := a.writer.Procedure(ctx, "com.atproto.space.deleteRecord", body, nil); err != nil {
		t.Fatalf("later PDS delete: HTTP %d", testkit.StatusOf(err))
	}
	a.checkInventory(t, ctx, space, nil)
	a.waitDelivery(t, ctx, replacement.Rkey, priorA, true)
	b.waitDelivery(t, ctx, replacement.Rkey, priorB, true)
	a.waitBookmark(t, ctx, nil, "A final delete")
	b.waitBookmark(t, ctx, nil, "B final delete")
	t.Logf("independent instances elapsed: %s", time.Since(start).Round(time.Second))
}

func (f *deliveryFixture) activeGrant(t *testing.T, ctx context.Context) string {
	t.Helper()
	var id string
	err := f.db.QueryRowContext(ctx, `SELECT grant_session_id FROM saves_authorizations a JOIN saves_grant_sessions g
		ON g.did=a.owner_did AND g.session_id=a.grant_session_id WHERE owner_did=$1 AND origin=$2 AND phase='active'`, f.owner, f.reader.BaseURL).Scan(&id)
	if err != nil || id == "" {
		t.Fatal("no active owner grant for this origin")
	}
	return id
}

func (f *deliveryFixture) instanceCursor(t *testing.T, ctx context.Context) uint64 {
	t.Helper()
	var seq uint64
	err := f.db.QueryRowContext(ctx, `SELECT cursor FROM saves_stream_checkpoints WHERE origin=$1 AND archive_id=$2
		AND (SELECT count(*) FROM saves_stream_checkpoints)=1`, f.reader.BaseURL, f.archive).Scan(&seq)
	if err != nil {
		t.Fatal("expected one independent checkpoint for this origin and daemon")
	}
	return seq
}

func (f *deliveryFixture) waitDelivery(t *testing.T, ctx context.Context, key string, before uint64, removed bool) {
	t.Helper()
	testkit.WaitFor(t, time.Minute, func() (bool, error) {
		e, err := f.observe(ctx, key)
		if err != nil || e.archive != f.archive {
			return false, errors.New("independent archive unavailable or replaced")
		}
		seq := e.createSeq
		if removed {
			seq = e.deleteSeq
		}
		return e.registered && seq > before && f.instanceCursor(t, ctx) >= seq, nil
	}, testkit.WithPollInterval(time.Second), testkit.WithDescription("own checkpoint covering exact private event"))
}

func (f *deliveryFixture) waitBookmark(t *testing.T, ctx context.Context, record *spaceBookmark, phase string) string {
	t.Helper()
	want := map[string]spaceBookmark{}
	var version string
	if record != nil {
		want[f.post] = *record
	}
	testkit.WaitFor(t, 4*time.Minute, func() (bool, error) {
		page := privacyOwner{app: f.reader}.library(t, ctx)
		if page.SyncState != "ready" || page.Cursor != "" || len(page.Items) != len(want) {
			return false, nil
		}
		if record != nil {
			item := page.Items[0]
			if item.Subject != f.post || !item.SavedAt.Equal(record.Value.CreatedAt) || item.SaveVersion == "" {
				return false, nil
			}
			version = item.SaveVersion
		}
		return f.matches(ctx, record != nil)
	}, testkit.WithPollInterval(4*time.Second), testkit.WithDescription("%s: Saved and viewer agree with PDS", phase))
	f.checkIndexedInventory(t, ctx, want, phase)
	return version
}
