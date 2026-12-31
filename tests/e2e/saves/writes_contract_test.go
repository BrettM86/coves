//go:build e2e

package saves

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"Coves/tests/testkit"

	"golang.org/x/time/rate"
)

type spaceBookmark struct {
	Rkey, CID, Collection string
	Value                 struct {
		Type      string `json:"$type"`
		Subject   string
		CreatedAt time.Time
	}
}

type bookmarkView struct {
	URI    string
	Viewer struct {
		Saved       *bool
		SavedURI    *string
		SaveVersion *string
	}
}

func (v bookmarkView) matches(uri, subject, version string) bool {
	saved := uri == subject
	if v.URI != uri || v.Viewer.Saved == nil || *v.Viewer.Saved != saved {
		return false
	}
	if !saved {
		return v.Viewer.SaveVersion == nil
	}
	return v.Viewer.SaveVersion != nil && *v.Viewer.SaveVersion == version
}

func (f *deliveryFixture) checkWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	first := f.reader
	token, err := first.SignInE(ctx, f.account.Handle, f.account.Password)
	if err != nil || token == "" || token == first.Bearer {
		t.Fatal("expected a distinct second OAuth sign-in")
	}
	second := first.As(token)
	root := map[string]string{"uri": f.post, "cid": f.postCID}
	input := map[string]any{"content": "Public reply", "reply": map[string]any{"root": root, "parent": root}}
	var reply struct{ URI string }
	if err := first.Procedure(ctx, "social.coves.community.comment.create", input, &reply); err != nil || reply.URI == "" || reply.URI == f.post {
		t.Fatalf("public reply not confirmed: HTTP %d", testkit.StatusOf(err))
	}

	// getComments has a separate 20/minute budget across both cases.
	threads := rate.NewLimiter(rate.Every(4*time.Second), 4)
	observe := func(t *testing.T, phase, subject, version string) (spaceBookmark, time.Time) {
		t.Helper()
		const collection = "social.coves.feed.bookmark"
		params := url.Values{"space": {"at:space/" + f.owner + "/social.coves.feed.saves/self"}, "repo": {f.owner}, "collection": {collection}}
		var inventory struct {
			Records []spaceBookmark
			Cursor  *string
		}
		if err := f.writer.Query(ctx, "com.atproto.space.listRecords", params, &inventory); err != nil || inventory.Records == nil || inventory.Cursor != nil {
			t.Fatalf("%s: incomplete independent Space inventory: HTTP %d", phase, testkit.StatusOf(err))
		}
		var record spaceBookmark
		if subject == "" {
			if len(inventory.Records) != 0 {
				t.Fatalf("%s: expected empty Space inventory", phase)
			}
		} else {
			if len(inventory.Records) != 1 {
				t.Fatalf("%s: expected exactly one Space bookmark", phase)
			}
			record = inventory.Records[0]
			if record.Collection != collection || record.Rkey == "" || record.CID == "" || record.Value.Type != collection || record.Value.Subject != subject || record.Value.CreatedAt.IsZero() {
				t.Fatalf("%s: wrong Space bookmark", phase)
			}
		}
		var savedAt time.Time
		testkit.WaitFor(t, 30*time.Second, func() (bool, error) {
			var page struct {
				SyncState string
				Items     []struct {
					Subject, SaveVersion string
					SavedAt              time.Time
					View                 struct{ Post, Comment, Root bookmarkView }
				}
			}
			if err := second.Query(ctx, "social.coves.actor.getSaved", nil, &page); err != nil {
				return false, errors.New("second session getSaved failed")
			}
			if page.SyncState != "ready" || page.Items == nil || len(page.Items) != len(inventory.Records) {
				return false, nil
			}
			if subject != "" {
				item := page.Items[0]
				// PostgreSQL stores microseconds; the Space can retain nanoseconds.
				if item.Subject != subject || item.SaveVersion != version || item.SavedAt.Sub(record.Value.CreatedAt).Abs() >= time.Microsecond {
					return false, nil
				}
				if subject == f.post && item.View.Post.URI != f.post || subject == reply.URI && (item.View.Comment.URI != reply.URI || item.View.Root.URI != f.post) {
					return false, nil
				}
				savedAt = item.SavedAt
			}
			var feed struct{ Feed []struct{ Post bookmarkView } }
			if err := second.Query(ctx, "social.coves.feed.getFeed", url.Values{"scope": {"all"}}, &feed); err != nil {
				return false, errors.New("second session getFeed failed")
			}
			if len(feed.Feed) != 1 || !feed.Feed[0].Post.matches(f.post, subject, version) {
				return false, nil
			}
			if err := threads.Wait(ctx); err != nil {
				return false, err
			}
			var thread struct {
				Post     bookmarkView
				Comments []struct{ Comment bookmarkView }
			}
			if err := second.Query(ctx, "social.coves.community.comment.getComments", url.Values{"post": {f.post}}, &thread); err != nil {
				return false, errors.New("second session getComments failed")
			}
			return thread.Post.matches(f.post, subject, version) && len(thread.Comments) == 1 && thread.Comments[0].Comment.matches(reply.URI, subject, version), nil
		}, testkit.WithPollInterval(time.Second), testkit.WithDescription("%s: second session Saved, feed and thread agree with Space", phase))
		return record, savedAt
	}

	observe(t, "visible unsaved targets", "", "")
	for _, target := range []struct{ name, uri string }{{"Post", f.post}, {"Comment", reply.URI}} {
		t.Run(target.name, func(t *testing.T) {
			write := func(action, version string) string {
				t.Helper()
				body := map[string]string{"subject": target.uri}
				if action == "delete" {
					body["saveVersion"] = version
				}
				var ack struct{ Subject, SaveVersion string }
				err := first.Procedure(ctx, "social.coves.feed.bookmark."+action, body, &ack)
				if err != nil || ack.Subject != target.uri || ack.SaveVersion == "" || version != "" && ack.SaveVersion != version {
					t.Fatalf("bookmark %s not confirmed: HTTP %d", action, testkit.StatusOf(err))
				}
				return ack.SaveVersion
			}
			original := write("create", "")
			before, date := observe(t, "create", target.uri, original)
			write("create", original)
			duplicate, repeatedDate := observe(t, "duplicate", target.uri, original)
			if duplicate != before || !date.Equal(repeatedDate) {
				t.Fatal("duplicate changed the record or save date")
			}
			write("delete", original)
			observe(t, "remove", "", "")
			current := write("create", "")
			replacement, newDate := observe(t, "re-save", target.uri, current)
			if current == original || replacement.Rkey == before.Rkey {
				t.Fatal("re-save reused the removed identity or version")
			}
			stale := map[string]string{"subject": target.uri, "saveVersion": original}
			err := first.Procedure(ctx, "social.coves.feed.bookmark.delete", stale, nil)
			var status *testkit.StatusError
			if !errors.As(err, &status) || status.StatusCode != http.StatusConflict || status.XRPCError != "StaleVersion" {
				t.Fatalf("expected 409 StaleVersion, got HTTP %d", testkit.StatusOf(err))
			}
			survivor, survivingDate := observe(t, "stale delete", target.uri, current)
			if survivor != replacement || !newDate.Equal(survivingDate) {
				t.Fatal("stale delete changed the replacement bookmark")
			}
			write("delete", current)
			observe(t, "remove replacement", "", "")
		})
	}
	// Leave only the original session for Recovery's logged-out interval.
	logout(t, ctx, second)
}
