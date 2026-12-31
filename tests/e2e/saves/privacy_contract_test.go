//go:build e2e

package saves

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"Coves/tests/testkit"
)

const (
	bookmarkCollection = "social.coves.feed.bookmark"
	commentCollection  = "social.coves.community.comment"
)

type privacyOwner struct {
	account  *testkit.Account
	app      *testkit.AppView
	versions map[string]string
	removed  string // Keep its confirmed version so a lagging delete is distinguishable from a leak.
}

func (f *deliveryFixture) checkPrivacy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	pds := testkit.NewPDS(t)
	a, b := privacyOwner{account: pds.CreateAccount(t)}, privacyOwner{account: pds.CreateAccount(t)}
	owners := []*privacyOwner{&a, &b}
	if a.account.DID == b.account.DID || a.account.DID == f.owner || b.account.DID == f.owner {
		t.Fatal("need two savers distinct from the post author")
	}
	// Capture the public replay cursor before even the unenrolled write.
	stream := testkit.NewFirehose(t, testkit.WithCollections(bookmarkCollection, commentCollection))
	// An absent Space omits viewer fields. Give B an empty Space so the
	// initial false viewer state is meaningful once its import is ready.
	policy := map[string]string{"$type": "com.atproto.personalspace.policy"}
	for _, o := range owners {
		if err := o.account.XRPC().Procedure(ctx, "com.atproto.space.createSpace", map[string]any{"spaceType": "social.coves.feed.saves", "skey": "self", "policy": policy}, nil); err != nil {
			t.Fatalf("cold Space: HTTP %d", testkit.StatusOf(err))
		}
	}
	writer := a.account.XRPC()
	space := "at:space/" + a.account.DID + "/social.coves.feed.saves/self"
	date := time.Now().UTC().Truncate(time.Second)
	key := testkit.TID()
	record := map[string]string{"$type": bookmarkCollection, "subject": f.post, "createdAt": date.Format(time.RFC3339)}
	input := map[string]any{"space": space, "repo": a.account.DID, "collection": bookmarkCollection, "rkey": key, "record": record}
	var ack struct{ URI, CID string }
	if err := writer.Procedure(ctx, "com.atproto.space.createRecord", input, &ack); err != nil || ack.CID == "" || ack.URI != space+"/"+a.account.DID+"/"+bookmarkCollection+"/"+key {
		t.Fatalf("pre-enrollment bookmark not confirmed: HTTP %d", testkit.StatusOf(err))
	}
	anon := f.reader.As("")
	for _, o := range owners {
		token, err := anon.SignInE(ctx, o.account.Handle, o.account.Password)
		if err != nil || token == "" {
			t.Fatal("ordinary saver sign-in failed")
		}
		o.app = anon.As(token)
		o.versions = make(map[string]string)
	}
	posts := []string{f.post}
	for _, title := range []string{"First control", "Second control"} {
		var post struct{ URI string }
		body := map[string]string{"community": f.community, "title": title, "content": title}
		if err := f.reader.Procedure(ctx, "social.coves.community.post.create", body, &post); err != nil || post.URI == "" || slices.Contains(posts, post.URI) {
			t.Fatalf("distinct control post not confirmed: HTTP %d", testkit.StatusOf(err))
		}
		posts = append(posts, post.URI)
	}
	testkit.WaitFor(t, 3*time.Minute, func() (bool, error) {
		page := a.library(t, ctx)
		for _, item := range page.Items {
			if item.Subject != f.post || (item.View.Post.URI != "" && item.View.Post.URI != f.post) {
				t.Fatal("unexpected subject during cold import")
			}
		}
		if page.SyncState != "ready" || len(page.Items) != 1 {
			return false, nil
		}
		item := page.Items[0]
		if !item.SavedAt.Equal(date) || item.SaveVersion == "" {
			t.Fatal("cold import changed date or omitted version")
		}
		a.versions[f.post] = item.SaveVersion
		return true, nil
	}, testkit.WithPollInterval(5*time.Second), testkit.WithDescription("pre-enrollment bookmark imported to ready"))
	b.checkViews(t, ctx, posts, "second owner's empty library")
	for i, o := range owners {
		targets := []string{posts[i+1]}
		if o == &b {
			targets = append(targets, f.post)
		}
		for _, subject := range targets {
			var result struct{ Subject, SaveVersion string }
			if err := o.app.Procedure(ctx, bookmarkCollection+".create", map[string]string{"subject": subject}, &result); err != nil || result.Subject != subject || result.SaveVersion == "" {
				t.Fatalf("owner bookmark not confirmed: HTTP %d", testkit.StatusOf(err))
			}
			o.versions[subject] = result.SaveVersion
		}
	}
	if a.versions[f.post] == b.versions[f.post] {
		t.Fatal("shared subject has the same version across owners")
	}
	check := func(phase string) {
		for _, o := range owners {
			o.checkViews(t, ctx, posts, phase)
		}
		var result struct {
			Posts []struct {
				URI, CID string
				Viewer   map[string]any
			}
		}
		if err := anon.Query(ctx, "social.coves.community.post.get", url.Values{"uris": posts}, &result); err != nil {
			t.Fatalf("anonymous posts: HTTP %d", testkit.StatusOf(err))
		}
		var seen []string
		for _, post := range result.Posts {
			if post.CID == "" {
				t.Fatal("anonymous response missing live post")
			}
			_, saved := post.Viewer["saved"]
			_, savedURI := post.Viewer["savedUri"]
			_, version := post.Viewer["saveVersion"]
			if saved || savedURI || version {
				t.Fatal("anonymous post included private viewer fields")
			}
			seen = append(seen, post.URI)
		}
		if !slices.Equal(seen, posts) {
			t.Fatal("anonymous response missing ordered control posts")
		}
	}
	check("both owners saved")
	remove := map[string]string{"subject": f.post, "saveVersion": b.versions[f.post]}
	err := a.app.Procedure(ctx, bookmarkCollection+".delete", remove, nil)
	var status *testkit.StatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusConflict || status.XRPCError != "StaleVersion" {
		t.Fatalf("expected foreign version rejection: HTTP %d", testkit.StatusOf(err))
	}
	check("after foreign version rejection")
	remove["saveVersion"] = a.versions[f.post]
	if err := a.app.Procedure(ctx, bookmarkCollection+".delete", remove, nil); err != nil {
		t.Fatalf("independent delete: HTTP %d", testkit.StatusOf(err))
	}
	a.removed = f.post
	check("after first owner removed shared subject")
	f.checkPublicPrivacy(t, ctx, pds, stream, owners)
	f.checkFreshImport(t, a, b, posts)
}

