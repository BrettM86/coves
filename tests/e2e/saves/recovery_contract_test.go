//go:build e2e

package saves

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"testing"
	"time"

	"Coves/tests/testkit"
)

func (f *deliveryFixture) directBookmark(ctx context.Context, space, subject string, date time.Time) (spaceBookmark, error) {
	r := spaceBookmark{Rkey: testkit.TID(), Collection: bookmarkCollection}
	r.Value.Type, r.Value.Subject, r.Value.CreatedAt = bookmarkCollection, subject, date
	body := map[string]any{"space": space, "repo": f.owner, "collection": bookmarkCollection, "rkey": r.Rkey}
	body["record"] = map[string]string{"$type": bookmarkCollection, "subject": subject, "createdAt": date.Format(time.RFC3339)}
	var ack struct{ URI, CID string }
	if err := f.writer.Procedure(ctx, "com.atproto.space.createRecord", body, &ack); err != nil || ack.CID == "" || ack.URI != space+"/"+f.owner+"/"+bookmarkCollection+"/"+r.Rkey {
		return r, errors.New("direct bookmark not confirmed")
	}
	r.CID = ack.CID
	return r, nil
}

func (f *deliveryFixture) stopApp(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := f.server.Process.Kill(); err != nil {
		t.Fatal("could not interrupt the AppView child")
	}
	err := f.server.Wait()
	f.server = nil
	var exit *exec.ExitError
	if !errors.As(err, &exit) || f.reader.Health(ctx) == nil {
		t.Fatal("expected stopped AppView before offline writes")
	}
}

func (f *deliveryFixture) checkRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 26*time.Minute)
	defer cancel()
	posts := []string{f.post}
	for _, title := range []string{"Offline survivor", "Rapid reversal"} {
		var post struct{ URI string }
		body := map[string]string{"community": f.community, "title": title, "content": title}
		if err := f.reader.Procedure(ctx, "social.coves.community.post.create", body, &post); err != nil || post.URI == "" || slices.Contains(posts, post.URI) {
			t.Fatalf("recovery post: HTTP %d", testkit.StatusOf(err))
		}
		posts = append(posts, post.URI)
	}
	waitRenewal(t, ctx, f)
	space := "at:space/" + f.owner + "/social.coves.feed.saves/self"
	address := func(key string) map[string]any {
		return map[string]any{"space": space, "repo": f.owner, "collection": bookmarkCollection, "rkey": key}
	}
	// Allocate distinct dates before dispatch so even a same-subject reversal
	// has an observable identity in Saved. Only the PDS assigns the CID.
	date := time.Now().UTC().Truncate(time.Second).Add(-5 * time.Second)
	create := func(subject string, offset time.Duration) (spaceBookmark, error) {
		return f.directBookmark(ctx, space, subject, date.Add(offset))
	}
	remove := func(record spaceBookmark) {
		if err := f.writer.Procedure(ctx, "com.atproto.space.deleteRecord", address(record.Rkey), nil); err != nil {
			t.Fatalf("direct delete: HTTP %d", testkit.StatusOf(err))
		}
	}
	observe := func(key string) deliveryEvidence {
		e, err := f.observe(ctx, key)
		if err != nil || e.archive == "" {
			t.Fatal("private archive unavailable")
		}
		return e
	}
	prior := observe("")
	cursor := func() uint64 {
		var n uint64
		if err := f.db.QueryRowContext(ctx, `SELECT cursor FROM saves_stream_checkpoints WHERE origin=$1 AND archive_id=$2`, f.reader.BaseURL, prior.archive).Scan(&n); err != nil {
			t.Fatal("recovery checkpoint unavailable")
		}
		return n
	}
	before := cursor()
	original, err := create(f.post, 0)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 45*time.Second, func() (bool, error) {
		e := observe(original.Rkey)
		if e.archive != prior.archive || e.acceptedUpdates <= prior.acceptedUpdates || e.createSeq <= before || cursor() < e.createSeq {
			return false, nil
		}
		return f.matches(ctx, true)
	}, testkit.WithPollInterval(time.Second), testkit.WithDescription("post-renewal notification, archive, checkpoint and client delivery"))

	f.stopApp(t, ctx)
	frozen := cursor()
	remove(original)
	start := make(chan struct{})
	type result struct {
		record spaceBookmark
		err    error
	}
	results := make(chan result, 2)
	for i, subject := range posts[1:] {
		go func() {
			<-start
			r, err := create(subject, time.Duration(i+1)*time.Second)
			results <- result{r, err}
		}()
	}
	close(start)
	batch := []result{<-results, <-results}
	for _, r := range batch {
		if r.err != nil {
			t.Fatal(r.err)
		}
	}
	kept, reversed := batch[0].record, batch[1].record
	if kept.Value.Subject != posts[1] {
		kept, reversed = reversed, kept
	}
	remove(reversed)
	replacement, err := create(posts[2], 3*time.Second)
	if err != nil || replacement.Rkey == reversed.Rkey {
		t.Fatal("rapid re-save was not a fresh record")
	}
	var through uint64
	testkit.WaitFor(t, time.Minute, func() (bool, error) {
		e := observe(replacement.Rkey)
		through = e.createSeq
		return e.archive == prior.archive && observe(original.Rkey).deleteSeq > frozen && through > frozen, nil
	}, testkit.WithPollInterval(time.Second), testkit.WithDescription("offline delete and re-save archived"))
	if cursor() != frozen {
		t.Fatal("private checkpoint moved without consumer")
	}
	want := map[string]spaceBookmark{posts[1]: kept, posts[2]: replacement}
	f.checkInventory(t, ctx, space, want)
	f.launch(t)
	testkit.WaitFor(t, 2*time.Minute, func() (bool, error) {
		return cursor() >= through, nil
	}, testkit.WithPollInterval(time.Second), testkit.WithDescription("restarted consumer covers offline tail"))
	f.checkRecovered(t, ctx, posts, want, "restart")
	logout(t, ctx, f.reader)
	f.checkLoggedOut(t, ctx, posts[1])
	f.checkInventory(t, ctx, space, want)
	loggedOut := cursor()
	remove(kept)
	gap, err := create(f.post, 4*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	delete(want, posts[1])
	want[f.post] = gap
	f.checkInventory(t, ctx, space, want)
	// Do not let a fresh grant turn the logged-out gap into live delivery.
	testkit.WaitFor(t, 2*time.Minute, func() (bool, error) {
		removed, created := observe(kept.Rkey), observe(gap.Rkey)
		return removed.archive == prior.archive && created.archive == prior.archive &&
			removed.deleteSeq > loggedOut && created.createSeq > loggedOut &&
			cursor() >= max(removed.deleteSeq, created.createSeq), nil
	}, testkit.WithPollInterval(time.Second), testkit.WithDescription("checkpoint covers logged-out delete and create before sign-in"))
	token, err := f.reader.SignInE(ctx, f.account.Handle, f.account.Password)
	if err != nil || token == "" || token == f.reader.Bearer {
		t.Fatal("fresh ordinary OAuth approval failed")
	}
	f.reader = f.reader.As(token)
	f.checkRecovered(t, ctx, posts, want, "sign-in")
	f.checkInventory(t, ctx, space, want)
}

