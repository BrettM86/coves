package notifications_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/comments"
	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/internal/core/users"

	"github.com/stretchr/testify/require"
)

type cannedListReader struct {
	notifications.ReadRepository
	page notifications.ListPage
}

func (r cannedListReader) List(context.Context, string, string, int) (notifications.ListPage, error) {
	return r.page, nil
}

type cannedProfiles map[string]*users.User

func (p cannedProfiles) GetByDIDs(context.Context, []string) (map[string]*users.User, error) {
	return p, nil
}

type anonymousPosts map[string]*posts.PostView

func (p anonymousPosts) GetViewsByURIs(context.Context, []string, string) (map[string]*posts.PostView, error) {
	return p, nil
}

type cannedComments map[string]*comments.Comment

func (c cannedComments) GetByURIsBatch(context.Context, []string) (map[string]*comments.Comment, error) {
	return c, nil
}

func (c cannedComments) ActiveLabelsByURIs(context.Context, []string) (map[string][]comments.ContentLabelView, error) {
	return nil, nil
}

// labelledComments serves canned comments plus canned active moderator
// labels keyed by comment URI.
type labelledComments struct {
	cannedComments
	labels map[string][]comments.ContentLabelView
	err    error
}

func (c labelledComments) ActiveLabelsByURIs(context.Context, []string) (map[string][]comments.ContentLabelView, error) {
	if c.err != nil {
		return nil, c.err
	}
	return c.labels, nil
}

func TestListNotifications_OmitsRowsWithUnavailableReferences(t *testing.T) {
	seen := time.Date(2026, time.September, 20, 9, 0, 0, 500000000, time.UTC)
	deleted := seen
	const postURI = "at://did:plc:owner/social.coves.community.postv2/root"
	const parentURI = "at://did:plc:owner/social.coves.community.comment/parent"
	const actorDID = "did:plc:replier"
	post := &posts.PostView{URI: postURI, CID: "bafycurrentroot", Record: map[string]interface{}{"title": "Root title", "content": "Root content"}, Community: &posts.CommunityRef{DID: "did:plc:community", Handle: "community.coves.social", Name: "Community"}}
	baseComments := cannedComments{parentURI: {URI: parentURI, CID: "bafyparent", Content: "Parent reply"}}
	basePosts := anonymousPosts{postURI: post}
	for _, tc := range []struct {
		name                           string
		reason                         notifications.Reason
		recordURI, subjectURI, rootURI string
		posts                          anonymousPosts
		comments                       cannedComments
	}{
		{"missing record", notifications.ReasonPostReply, "at://did:plc:replier/social.coves.community.comment/missing", postURI, postURI, basePosts, baseComments},
		{"missing subject post", notifications.ReasonPostReply, "at://did:plc:replier/social.coves.community.comment/reply", "at://did:plc:owner/social.coves.community.postv2/missing", postURI, basePosts, baseComments},
		{"missing subject comment", notifications.ReasonCommentReply, "at://did:plc:replier/social.coves.community.comment/reply", "at://did:plc:owner/social.coves.community.comment/missing", postURI, basePosts, baseComments},
		{"missing root post", notifications.ReasonCommentReply, "at://did:plc:replier/social.coves.community.comment/reply", parentURI, "at://did:plc:owner/social.coves.community.postv2/missing", basePosts, baseComments},
		{"deleted record", notifications.ReasonPostReply, "at://did:plc:replier/social.coves.community.comment/deleted", postURI, postURI, basePosts, cannedComments{parentURI: baseComments[parentURI], "at://did:plc:replier/social.coves.community.comment/deleted": {URI: "at://did:plc:replier/social.coves.community.comment/deleted", CID: "bafydeleted", DeletedAt: &deleted}}},
		{"deleted subject comment", notifications.ReasonCommentReply, "at://did:plc:replier/social.coves.community.comment/reply", parentURI, postURI, basePosts, cannedComments{parentURI: {URI: parentURI, CID: "bafyparent", DeletedAt: &deleted}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const healthyURI = "at://did:plc:replier/social.coves.community.comment/healthy"
			const replyURI = "at://did:plc:replier/social.coves.community.comment/reply"
			cs := cannedComments{healthyURI: {URI: healthyURI, CID: "bafyhealthy", Content: "Healthy reply"}, replyURI: {URI: replyURI, CID: "bafyreply", Content: "Reply"}}
			for uri, comment := range tc.comments {
				cs[uri] = comment
			}
			rows := []notifications.ListedNotification{
				{Reason: notifications.ReasonPostReply, RecordURI: healthyURI, SubjectURI: postURI, RootPostURI: postURI, ActorDID: actorDID, SortAt: seen.Add(time.Minute), RecordCreatedAt: seen},
				{Reason: tc.reason, RecordURI: tc.recordURI, SubjectURI: tc.subjectURI, RootPostURI: tc.rootURI, ActorDID: actorDID, SortAt: seen, RecordCreatedAt: seen},
				{Reason: notifications.ReasonPostReply, RecordURI: replyURI, SubjectURI: postURI, RootPostURI: postURI, ActorDID: actorDID, SortAt: seen.Add(-time.Minute), RecordCreatedAt: seen},
			}
			service := notifications.NewListService(cannedListReader{page: notifications.ListPage{Notifications: rows, Cursor: "next-page", SeenAt: &seen}}, cannedProfiles{actorDID: {DID: actorDID, Handle: "replier.test"}}, tc.posts, cs)
			got, err := service.ListNotifications(context.Background(), "did:plc:owner", "", 50)
			require.NoError(t, err)
			require.Len(t, got.Notifications, 2)
			require.Equal(t, []string{healthyURI, replyURI}, []string{got.Notifications[0].Record.URI, got.Notifications[1].Record.URI})
			require.Equal(t, "next-page", got.Cursor)
			require.Equal(t, "2026-09-20T09:00:00.5Z", got.SeenAt)
		})
	}
	t.Run("all omitted keeps page metadata and empty array", func(t *testing.T) {
		row := notifications.ListedNotification{Reason: notifications.ReasonPostReply, RecordURI: "at://did:plc:replier/social.coves.community.comment/missing", SubjectURI: postURI, RootPostURI: postURI, ActorDID: actorDID, SortAt: seen}
		service := notifications.NewListService(cannedListReader{page: notifications.ListPage{Notifications: []notifications.ListedNotification{row}, Cursor: "next-page", SeenAt: &seen}}, cannedProfiles{actorDID: {DID: actorDID, Handle: "replier.test"}}, basePosts, baseComments)
		got, err := service.ListNotifications(context.Background(), "did:plc:owner", "", 50)
		require.NoError(t, err)
		raw, err := json.Marshal(got)
		require.NoError(t, err)
		require.JSONEq(t, `{"notifications":[],"cursor":"next-page","seenAt":"2026-09-20T09:00:00.5Z"}`, string(raw))
	})
}