type privacyPage struct {
	SyncState, Cursor string
	Items             []struct {
		Subject, SaveVersion string
		SavedAt              time.Time
		View                 struct{ Post bookmarkView }
	}
}

func (o privacyOwner) library(t *testing.T, ctx context.Context) privacyPage {
	t.Helper()
	var page privacyPage
	if err := o.app.Query(ctx, "social.coves.actor.getSaved", nil, &page); err != nil {
		t.Fatalf("owner library: HTTP %d", testkit.StatusOf(err))
	}
	return page
}

func (o privacyOwner) checkViews(t *testing.T, ctx context.Context, posts []string, phase string) {
	t.Helper()
	expected := maps.Clone(o.versions)
	delete(expected, o.removed)
	// Each owner saves each subject at most once, so no other version is valid even in flight.
	checkViewer := func(post bookmarkView) {
		if post.Viewer.SavedURI != nil {
			t.Fatalf("%s: unexpected viewer.savedUri", phase)
		}
		version, owned := o.versions[post.URI]
		if !owned && post.Viewer.Saved != nil && *post.Viewer.Saved {
			t.Fatalf("%s: saved viewer on never-owned post", phase)
		}
		if got := post.Viewer.SaveVersion; got != nil && *got != "" && *got != version {
			t.Fatalf("%s: foreign viewer version", phase)
		}
	}
	testkit.WaitFor(t, 2*time.Minute, func() (bool, error) {
		page := o.library(t, ctx)
		ready := page.SyncState == "ready" && page.Items != nil && page.Cursor == "" && len(page.Items) == len(expected)
		seen := make(map[string]string)
		for _, item := range page.Items {
			version, owned := o.versions[item.Subject]
			if uri := item.View.Post.URI; uri != "" && uri != item.Subject {
				t.Fatalf("%s: library post differs from saved subject", phase)
			}
			if !owned || (item.SaveVersion != "" && item.SaveVersion != version) {
				t.Fatalf("%s: foreign library subject or version", phase)
			}
			checkViewer(item.View.Post)
			if !item.View.Post.matches(item.Subject, item.Subject, item.SaveVersion) {
				ready = false
			}
			seen[item.Subject] = item.SaveVersion
		}
		if !ready || !maps.Equal(seen, expected) {
			return false, nil
		}
		var result struct{ Posts []bookmarkView }
		if err := o.app.Query(ctx, "social.coves.community.post.get", url.Values{"uris": posts}, &result); err != nil {
			t.Fatalf("owner posts: HTTP %d", testkit.StatusOf(err))
		}
		for _, post := range result.Posts {
			checkViewer(post)
		}
		if len(result.Posts) != len(posts) {
			return false, nil
		}
		for i, uri := range posts {
			subject := ""
			if _, saved := expected[uri]; saved {
				subject = uri
			}
			if !result.Posts[i].matches(uri, subject, expected[uri]) {
				return false, nil
			}
		}
		return true, nil
	}, testkit.WithPollInterval(3*time.Second), testkit.WithDescription("%s: exact library and post viewers", phase))
}