func waitRenewal(t *testing.T, ctx context.Context, instances ...*deliveryFixture) {
	const exchange = `jetstream_spaces_credential_exchanges_total{result="success"}`
	const registration = `jetstream_spaces_notification_registrations_total{result="success"}`
	baseline := make([]map[string]uint64, len(instances))
	for i, f := range instances {
		m, err := f.daemonMetrics(ctx)
		if err != nil || m[exchange] == 0 || m[registration] == 0 {
			t.Fatal("missing original successful Space authorization")
		}
		baseline[i] = m
	}
	// PDS 0.7.3 issues a 600s credential. 7916fc1dad44 renews 48–72s
	// before expiry (JWT seconds truncate). Don't count early reacquisition.
	testkit.WaitFor(t, 11*time.Minute, func() (bool, error) {
		all := true
		for i, f := range instances {
			n, err := f.daemonMetrics(ctx)
			if err != nil || n["jetstream_spaces_active_notify_registrations"] != 1 {
				return false, errors.New("lost sole active notification registration")
			}
			if time.Since(f.signInStart) < 527*time.Second {
				baseline[i] = n
			}
			if n[exchange] <= baseline[i][exchange] || n[registration] <= baseline[i][registration] {
				all = false
			}
		}
		return all, nil
	}, testkit.WithPollInterval(3*time.Second), testkit.WithDescription("natural successful credential and registration renewal"))
	t.Logf("renewal observed for %d instance(s) %s after first sign-in started", len(instances), time.Since(instances[0].signInStart).Round(time.Second))
}

func (f *deliveryFixture) checkInventory(t *testing.T, ctx context.Context, space string, want map[string]spaceBookmark) {
	t.Helper()
	params := url.Values{"space": {space}, "repo": {f.owner}, "collection": {bookmarkCollection}}
	got := make(map[string]spaceBookmark)
	for {
		var page struct {
			Records []spaceBookmark
			Cursor  string
		}
		if err := f.writer.Query(ctx, "com.atproto.space.listRecords", params, &page); err != nil || page.Records == nil {
			t.Fatalf("independent inventory: HTTP %d", testkit.StatusOf(err))
		}
		for _, r := range page.Records {
			if _, duplicate := got[r.Value.Subject]; duplicate {
				t.Fatal("duplicate PDS subject")
			}
			got[r.Value.Subject] = r
		}
		if page.Cursor == "" || len(page.Records) == 0 {
			break
		}
		params.Set("cursor", page.Cursor)
	}
	if !maps.Equal(got, want) {
		t.Fatal("independent inventory differs from acknowledged records")
	}
}

