//go:build e2e

package saves

import (
	"context"
	"testing"
	"time"

	"Coves/tests/testkit"
)

// Continue the two-owner privacy scenario: A still has posts[1], B has
// posts[0] and posts[2]. Only A's Space is deleted and recreated.
func (f *deliveryFixture) checkFreshImport(t *testing.T, a, b privacyOwner, posts []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	owner := &deliveryFixture{owner: a.account.DID, writer: a.account.XRPC(), reader: a.app, db: f.db}
	space := "at:space/" + owner.owner + "/social.coves.feed.saves/self"
	observeArchive := func(phase string) string {
		t.Helper()
		id, err := f.archiveID(ctx)
		if err != nil {
			t.Fatalf("%s: daemon getStatus failed: HTTP %d", phase, testkit.StatusOf(err))
		}
		if id == "" {
			t.Fatalf("%s: daemon getStatus omitted archive identity", phase)
		}
		return id
	}
	before := observeArchive("before withdrawal")
	var generation int64
	var archive string
	if err := f.db.QueryRowContext(ctx, `SELECT generation,archive_id FROM saves_enrollment_fences
		JOIN saves_stream_checkpoints USING(origin) WHERE owner_did=$1 AND origin=$2`, owner.owner, a.app.BaseURL).Scan(&generation, &archive); err != nil || archive == "" {
		t.Fatal("missing original enrollment or archive")
	}
	if archive != before {
		t.Fatal("original checkpoint does not match daemon archive")
	}
	write := func(method string, body, result any) {
		t.Helper()
		if err := owner.writer.Procedure(ctx, "com.atproto.space."+method, body, result); err != nil {
			t.Fatalf("independent %s: HTTP %d", method, testkit.StatusOf(err))
		}
	}
	write("deleteSpace", map[string]string{"space": space}, nil)
	testkit.WaitFor(t, 3*time.Minute, func() (bool, error) {
		var erased bool
		err := f.db.QueryRowContext(ctx, `SELECT generation>$3 AND EXISTS
			(SELECT FROM saves_broker_recovery WHERE owner_did=$1 AND origin=$2 AND retry_after>clock_timestamp())
			AND NOT EXISTS
			(SELECT FROM saves_catalogue WHERE owner_did=$1 AND origin=$2 AND generation=$3)
			AND NOT EXISTS (SELECT FROM saves_erasures WHERE owner_did=$1 AND origin=$2 AND generation=$3)
			FROM saves_enrollment_fences WHERE owner_did=$1 AND origin=$2`, owner.owner, a.app.BaseURL, generation).Scan(&erased)
		return erased, err
	}, testkit.WithPollInterval(time.Second), testkit.WithDescription("provider deletion withdrew and erased the original generation"))
	logout(t, ctx, a.app)
	write("createSpace", map[string]any{"spaceType": "social.coves.feed.saves", "skey": "self", "policy": map[string]string{"$type": "com.atproto.personalspace.policy"}}, nil)
	want := make(map[string]spaceBookmark)
	address := func(key string) map[string]any {
		return map[string]any{"space": space, "repo": owner.owner, "collection": bookmarkCollection, "rkey": key}
	}
	create := func(subject string) {
		t.Helper()
		r := spaceBookmark{Rkey: testkit.TID(), Collection: bookmarkCollection}
		r.Value.Type, r.Value.Subject, r.Value.CreatedAt = bookmarkCollection, subject, time.Now().UTC().Truncate(time.Second)
		body := address(r.Rkey)
		body["record"] = map[string]string{"$type": bookmarkCollection, "subject": subject, "createdAt": r.Value.CreatedAt.Format(time.RFC3339)}
		var ack struct{ CID string }
		write("createRecord", body, &ack)
		if ack.CID == "" {
			t.Fatal("unconfirmed independent create")
		}
		r.CID = ack.CID
		want[subject] = r
	}
	create(posts[2])
	owner.checkInventory(t, ctx, space, want)
	token, err := a.app.SignInE(ctx, a.account.Handle, a.account.Password)
	if err != nil || token == "" || token == a.app.Bearer {
		t.Fatal("fresh ordinary approval after erasure failed")
	}
	owner.reader = a.app.As(token)
	var peer struct{ SaveVersion string }
	if err := b.app.Procedure(ctx, bookmarkCollection+".create", map[string]string{"subject": posts[1]}, &peer); err != nil || peer.SaveVersion == "" {
		t.Fatalf("peer create during cooldown: HTTP %d", testkit.StatusOf(err))
	}
	b.versions[posts[1]] = peer.SaveVersion
	b.checkViews(t, ctx, posts, "peer during withdrawal")
	reader := privacyOwner{app: owner.reader}
	testkit.WaitFor(t, 6*time.Minute, func() (bool, error) {
		page := reader.library(t, ctx)
		var eligible bool
		err := f.db.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT FROM saves_broker_recovery
			WHERE owner_did=$1 AND origin=$2 AND retry_after>clock_timestamp())`, owner.owner, a.app.BaseURL).Scan(&eligible)
		if !eligible && (page.SyncState == "ready" || len(page.Items) != 0) {
			t.Fatal("private library exposed during broker cooldown")
		}
		return eligible, err
	}, testkit.WithPollInterval(4*time.Second), testkit.WithDescription("natural broker cooldown"))
	owner.checkRecovered(t, ctx, posts, want, "fresh import")
	// Direct provider writes are asynchronous. Wait for the cardinality change
	// before requiring the exact ready projection and both client views.
	converged := func(phase string) {
		t.Helper()
		owner.checkInventory(t, ctx, space, want)
		testkit.WaitFor(t, 3*time.Minute, func() (bool, error) {
			page := reader.library(t, ctx)
			return page.SyncState == "ready" && len(page.Items) == len(want), nil
		}, testkit.WithPollInterval(3*time.Second), testkit.WithDescription("%s", phase))
		owner.checkRecovered(t, ctx, posts, want, phase)
	}
	create(posts[1])
	converged("create after fresh import")
	if err := b.app.Procedure(ctx, bookmarkCollection+".delete", map[string]string{"subject": posts[1], "saveVersion": peer.SaveVersion}, nil); err != nil {
		t.Fatalf("peer delete: HTTP %d", testkit.StatusOf(err))
	}
	b.removed = posts[1]
	b.checkViews(t, ctx, posts, "peer after fresh import")
	write("deleteRecord", address(want[posts[2]].Rkey), nil)
	delete(want, posts[2])
	converged("delete after fresh import")
	b.checkViews(t, ctx, posts, "peer retained shared subject")
	if observeArchive("after fresh import") != before {
		t.Fatal("shared private archive changed")
	}
}