type recordingHandler struct {
	mu      *sync.Mutex
	records *[]slog.Record
}

func (h recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h recordingHandler) Handle(_ context.Context, record slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.records = append(*h.records, record.Clone())
	return nil
}

func (h recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h recordingHandler) WithGroup(string) slog.Handler      { return h }

// captureDefaultLogs routes the default slog logger into a recorder for the
// rest of the test. Callers must not use t.Parallel.
func captureDefaultLogs(t *testing.T) func() []slog.Record {
	t.Helper()
	handler := recordingHandler{mu: &sync.Mutex{}, records: &[]slog.Record{}}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() []slog.Record {
		handler.mu.Lock()
		defer handler.mu.Unlock()
		return append([]slog.Record(nil), *handler.records...)
	}
}

func flattenLogAttrs(prefix string, attrs []slog.Attr, into map[string]slog.Value) {
	for _, attr := range attrs {
		value := attr.Value.Resolve()
		if value.Kind() == slog.KindGroup {
			flattenLogAttrs(prefix+attr.Key+".", value.Group(), into)
			continue
		}
		into[prefix+attr.Key] = value
	}
}

func TestListNotifications_LogsOmittedRowCountsWithoutIdentifiers(t *testing.T) {
	seen := time.Date(2026, time.September, 20, 9, 0, 0, 0, time.UTC)
	deleted := seen
	const postURI = "at://did:plc:owner/social.coves.community.postv2/root"
	const parentURI = "at://did:plc:owner/social.coves.community.comment/parent"
	const healthyURI = "at://did:plc:replier/social.coves.community.comment/healthy"
	const replyURI = "at://did:plc:replier/social.coves.community.comment/reply"
	const actorDID = "did:plc:replier"
	post := &posts.PostView{URI: postURI, CID: "bafyroot", Record: map[string]interface{}{"title": "Root title"}}
	profiles := cannedProfiles{actorDID: {DID: actorDID, Handle: "replier.test"}}
	healthy := notifications.ListedNotification{Reason: notifications.ReasonPostReply, RecordURI: healthyURI, SubjectURI: postURI, RootPostURI: postURI, ActorDID: actorDID, SortAt: seen, RecordCreatedAt: seen}

	t.Run("omitted rows produce one warning with counts only", func(t *testing.T) {
		captured := captureDefaultLogs(t)
		rows := []notifications.ListedNotification{
			healthy,
			{Reason: notifications.ReasonPostReply, RecordURI: "at://did:plc:replier/social.coves.community.comment/missing", SubjectURI: postURI, RootPostURI: postURI, ActorDID: actorDID, SortAt: seen, RecordCreatedAt: seen},
			{Reason: notifications.ReasonCommentReply, RecordURI: replyURI, SubjectURI: parentURI, RootPostURI: postURI, ActorDID: actorDID, SortAt: seen, RecordCreatedAt: seen},
		}
		commentViews := cannedComments{
			healthyURI: {URI: healthyURI, CID: "bafyhealthy", Content: "Healthy reply"},
			replyURI:   {URI: replyURI, CID: "bafyreply", Content: "Reply"},
			parentURI:  {URI: parentURI, CID: "bafyparent", DeletedAt: &deleted},
		}
		service := notifications.NewListService(cannedListReader{page: notifications.ListPage{Notifications: rows, Cursor: "next-page"}}, profiles, anonymousPosts{postURI: post}, commentViews)

		got, err := service.ListNotifications(context.Background(), "did:plc:owner", "cursor-in", 50)
		require.NoError(t, err)
		require.Len(t, got.Notifications, 1)

		records := captured()
		require.Len(t, records, 1, "expected exactly one log record for a page with omitted rows")
		record := records[0]
		require.Equal(t, slog.LevelWarn, record.Level)
		attrs := []slog.Attr{}
		record.Attrs(func(attr slog.Attr) bool {
			attrs = append(attrs, attr)
			return true
		})
		flat := map[string]slog.Value{}
		flattenLogAttrs("", attrs, flat)
		counts := map[string]int64{}
		for key, value := range flat {
			require.Equal(t, slog.KindInt64, value.Kind(), "attribute %q must be a count", key)
			counts[key] = value.Int64()
		}
		require.Equal(t, map[string]int64{
			"omitted":                      2,
			"by_reason.postReply":          1,
			"by_reason.commentReply":       1,
			"by_reason.other":              0,
			"by_cause.missing_record":      1,
			"by_cause.deleted_record":      0,
			"by_cause.missing_root":        0,
			"by_cause.missing_subject":     0,
			"by_cause.deleted_subject":     1,
			"by_cause.unrecognized_reason": 0,
			"by_cause.malformed_labels":    0,
		}, counts)
		for _, text := range append([]string{record.Message}, func() []string {
			values := []string{}
			for key, value := range flat {
				values = append(values, key, value.String())
			}
			return values
		}()...) {
			require.NotContains(t, text, "at://")
			require.NotContains(t, text, "did:")
			require.False(t, strings.Contains(text, "cursor-in") || strings.Contains(text, "next-page"), "log must not carry cursors: %q", text)
		}
	})

	t.Run("page without omissions logs nothing", func(t *testing.T) {
		captured := captureDefaultLogs(t)
		service := notifications.NewListService(cannedListReader{page: notifications.ListPage{Notifications: []notifications.ListedNotification{healthy}}}, profiles, anonymousPosts{postURI: post}, cannedComments{healthyURI: {URI: healthyURI, CID: "bafyhealthy", Content: "Healthy reply"}})

		got, err := service.ListNotifications(context.Background(), "did:plc:owner", "", 50)
		require.NoError(t, err)
		require.Len(t, got.Notifications, 1)
		require.Empty(t, captured())
	})
}