func (f *deliveryFixture) checkRecovered(t *testing.T, ctx context.Context, posts []string, want map[string]spaceBookmark, phase string) {
	t.Helper()
	o := privacyOwner{app: f.reader, versions: make(map[string]string)}
	testkit.WaitFor(t, 4*time.Minute, func() (bool, error) {
		page := o.library(t, ctx)
		if page.SyncState != "ready" {
			return false, nil
		}
		// A known gap may delay readiness, but must never serve stale data as ready.
		if page.Cursor != "" || len(page.Items) != len(want) {
			t.Fatalf("%s: ready library has wrong cardinality", phase)
		}
		for _, item := range page.Items {
			r, ok := want[item.Subject]
			if !ok || o.versions[item.Subject] != "" || item.SaveVersion == "" || !item.SavedAt.Equal(r.Value.CreatedAt) {
				t.Fatalf("%s: stale, duplicate or incorrect ready item", phase)
			}
			o.versions[item.Subject] = item.SaveVersion
		}
		return true, nil
	}, testkit.WithPollInterval(4*time.Second), testkit.WithDescription("%s: ready library matching PDS", phase))
	f.checkIndexedInventory(t, ctx, want, phase)
	o.checkViews(t, ctx, posts, phase)
}

func (f *deliveryFixture) checkIndexedInventory(t *testing.T, ctx context.Context, want map[string]spaceBookmark, phase string) {
	t.Helper()
	// Both client views group by subject and derive versions from this same index.
	rows, err := f.db.QueryContext(ctx, `SELECT subject_uri, rkey, cid, saved_at, space_uri, writer_did, collection
		FROM saves_records JOIN saves_enrollment_fences USING (owner_did, origin, incarnation, generation)
		WHERE owner_did=$1 AND origin=$2`, f.owner, f.reader.BaseURL)
	if err != nil {
		t.Fatalf("%s: cannot query current enrollment records", phase)
	}
	defer func() { _ = rows.Close() }()
	remaining := maps.Clone(want)
	for rows.Next() {
		var subject, key, cid, space, writer, collection string
		var savedAt time.Time
		if err := rows.Scan(&subject, &key, &cid, &savedAt, &space, &writer, &collection); err != nil {
			t.Fatalf("%s: cannot scan indexed record", phase)
		}
		r, ok := remaining[subject]
		if !ok || key != r.Rkey || cid != r.CID || !savedAt.Equal(r.Value.CreatedAt) ||
			space != "at:space/"+f.owner+"/social.coves.feed.saves/self" || writer != f.owner || collection != r.Collection {
			t.Fatalf("%s: duplicate or incorrect indexed record against PDS inventory", phase)
		}
		delete(remaining, subject)
	}
	if rows.Err() != nil || len(remaining) != 0 {
		t.Fatalf("%s: incomplete indexed inventory", phase)
	}
}

func logout(t *testing.T, ctx context.Context, app *testkit.AppView) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, app.BaseURL+"/oauth/logout", nil)
	if err != nil {
		t.Fatal("build ordinary logout")
	}
	req.Header.Set("Authorization", "Bearer "+app.Bearer)
	resp, err := app.HTTP.Do(req)
	if err != nil {
		t.Fatal("ordinary logout failed")
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ordinary logout: HTTP %d", resp.StatusCode)
	}
}

func (f *deliveryFixture) checkLoggedOut(t *testing.T, ctx context.Context, subject string) {
	t.Helper()
	var active bool
	if err := f.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM oauth_sessions WHERE did=$1)`, f.owner).Scan(&active); err != nil || active {
		t.Fatal("could not confirm all owner sessions ended")
	}
	denied := func(err error) {
		t.Helper()
		if testkit.StatusOf(err) != http.StatusUnauthorized {
			t.Fatalf("expected logged-out bearer rejection: HTTP %d", testkit.StatusOf(err))
		}
	}
	denied(f.reader.Query(ctx, "social.coves.actor.getSaved", nil, nil))
	denied(f.reader.Procedure(ctx, bookmarkCollection+".create", map[string]string{"subject": f.post}, nil))
	var result struct{ Posts []bookmarkView }
	if err := f.reader.As("").Query(ctx, "social.coves.community.post.get", url.Values{"uris": {subject}}, &result); err != nil || len(result.Posts) != 1 || result.Posts[0].URI != subject {
		t.Fatalf("public post after logout: HTTP %d", testkit.StatusOf(err))
	}
	v := result.Posts[0].Viewer
	if v.Saved != nil || v.SaveVersion != nil || v.SavedURI != nil {
		t.Fatal("private viewer fields served after logout")
	}
}