// Firehose diagnostics can include raw record bytes on decode failure.
type privacyStreamTest struct{ *testing.T }

func (t privacyStreamTest) Fatalf(string, ...any) {
	t.Fatal("public stream failed before reply control")
}

func (f *deliveryFixture) checkPublicPrivacy(t *testing.T, ctx context.Context, pds *testkit.PDS, stream *testkit.Firehose, owners []*privacyOwner) {
	root := map[string]string{"uri": f.post, "cid": f.postCID}
	replies := make(map[string]string)
	awaitReply := func(feed *testkit.Firehose, did, uri string) {
		control := testkit.MatchAll(testkit.MatchDID(did), testkit.MatchURI(uri), testkit.MatchOperation("create"))
		leak := testkit.MatchCollection(bookmarkCollection)
		event := feed.Await(privacyStreamTest{t}, 30*time.Second, func(e *testkit.Event) bool { return leak(e) || control(e) })
		if leak(event) {
			t.Fatal("bookmark commit on public stream")
		}
	}
	// Jetstream ordering is per repo. Require a later event from each saver,
	// and match a leak immediately rather than buffering it as unrelated.
	for _, o := range owners {
		body := map[string]any{"content": "Public privacy control", "reply": map[string]any{"root": root, "parent": root}}
		var reply struct{ URI string }
		if err := o.app.Procedure(ctx, commentCollection+".create", body, &reply); err != nil || reply.URI == "" {
			t.Fatalf("control reply: HTTP %d", testkit.StatusOf(err))
		}
		replies[reply.URI] = o.account.DID
		awaitReply(stream, o.account.DID, reply.URI)
		for _, collection := range []string{commentCollection, bookmarkCollection} {
			params := url.Values{"repo": {o.account.DID}, "collection": {collection}}
			seenReply := false
			// The PDS returns a cursor even on the last nonempty page.
			for {
				var page struct {
					Records []struct{ URI string }
					Cursor  string
				}
				if err := pds.Anon.Query(ctx, "com.atproto.repo.listRecords", params, &page); err != nil || page.Records == nil {
					t.Fatalf("incomplete public repo inventory: HTTP %d", testkit.StatusOf(err))
				}
				for _, record := range page.Records {
					if collection == bookmarkCollection {
						t.Fatal("bookmark in public repo")
					}
					if seenReply || record.URI != reply.URI {
						t.Fatal("unexpected public reply in saver repo")
					}
					seenReply = true
				}
				if page.Cursor == "" || len(page.Records) == 0 {
					break
				}
				params.Set("cursor", page.Cursor)
			}
			if collection == commentCollection && !seenReply {
				t.Fatal("missing public reply in saver repo")
			}
		}
	}
	// Replay through both persisted controls to cover the first connection's replay-to-live gap.
	replay := testkit.NewFirehose(t, testkit.WithFirehoseCursor(stream.Cursor()), testkit.WithCollections(bookmarkCollection, commentCollection))
	for uri, did := range replies {
		awaitReply(replay, did, uri)
	}
	testkit.WaitFor(t, 30*time.Second, func() (bool, error) {
		var page struct {
			Cursor        string
			Notifications []struct {
				Reason          string
				Author          struct{ DID string }
				Record, Subject struct{ URI string }
			}
		}
		if err := f.reader.Query(ctx, "social.coves.notification.listNotifications", url.Values{"limit": {"100"}}, &page); err != nil {
			t.Fatalf("author notifications: HTTP %d", testkit.StatusOf(err))
		}
		seen := make(map[string]string)
		for _, n := range page.Notifications {
			if n.Reason != "postReply" || n.Subject.URI != f.post || replies[n.Record.URI] != n.Author.DID {
				t.Fatal("unexpected notification to saved post author")
			}
			seen[n.Record.URI] = n.Author.DID
		}
		return page.Cursor == "" && len(page.Notifications) == 2 && maps.Equal(seen, replies), nil
	}, testkit.WithPollInterval(time.Second), testkit.WithDescription("only the two later public replies notified the author"))
}