// Active moderator content labels (such as the instance's automatic "nsfw")
// must reach the notification's reference views as moderation, beside the
// author's self-labels, so clients can blur the preview. A reference with no
// active labels carries no moderation field.
func TestListNotifications_ReferencesCarryActiveModeratorLabels(t *testing.T) {
	const rootURI = "at://did:plc:owner/social.coves.community.postv2/root"
	const parentURI = "at://did:plc:owner/social.coves.community.comment/parent"
	const replyURI = "at://did:plc:actor/social.coves.community.comment/reply"
	const actorDID = "did:plc:actor"
	const ownerDID = "did:plc:owner"
	at := time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC)
	errLabelLookup := errors.New("comment label lookup unavailable")
	live := func(cid string) notifications.ListedReference {
		return notifications.ListedReference{State: notifications.ReferenceLive, CID: cid}
	}
	removedByModerator := func(cid string) notifications.ListedReference {
		return notifications.ListedReference{State: notifications.ReferenceRemovedByModerator, CID: cid}
	}
	instanceNSFW := &posts.ModerationView{State: "clear", ContentLabels: []posts.ContentLabelView{{
		Value:   "nsfw",
		Sources: []posts.ModerationSourceView{{AuthorityDID: "did:plc:instance", Scope: posts.ModerationScopeView{Kind: "instance"}}},
	}}}
	commentNSFW := []comments.ContentLabelView{{
		Value:   "nsfw",
		Sources: []comments.ModerationSourceView{{AuthorityDID: "did:plc:instance", Scope: comments.ModerationScopeView{Kind: "instance"}}},
	}}
	const wantNSFW = `{"state":"clear","contentLabels":[{"value":"nsfw","sources":[{"authorityDid":"did:plc:instance","scope":{"kind":"instance"}}]}]}`
	nsfwSelfLabel := `{"values":[{"val":"nsfw"}]}`
	// The recipient's own post, self-labelled nsfw and carrying the instance's
	// active nsfw label, as GetViewsByURIs serves it to its author.
	ownLabelledPost := &posts.PostView{
		URI: rootURI, CID: "bafyroot", Author: &posts.AuthorView{DID: ownerDID},
		Record:     map[string]interface{}{"title": "Root", "labels": posts.SelfLabels{Values: []posts.SelfLabel{{Val: "nsfw"}}}},
		Moderation: instanceNSFW,
	}
	// Eleven moderator labels that sort before "nsfw", then "nsfw" last.
	manyLabels := &posts.ModerationView{State: "clear"}
	for _, value := range []string{"label-01", "label-02", "label-03", "label-04", "label-05", "label-06", "label-07", "label-08", "label-09", "label-10", "label-11", "nsfw"} {
		manyLabels.ContentLabels = append(manyLabels.ContentLabels, posts.ContentLabelView{Value: value})
	}
	ownLabelledComment := &comments.Comment{URI: parentURI, CID: "bafyparent", Content: "Parent", CommenterDID: ownerDID, ContentLabels: &nsfwSelfLabel}
	communityRemoval := notifications.ModerationDetail{ModeratorDID: "did:plc:moderator", CommunityDID: "did:plc:community", RemovalScope: notifications.RemovalScopeCommunity, RemovalCode: "rule"}
	postReply := notifications.ListedNotification{
		Reason: notifications.ReasonPostReply, ActorDID: actorDID, RootPostURI: rootURI, RootPost: live("bafyroot"),
		SubjectURI: rootURI, Subject: live("bafyroot"), RecordURI: replyURI, Record: live("bafyreply"), RecordCreatedAt: at, SortAt: at,
	}
	postUpvote := notifications.ListedNotification{
		Reason: notifications.ReasonUpvote, RootPostURI: rootURI, RootPost: live("bafyroot"),
		SubjectURI: rootURI, Subject: live("bafyroot"), UpvoteCount: 1, RecentUpvoterDIDs: []string{"did:plc:voter"}, SortAt: at,
	}
	commentUpvote := notifications.ListedNotification{
		Reason: notifications.ReasonUpvote, RootPostURI: rootURI, RootPost: live("bafyroot"),
		SubjectURI: parentURI, Subject: live("bafyparent"), UpvoteCount: 1, RecentUpvoterDIDs: []string{"did:plc:voter"}, SortAt: at,
	}
	commentReply := notifications.ListedNotification{
		Reason: notifications.ReasonCommentReply, ActorDID: actorDID, RootPostURI: rootURI, RootPost: live("bafyroot"),
		SubjectURI: parentURI, Subject: live("bafyparent"), RecordURI: replyURI, Record: live("bafyreply"), RecordCreatedAt: at, SortAt: at,
	}
	removedOwnPost := notifications.ListedNotification{
		Reason: notifications.ReasonContentRemoved, SubjectURI: rootURI, Subject: removedByModerator("bafyroot"),
		ModerationDetail: communityRemoval, SortAt: at,
	}
	removedOwnComment := notifications.ListedNotification{
		Reason: notifications.ReasonContentRemoved, RootPostURI: rootURI, RootPost: live("bafyroot"),
		SubjectURI: parentURI, Subject: removedByModerator("bafyparent"), ModerationDetail: communityRemoval, SortAt: at,
	}
	restoredOwnPost := notifications.ListedNotification{
		Reason: notifications.ReasonContentRestored, SubjectURI: rootURI, Subject: live("bafyroot"),
		ModerationDetail: communityRemoval, SortAt: at,
	}
	cases := []struct {
		name           string
		row            notifications.ListedNotification
		root           *posts.PostView // replaces the default unlabelled root post
		rootModeration *posts.ModerationView
		parent         *comments.Comment // the comment at parentURI, when the row needs one
		parentLabels   []comments.ContentLabelView
		replyLabels    []comments.ContentLabelView
		labelErr       error // returned by ActiveLabelsByURIs
		field          string
		wantModeration string
		wantLabels     string // the reference's served self-labels, when asserted
		wantErr        error
	}{
		{
			name: "postReply root post with active nsfw label", row: postReply, rootModeration: instanceNSFW, field: "rootPost",
			wantModeration: wantNSFW,
		},
		{
			name: "postReply record comment with active nsfw label", row: postReply, replyLabels: commentNSFW, field: "record",
			wantModeration: wantNSFW,
		},
		{name: "upvote on unlabelled post has no moderation", row: postUpvote, field: "subject"},
		{
			name: "contentRemoved own post removed by community moderator keeps self-labels and nsfw label", row: removedOwnPost,
			root: ownLabelledPost, field: "subject",
			wantModeration: wantNSFW, wantLabels: `{"values":[{"val":"nsfw"}]}`,
		},
		{
			name: "contentRemoved own comment removed by community moderator keeps self-labels and nsfw label", row: removedOwnComment,
			parent: ownLabelledComment, parentLabels: commentNSFW, field: "subject",
			wantModeration: wantNSFW, wantLabels: `{"values":[{"val":"nsfw"}]}`,
		},
		{
			name: "root post nsfw label after ten earlier-sorting labels is served", row: postReply, rootModeration: manyLabels, field: "rootPost",
			wantModeration: `{"state":"clear","contentLabels":[{"value":"label-01"},{"value":"label-02"},{"value":"label-03"},{"value":"label-04"},{"value":"label-05"},{"value":"label-06"},{"value":"label-07"},{"value":"label-08"},{"value":"label-09"},{"value":"label-10"},{"value":"label-11"},{"value":"nsfw"}]}`,
		},
		{
			name: "comment label lookup failure fails the page", row: commentReply,
			parent: &comments.Comment{URI: parentURI, CID: "bafyparent", Content: "Parent"}, labelErr: errLabelLookup,
			wantErr: errLabelLookup,
		},
		{
			name: "upvote on labelled comment", row: commentUpvote,
			parent: &comments.Comment{URI: parentURI, CID: "bafyparent", Content: "Parent", CommenterDID: ownerDID}, parentLabels: commentNSFW, field: "subject",
			wantModeration: wantNSFW,
		},
		{
			name: "commentReply labelled parent subject carries moderation", row: commentReply,
			parent: &comments.Comment{URI: parentURI, CID: "bafyparent", Content: "Parent", CommenterDID: ownerDID}, parentLabels: commentNSFW, field: "subject",
			wantModeration: wantNSFW,
		},
		{
			name: "commentReply unlabelled reply record has no moderation beside labelled parent", row: commentReply,
			parent: &comments.Comment{URI: parentURI, CID: "bafyparent", Content: "Parent", CommenterDID: ownerDID}, parentLabels: commentNSFW, field: "record",
		},
		{
			name: "live contentRestored own post carries nsfw label", row: restoredOwnPost,
			root: ownLabelledPost, field: "subject",
			wantModeration: wantNSFW,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := &posts.PostView{URI: rootURI, CID: "bafyroot", Record: map[string]interface{}{"title": "Root"}, Moderation: tc.rootModeration}
			if tc.root != nil {
				root = tc.root
			}
			commentViews := labelledComments{
				cannedComments: cannedComments{replyURI: {URI: replyURI, CID: "bafyreply", Content: "Reply"}},
				labels:         map[string][]comments.ContentLabelView{},
				err:            tc.labelErr,
			}
			if tc.replyLabels != nil {
				commentViews.labels[replyURI] = tc.replyLabels
			}
			if tc.parent != nil {
				commentViews.cannedComments[parentURI] = tc.parent
			}
			if tc.parentLabels != nil {
				commentViews.labels[parentURI] = tc.parentLabels
			}
			page := notifications.ListPage{Notifications: []notifications.ListedNotification{tc.row}}
			service := notifications.NewListService(cannedListReader{page: page}, cannedProfiles{}, anonymousPosts{rootURI: root}, commentViews)

			got, err := service.ListNotifications(context.Background(), ownerDID, "", 50)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, got.Notifications, 1)
			encoded, err := json.Marshal(got)
			require.NoError(t, err)
			var output struct {
				Notifications []map[string]json.RawMessage `json:"notifications"`
			}
			require.NoError(t, json.Unmarshal(encoded, &output))
			var reference map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(output.Notifications[0][tc.field], &reference), tc.field)
			if tc.wantLabels != "" {
				require.Contains(t, reference, "labels", tc.field+" must carry the author's self-labels")
				require.JSONEq(t, tc.wantLabels, string(reference["labels"]), tc.field)
			}
			if tc.wantModeration == "" {
				require.NotContains(t, reference, "moderation", tc.field)
				return
			}
			require.Contains(t, reference, "moderation", tc.field+" must carry the active moderator labels")
			require.JSONEq(t, tc.wantModeration, string(reference["moderation"]), tc.field)
		})
	}
}

func TestListNotifications_AuthorAggregatorFlag(t *testing.T) {
	seen := time.Date(2026, time.December, 8, 9, 0, 0, 0, time.UTC)
	const postURI = "at://did:plc:owner/social.coves.community.postv2/root"
	const aggregatorDID = "did:plc:aggregator"
	const plainDID = "did:plc:plain"
	const aggregatorReplyURI = "at://did:plc:aggregator/social.coves.community.comment/reply"
	const plainReplyURI = "at://did:plc:plain/social.coves.community.comment/reply"
	post := &posts.PostView{URI: postURI, CID: "bafyroot", Record: map[string]interface{}{"title": "Root title", "content": "Root content"}, Community: &posts.CommunityRef{DID: "did:plc:community", Handle: "community.coves.social", Name: "Community"}}
	rows := []notifications.ListedNotification{
		{Reason: notifications.ReasonPostReply, RecordURI: aggregatorReplyURI, SubjectURI: postURI, RootPostURI: postURI, ActorDID: aggregatorDID, SortAt: seen.Add(time.Minute), RecordCreatedAt: seen},
		{Reason: notifications.ReasonPostReply, RecordURI: plainReplyURI, SubjectURI: postURI, RootPostURI: postURI, ActorDID: plainDID, SortAt: seen, RecordCreatedAt: seen},
	}
	profiles := cannedProfiles{
		aggregatorDID: {DID: aggregatorDID, Handle: "aggregator.test", Aggregator: true},
		plainDID:      {DID: plainDID, Handle: "plain.test"},
	}
	replies := cannedComments{
		aggregatorReplyURI: {URI: aggregatorReplyURI, CID: "bafyaggregatorreply", Content: "Aggregator reply"},
		plainReplyURI:      {URI: plainReplyURI, CID: "bafyplainreply", Content: "Plain reply"},
	}
	service := notifications.NewListService(cannedListReader{page: notifications.ListPage{Notifications: rows, SeenAt: &seen}}, profiles, anonymousPosts{postURI: post}, replies)

	got, err := service.ListNotifications(context.Background(), "did:plc:owner", "", 50)
	require.NoError(t, err)
	require.Len(t, got.Notifications, 2)
	require.NotNil(t, got.Notifications[0].Author)
	require.NotNil(t, got.Notifications[1].Author)
	require.Equal(t, aggregatorDID, got.Notifications[0].Author.DID)
	require.True(t, got.Notifications[0].Author.Aggregator, "an aggregator's notification author must carry the aggregator flag")
	require.Equal(t, plainDID, got.Notifications[1].Author.DID)
	require.False(t, got.Notifications[1].Author.Aggregator, "a plain author must not carry the aggregator flag")
}
