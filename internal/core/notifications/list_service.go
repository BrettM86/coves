package notifications

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"Coves/internal/core/blobs"
	"Coves/internal/core/comments"
	"Coves/internal/core/embeds"
	"Coves/internal/core/posts"
	"Coves/internal/core/users"

	"github.com/rivo/uniseg"
)

// ProfileLookup batch-loads indexed profiles.
type ProfileLookup interface {
	GetByDIDs(ctx context.Context, dids []string) (map[string]*users.User, error)
}

// PostViewLookup batch-loads post views.
type PostViewLookup interface {
	GetViewsByURIs(ctx context.Context, uris []string, viewerDID string) (map[string]*posts.PostView, error)
}

// CommentLookup batch-loads comments.
type CommentLookup interface {
	GetByURIsBatch(ctx context.Context, uris []string) (map[string]*comments.Comment, error)
	ActiveLabelsByURIs(ctx context.Context, uris []string) (map[string][]comments.ContentLabelView, error)
}

// ListService serves listNotifications.
type ListService interface {
	ListNotifications(ctx context.Context, recipientDID, cursor string, limit int) (ListNotificationsOutput, error)
}

type listService struct {
	repo          ReadRepository
	profiles      ProfileLookup
	postViews     PostViewLookup
	commentLookup CommentLookup
}

// NewListService builds the listNotifications service.
func NewListService(repo ReadRepository, profiles ProfileLookup, postViews PostViewLookup, commentLookup CommentLookup) ListService {
	return listService{repo: repo, profiles: profiles, postViews: postViews, commentLookup: commentLookup}
}

// hiddenFromRecipient reports whether a hydrated comment is gone for the
// notification recipient. It mirrors the SQL visibility predicate: a deleted
// comment and any recorded hide reason are gone, except an account_ban hide on
// a comment the recipient wrote, which the recipient still sees live.
func hiddenFromRecipient(comment *comments.Comment, recipientDID string) bool {
	if comment.DeletedAt != nil {
		return true
	}
	if comment.HideReason == nil {
		return false
	}
	return *comment.HideReason != comments.HideReasonAccountBan || comment.CommenterDID != recipientDID
}

func (s listService) ListNotifications(ctx context.Context, recipientDID, cursor string, limit int) (ListNotificationsOutput, error) {
	page, err := s.repo.List(ctx, recipientDID, cursor, limit)
	if err != nil {
		return ListNotificationsOutput{}, fmt.Errorf("list notifications: %w", err)
	}
	output := ListNotificationsOutput{Notifications: make([]NotificationView, 0, len(page.Notifications)), Cursor: page.Cursor}
	if page.SeenAt != nil {
		output.SeenAt = notificationTime(*page.SeenAt)
	}

	var actorDIDs, postURIs, commentURIs []string
	actors, postsSeen, commentsSeen := make(map[string]bool), make(map[string]bool), make(map[string]bool)
	add := func(key string, seen map[string]bool, keys *[]string) {
		if key != "" && !seen[key] {
			seen[key] = true
			*keys = append(*keys, key)
		}
	}
	for _, row := range page.Notifications {
		if row.Reason == ReasonUpvote {
			for _, voterDID := range row.RecentUpvoterDIDs {
				add(voterDID, actors, &actorDIDs)
			}
		} else {
			add(row.ActorDID, actors, &actorDIDs)
		}
		if isCommunityBanReason(row.Reason) {
			add(row.ModerationDetail.ModeratorDID, actors, &actorDIDs)
			continue
		}
		if row.Reason == ReasonCommunityInvitation || row.Reason == ReasonCommunityReport {
			continue
		}
		if isContentRemovalReason(row.Reason) && row.ModerationDetail.RemovalScope == RemovalScopeCommunity {
			add(row.ModerationDetail.ModeratorDID, actors, &actorDIDs)
		}
		if isLabelOutcomeReason(row.Reason) && row.ModerationDetail.LabelScope == LabelScopeCommunity {
			add(row.ModerationDetail.ModeratorDID, actors, &actorDIDs)
		}
		if row.RootPostURI != "" && row.RootPost.State == ReferenceLive {
			add(row.RootPostURI, postsSeen, &postURIs)
		}
		switch row.Reason {
		case ReasonUpvote, ReasonContentLabeled, ReasonAppealResolved:
			if row.Subject.State == ReferenceLive {
				if posts.IsPostCollection(posts.CollectionOfPostURI(row.SubjectURI)) {
					add(row.SubjectURI, postsSeen, &postURIs)
				} else {
					add(row.SubjectURI, commentsSeen, &commentURIs)
				}
			}
		case ReasonContentRemoved, ReasonContentRestored:
			// The author sees a subject its community removed, so it is
			// loaded unless deleted or removed by the instance. The recipient
			// is the viewer: GetViewsByURIs returns a community-removed post
			// only to its author.
			if row.Subject.State == ReferenceLive || row.Subject.State == ReferenceRemovedByModerator {
				if posts.IsPostCollection(posts.CollectionOfPostURI(row.SubjectURI)) {
					add(row.SubjectURI, postsSeen, &postURIs)
				} else {
					add(row.SubjectURI, commentsSeen, &commentURIs)
				}
			}
		case ReasonPostReply:
			if row.Record.State == ReferenceLive {
				add(row.RecordURI, commentsSeen, &commentURIs)
			}
			if row.Subject.State == ReferenceLive {
				add(row.SubjectURI, postsSeen, &postURIs)
			}
		case ReasonCommentReply:
			if row.Record.State == ReferenceLive {
				add(row.RecordURI, commentsSeen, &commentURIs)
			}
			if row.Subject.State == ReferenceLive {
				add(row.SubjectURI, commentsSeen, &commentURIs)
			}
		case ReasonMention:
			if row.Record.State == ReferenceLive {
				if posts.IsPostCollection(posts.CollectionOfPostURI(row.RecordURI)) {
					add(row.RecordURI, postsSeen, &postURIs)
				} else {
					add(row.RecordURI, commentsSeen, &commentURIs)
				}
			}
		}
	}

	var profiles map[string]*users.User
	if len(actorDIDs) > 0 {
		profiles, err = s.profiles.GetByDIDs(ctx, actorDIDs)
		if err != nil {
			return ListNotificationsOutput{}, fmt.Errorf("load notification authors: %w", err)
		}
	}
	var postViews map[string]*posts.PostView
	if len(postURIs) > 0 {
		// Hydrate as the recipient: their own posts read as they see them
		// (in a removed community or while restricted), matching the SQL
		// predicate that counted the row; other authors' posts read as anonymous
		// because GetViewsByURIs uses the viewer only for author self-view
		// (authorVisiblePostsJoin). A viewer-dependent filter added there would
		// make this list disagree with the unread count.
		postViews, err = s.postViews.GetViewsByURIs(ctx, postURIs, recipientDID)
		if err != nil {
			return ListNotificationsOutput{}, fmt.Errorf("load notification posts: %w", err)
		}
	}
	thumbnails := make(map[string]struct{ url, alt string }, len(postViews))
	for uri, post := range postViews {
		url, alt := posts.PreviewThumbnail(post)
		thumbnails[uri] = struct{ url, alt string }{url, alt}
	}
	var commentViews map[string]*comments.Comment
	var commentLabels map[string][]comments.ContentLabelView
	if len(commentURIs) > 0 {
		commentViews, err = s.commentLookup.GetByURIsBatch(ctx, commentURIs)
		if err != nil {
			return ListNotificationsOutput{}, fmt.Errorf("load notification comments: %w", err)
		}
		commentLabels, err = s.commentLookup.ActiveLabelsByURIs(ctx, commentURIs)
		if err != nil {
			return ListNotificationsOutput{}, fmt.Errorf("load notification comment labels: %w", err)
		}
	}

	var omissions omittedRows
	for _, row := range page.Notifications {
		if row.Reason == ReasonCommunityInvitation {
			output.Notifications = append(output.Notifications, invitationNotificationView(row, profiles))
			continue
		}
		if row.Reason == ReasonCommunityReport {
			output.Notifications = append(output.Notifications, communityReportNotificationView(row))
			continue
		}
		if isCommunityBanReason(row.Reason) {
			output.Notifications = append(output.Notifications, communityBanNotificationView(row, profiles))
			continue
		}
		record, root := commentViews[row.RecordURI], postViews[row.RootPostURI]
		postMention := row.Reason == ReasonMention && posts.IsPostCollection(posts.CollectionOfPostURI(row.RecordURI))
		// An upvote group and a moderation outcome have no producing record;
		// a moderation outcome has a root post only for a comment subject.
		withRecord := row.Reason != ReasonUpvote && !IsModerationOutcome(row.Reason)
		withRoot := row.RootPostURI != ""
		switch {
		case withRecord && row.Record.State == ReferenceLive && postMention && postViews[row.RecordURI] == nil:
			omissions.add(row.Reason, &omissions.missingRecord)
			continue
		case withRecord && row.Record.State == ReferenceLive && !postMention && record == nil:
			omissions.add(row.Reason, &omissions.missingRecord)
			continue
		// A comment re-created hidden after the row was selected is treated like
		// one deleted before hydration (see hiddenFromRecipient).
		case withRecord && row.Record.State == ReferenceLive && !postMention && hiddenFromRecipient(record, recipientDID):
			omissions.add(row.Reason, &omissions.deletedRecord)
			continue
		case withRoot && row.RootPost.State == ReferenceLive && root == nil:
			omissions.add(row.Reason, &omissions.missingRoot)
			continue
		}
		var recordLabels *posts.SelfLabels
		if withRecord && row.Record.State == ReferenceLive && !postMention {
			if recordLabels, err = notificationCommentLabels(record); err != nil {
				omissions.add(row.Reason, &omissions.malformedLabels)
				continue
			}
		}
		var subject *SubjectView
		switch row.Reason {
		case ReasonUpvote, ReasonContentLabeled, ReasonAppealResolved:
			subject = &SubjectView{URI: row.SubjectURI, CID: row.Subject.CID, Status: referenceStatus(row.Subject.State)}
			if row.Subject.State == ReferenceLive {
				if posts.IsPostCollection(posts.CollectionOfPostURI(row.SubjectURI)) {
					post := postViews[row.SubjectURI]
					if post == nil {
						omissions.add(row.Reason, &omissions.missingSubject)
						continue
					}
					subject.Preview = notificationPostPreview(post)
					subject.Labels = notificationPostLabels(post)
					subject.Moderation = notificationPostModeration(post)
					subject.Thumbnail, subject.ThumbnailAlt = thumbnails[row.SubjectURI].url, thumbnails[row.SubjectURI].alt
				} else {
					comment := commentViews[row.SubjectURI]
					if comment == nil {
						omissions.add(row.Reason, &omissions.missingSubject)
						continue
					}
					if hiddenFromRecipient(comment, recipientDID) {
						omissions.add(row.Reason, &omissions.deletedSubject)
						continue
					}
					if subject.Labels, err = notificationCommentLabels(comment); err != nil {
						omissions.add(row.Reason, &omissions.malformedLabels)
						continue
					}
					subject.Moderation = notificationCommentModeration(commentLabels[row.SubjectURI])
					subject.Preview = notificationExcerpt(comment.Content)
				}
			}
		case ReasonPostReply:
			subject = &SubjectView{URI: row.SubjectURI, CID: row.Subject.CID, Status: referenceStatus(row.Subject.State)}
			if row.Subject.State == ReferenceLive {
				post := postViews[row.SubjectURI]
				if post == nil {
					omissions.add(row.Reason, &omissions.missingSubject)
					continue
				}
				subject.Preview = notificationPostPreview(post)
				subject.Labels = notificationPostLabels(post)
				subject.Moderation = notificationPostModeration(post)
				subject.Thumbnail, subject.ThumbnailAlt = thumbnails[row.SubjectURI].url, thumbnails[row.SubjectURI].alt
			}
		case ReasonCommentReply:
			subject = &SubjectView{URI: row.SubjectURI, CID: row.Subject.CID, Status: referenceStatus(row.Subject.State)}
			if row.Subject.State == ReferenceLive {
				comment := commentViews[row.SubjectURI]
				if comment == nil {
					omissions.add(row.Reason, &omissions.missingSubject)
					continue
				}
				if hiddenFromRecipient(comment, recipientDID) {
					omissions.add(row.Reason, &omissions.deletedSubject)
					continue
				}
				if subject.Labels, err = notificationCommentLabels(comment); err != nil {
					omissions.add(row.Reason, &omissions.malformedLabels)
					continue
				}
				subject.Moderation = notificationCommentModeration(commentLabels[row.SubjectURI])
				subject.Preview = notificationExcerpt(comment.Content)
			}
		case ReasonContentRemoved, ReasonContentRestored:
			subject = &SubjectView{URI: row.SubjectURI, CID: row.Subject.CID, Status: referenceStatus(row.Subject.State)}
			if err := contentRemovalSubject(subject, row, recipientDID, postViews, commentViews, commentLabels, thumbnails); err != nil {
				omissions.add(row.Reason, &omissions.malformedLabels)
				continue
			}
		case ReasonMention:
			// Mentions have no subject reference.
		default:
			omissions.add(row.Reason, &omissions.unrecognizedReason)
			continue
		}

		var rootView *RootPostView
		if withRoot {
			rootView = &RootPostView{URI: row.RootPostURI, CID: row.RootPost.CID, Status: referenceStatus(row.RootPost.State)}
		}
		if withRoot && row.RootPost.State == ReferenceLive {
			if title := postRecordField(root, "title"); strings.TrimSpace(title) != "" {
				rootView.Title = title
			}
			rootView.Community = root.Community
			rootView.Labels = notificationPostLabels(root)
			rootView.Moderation = notificationPostModeration(root)
			rootView.Thumbnail, rootView.ThumbnailAlt = thumbnails[row.RootPostURI].url, thumbnails[row.RootPostURI].alt
			rootView.Author, rootView.Stats = root.Author, root.Stats
			// A view built without a creation time omits createdAt rather than serving year 1.
			if !root.CreatedAt.IsZero() {
				rootView.CreatedAt = notificationTime(root.CreatedAt)
			}
		}
		view := NotificationView{
			Reason: row.Reason, SortAt: notificationTime(row.SortAt), IsRead: row.IsRead,
			RootPost: rootView, Subject: subject,
		}
		switch {
		case row.Reason == ReasonUpvote:
			view.UpvoteCount = row.UpvoteCount
			for _, voterDID := range row.RecentUpvoterDIDs {
				view.RecentUpvoters = append(view.RecentUpvoters, notificationProfileView(voterDID, profiles))
			}
		case row.Reason == ReasonAppealResolved:
			view.AppealOutcome = row.AppealOutcome
			setLabelScopeFields(&view, row, profiles)
		case row.Reason == ReasonContentLabeled:
			setLabelScopeFields(&view, row, profiles)
		case isContentRemovalReason(row.Reason):
			setContentRemovalFields(&view, row, profiles)
		case withRecord:
			author := notificationProfileView(row.ActorDID, profiles)
			view.Author = &author
			recordView := &RecordView{URI: row.RecordURI, CID: row.Record.CID, Status: referenceStatus(row.Record.State), CreatedAt: notificationTime(row.RecordCreatedAt)}
			if row.Record.State == ReferenceLive {
				if postMention {
					post := postViews[row.RecordURI]
					text, _ := notificationPostText(post)
					recordView.Excerpt = notificationExcerpt(text)
					recordView.Labels = notificationPostLabels(post)
					recordView.Moderation = notificationPostModeration(post)
					recordView.Thumbnail, recordView.ThumbnailAlt = thumbnails[row.RecordURI].url, thumbnails[row.RecordURI].alt
				} else {
					recordView.Excerpt = notificationExcerpt(record.Content)
					recordView.Labels = recordLabels
					recordView.Moderation = notificationCommentModeration(commentLabels[row.RecordURI])
				}
			}
			view.Record = recordView
		}
		stripWithheldText(&view, row)
		output.Notifications = append(output.Notifications, view)
	}
	omissions.log(ctx)
	return output, nil
}

// invitationNotificationView is a communityInvitation: the inviter as its
// author and the inviting community; it has no root post, subject or record.
func invitationNotificationView(row ListedNotification, profiles map[string]*users.User) NotificationView {
	author := notificationProfileView(row.ActorDID, profiles)
	view := NotificationView{
		Reason: row.Reason, SortAt: notificationTime(row.SortAt), IsRead: row.IsRead, Author: &author,
	}
	if row.Community != nil {
		view.Community = &posts.CommunityRef{DID: row.Community.DID, Handle: row.Community.Handle, Name: row.Community.Name}
	}
	return view
}

// communityReportNotificationView is a communityReport: the community whose
// queue holds open reports and undecided community appeals, and their count;
// it names no reporter and has no author, root post, subject or record.
func communityReportNotificationView(row ListedNotification) NotificationView {
	view := NotificationView{
		Reason: row.Reason, SortAt: notificationTime(row.SortAt), IsRead: row.IsRead, ReportCount: row.ReportCount,
	}
	if row.Community != nil {
		view.Community = &posts.CommunityRef{DID: row.Community.DID, Handle: row.Community.Handle, Name: row.Community.Name}
	}
	return view
}

// isCommunityBanReason reports whether reason is communityBanned or
// communityUnbanned.
func isCommunityBanReason(reason Reason) bool {
	return reason == ReasonCommunityBanned || reason == ReasonCommunityUnbanned
}

// communityBanNotificationView is a communityBanned or communityUnbanned: the
// banning community, the ban reason and expiry, and the moderator's profile
// when the moderator is named and indexed; it has no author, root post,
// subject or record.
func communityBanNotificationView(row ListedNotification, profiles map[string]*users.User) NotificationView {
	detail := row.ModerationDetail
	view := NotificationView{
		Reason: row.Reason, SortAt: notificationTime(row.SortAt), IsRead: row.IsRead, BanReason: detail.BanReason,
	}
	if row.Community != nil {
		view.Community = &posts.CommunityRef{DID: row.Community.DID, Handle: row.Community.Handle, Name: row.Community.Name}
	}
	if detail.BanExpiresAt != nil {
		view.BanExpiresAt = notificationTime(*detail.BanExpiresAt)
	}
	if detail.ModeratorDID != "" && profiles[detail.ModeratorDID] != nil {
		moderator := notificationProfileView(detail.ModeratorDID, profiles)
		view.Moderator = &moderator
	}
	return view
}

// contentRemovalSubject fills a contentRemoved or contentRestored subject's
// text, thumbnail, self-labels and moderator labels from the hydrated post or
// comment when SubjectTextVisible allows it, so a preview is never served
// without its labels. A subject that did not hydrate, or a
// comment gone for the recipient, keeps its status and no text: the row still
// tells the author about the removal. It errors only on malformed comment
// self-labels.
func contentRemovalSubject(subject *SubjectView, row ListedNotification, recipientDID string,
	postViews map[string]*posts.PostView, commentViews map[string]*comments.Comment,
	commentLabels map[string][]comments.ContentLabelView, thumbnails map[string]struct{ url, alt string },
) error {
	facts := SubjectTextFacts{
		Reason:          row.Reason,
		State:           row.Subject.State,
		Withheld:        row.Subject.Withheld,
		InstanceRemoved: row.Subject.State == ReferenceRemovedByServerAdmin,
	}
	if posts.IsPostCollection(posts.CollectionOfPostURI(row.SubjectURI)) {
		post := postViews[row.SubjectURI]
		if post == nil {
			return nil
		}
		facts.RecipientIsAuthor = post.Author != nil && post.Author.DID == recipientDID
		if !SubjectTextVisible(facts) {
			return nil
		}
		subject.Preview = notificationPostPreview(post)
		subject.Thumbnail, subject.ThumbnailAlt = thumbnails[row.SubjectURI].url, thumbnails[row.SubjectURI].alt
		subject.Labels = notificationPostLabels(post)
		subject.Moderation = notificationPostModeration(post)
		return nil
	}
	comment := commentViews[row.SubjectURI]
	if comment == nil || hiddenFromRecipient(comment, recipientDID) {
		return nil
	}
	facts.RecipientIsAuthor = comment.CommenterDID == recipientDID
	if !SubjectTextVisible(facts) {
		return nil
	}
	labels, err := notificationCommentLabels(comment)
	if err != nil {
		return err
	}
	subject.Preview = notificationExcerpt(comment.Content)
	subject.Labels = labels
	subject.Moderation = notificationCommentModeration(commentLabels[row.SubjectURI])
	return nil
}

// stripWithheldText clears the text, thumbnail and thumbnail alt of every
// position of view whose item is withheld, and the removal reason of a row
// whose subject is withheld, whatever the row's reason and recipient.
func stripWithheldText(view *NotificationView, row ListedNotification) {
	if view.Subject != nil && row.Subject.Withheld {
		view.Subject.Preview, view.Subject.Thumbnail, view.Subject.ThumbnailAlt = "", "", ""
		view.RemovalReason = ""
	}
	if view.Record != nil && row.Record.Withheld {
		view.Record.Excerpt, view.Record.Thumbnail, view.Record.ThumbnailAlt = "", "", ""
	}
	if view.RootPost != nil && row.RootPost.Withheld {
		view.RootPost.Title, view.RootPost.Thumbnail, view.RootPost.ThumbnailAlt = "", "", ""
	}
}

// setContentRemovalFields sets a contentRemoved or contentRestored view's
// community, removal scope, code and reason as stored, and, for a
// community-scope row only, the moderator when named and indexed.
func setContentRemovalFields(view *NotificationView, row ListedNotification, profiles map[string]*users.User) {
	detail := row.ModerationDetail
	if row.Community != nil {
		view.Community = &posts.CommunityRef{DID: row.Community.DID, Handle: row.Community.Handle, Name: row.Community.Name}
	}
	view.RemovalScope = string(detail.RemovalScope)
	view.RemovalCode = detail.RemovalCode
	view.RemovalReason = detail.RemovalReason
	if detail.RemovalScope == RemovalScopeCommunity && detail.ModeratorDID != "" && profiles[detail.ModeratorDID] != nil {
		moderator := notificationProfileView(detail.ModeratorDID, profiles)
		view.Moderator = &moderator
	}
}

// isLabelOutcomeReason reports whether reason is contentLabeled or
// appealResolved.
func isLabelOutcomeReason(reason Reason) bool {
	return reason == ReasonContentLabeled || reason == ReasonAppealResolved
}

// setLabelScopeFields sets a contentLabeled or appealResolved view's label
// scope, which is instance for a row stored without one, and, for a
// community-scope row only, the community and the moderator when named and
// indexed.
func setLabelScopeFields(view *NotificationView, row ListedNotification, profiles map[string]*users.User) {
	detail := row.ModerationDetail
	if detail.LabelScope != LabelScopeCommunity {
		view.LabelScope = string(LabelScopeInstance)
		return
	}
	view.LabelScope = string(LabelScopeCommunity)
	if row.Community != nil {
		view.Community = &posts.CommunityRef{DID: row.Community.DID, Handle: row.Community.Handle, Name: row.Community.Name}
	}
	if detail.ModeratorDID != "" && profiles[detail.ModeratorDID] != nil {
		moderator := notificationProfileView(detail.ModeratorDID, profiles)
		view.Moderator = &moderator
	}
}

func notificationProfileView(did string, profiles map[string]*users.User) ProfileView {
	view := ProfileView{DID: did}
	if profile := profiles[did]; profile != nil {
		view.Handle = profile.Handle
		if profile.DisplayName != "" {
			view.DisplayName = &profile.DisplayName
		}
		if avatarURL := blobs.HydrateImageURL(blobs.GetImageURLConfig(), profile.PDSURL, profile.DID, profile.AvatarCID, "avatar_small"); avatarURL != "" {
			view.Avatar = &avatarURL
		}
		view.Origin = profile.Origin
		view.OriginUsername = profile.OriginUsername
		view.OriginURL = profile.OriginURL
		view.OriginSoftware = profile.OriginSoftware
		view.Aggregator = profile.Aggregator
	}
	return view
}

func referenceStatus(state ReferenceState) string {
	switch state {
	case ReferenceDeleted:
		return "deleted"
	case ReferenceRemovedByModerator:
		return "removedByModerator"
	case ReferenceRemovedByServerAdmin:
		return "removedByServerAdmin"
	default:
		return ""
	}
}

// omittedRows counts listed rows dropped during hydration. It holds counts
// only, so its log line never carries URIs, DIDs or cursors.
type omittedRows struct {
	total, postReply, commentReply, otherReason                                                   int
	missingRecord, deletedRecord, missingRoot, missingSubject, deletedSubject, unrecognizedReason int
	malformedLabels                                                                               int
}

func (o *omittedRows) add(reason Reason, cause *int) {
	o.total++
	*cause++
	switch reason {
	case ReasonPostReply:
		o.postReply++
	case ReasonCommentReply:
		o.commentReply++
	default:
		o.otherReason++
	}
}

func (o omittedRows) log(ctx context.Context) {
	if o.total == 0 {
		return
	}
	slog.WarnContext(ctx, "notifications: omitted unhydratable rows",
		slog.Int("omitted", o.total),
		slog.Group("by_reason",
			slog.Int(string(ReasonPostReply), o.postReply),
			slog.Int(string(ReasonCommentReply), o.commentReply),
			slog.Int("other", o.otherReason)),
		slog.Group("by_cause",
			slog.Int("missing_record", o.missingRecord),
			slog.Int("deleted_record", o.deletedRecord),
			slog.Int("missing_root", o.missingRoot),
			slog.Int("missing_subject", o.missingSubject),
			slog.Int("deleted_subject", o.deletedSubject),
			slog.Int("unrecognized_reason", o.unrecognizedReason),
			slog.Int("malformed_labels", o.malformedLabels)))
}

func notificationTime(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

func postRecordField(post *posts.PostView, field string) string {
	record, ok := post.Record.(map[string]interface{})
	if !ok {
		return ""
	}
	value, _ := record[field].(string)
	return value
}

// notificationPostText chooses the same source for subjects and post mentions.
// Callers apply their own excerpt rule to the selected text.
func notificationPostText(post *posts.PostView) (text string, isTitle bool) {
	if title := postRecordField(post, "title"); strings.TrimSpace(title) != "" {
		return title, true
	}
	if embed, ok := post.Embed.(map[string]interface{}); ok {
		if kind := embed["$type"]; kind == embeds.TypeImages || kind == embeds.TypeImages+"#view" {
			return "", false
		}
	}
	return postRecordField(post, "content"), false
}

func notificationPostPreview(post *posts.PostView) string {
	text, isTitle := notificationPostText(post)
	if isTitle {
		return text
	}
	return notificationExcerpt(text)
}

func notificationPostLabels(post *posts.PostView) *posts.SelfLabels {
	record, ok := post.Record.(map[string]interface{})
	if !ok {
		return nil
	}
	switch labels := record["labels"].(type) {
	case posts.SelfLabels:
		return boundedNotificationLabels(&labels)
	case *posts.SelfLabels:
		return boundedNotificationLabels(labels)
	default:
		return nil
	}
}

// notificationPostModeration returns a copy of the hydrated post's active
// moderator content labels, all of them, or nil when the post has none. Only a clear view
// with labels is served: a reference with a removal state carries a status.
func notificationPostModeration(post *posts.PostView) *posts.ModerationView {
	if post.Moderation == nil || post.Moderation.State != posts.ModerationViewStateClear || len(post.Moderation.ContentLabels) == 0 {
		return nil
	}
	return &posts.ModerationView{State: posts.ModerationViewStateClear, ContentLabels: append([]posts.ContentLabelView(nil), post.Moderation.ContentLabels...)}
}

// notificationCommentModeration converts a comment's active moderator content
// labels to the notification moderation view, or nil when it has none.
func notificationCommentModeration(labels []comments.ContentLabelView) *posts.ModerationView {
	if len(labels) == 0 {
		return nil
	}
	converted := make([]posts.ContentLabelView, 0, len(labels))
	for _, label := range labels {
		sources := make([]posts.ModerationSourceView, 0, len(label.Sources))
		for _, source := range label.Sources {
			sources = append(sources, posts.ModerationSourceView{
				AuthorityDID: source.AuthorityDID,
				Scope:        posts.ModerationScopeView{Kind: source.Scope.Kind, CommunityDID: source.Scope.CommunityDID},
			})
		}
		converted = append(converted, posts.ContentLabelView{Value: label.Value, Sources: sources})
	}
	return &posts.ModerationView{State: posts.ModerationViewStateClear, ContentLabels: converted}
}

// notificationCommentLabels returns an error when the stored self-labels do
// not decode; the caller omits the row rather than show it unlabelled.
func notificationCommentLabels(comment *comments.Comment) (*posts.SelfLabels, error) {
	if comment.ContentLabels == nil {
		return nil, nil
	}
	var labels posts.SelfLabels
	if err := json.Unmarshal([]byte(*comment.ContentLabels), &labels); err != nil {
		return nil, fmt.Errorf("decode comment self-labels: %w", err)
	}
	return boundedNotificationLabels(&labels), nil
}

func boundedNotificationLabels(labels *posts.SelfLabels) *posts.SelfLabels {
	if labels == nil || len(labels.Values) == 0 {
		return nil
	}
	bounded := &posts.SelfLabels{Values: make([]posts.SelfLabel, 0, min(len(labels.Values), 10))}
	for _, label := range labels.Values {
		if len(label.Val) <= 128 {
			bounded.Values = append(bounded.Values, label)
			if len(bounded.Values) == 10 {
				break
			}
		}
	}
	if len(bounded.Values) == 0 {
		return nil
	}
	return bounded
}

// notificationExcerptMaxGraphemes is the grapheme cluster cap on notification
// excerpts and previews. It matches the excerpt limit in the notification lexicon.
const notificationExcerptMaxGraphemes = 1000

func notificationExcerpt(text string) string {
	clusters := uniseg.NewGraphemes(text)
	for count := 0; count < notificationExcerptMaxGraphemes; count++ {
		if !clusters.Next() {
			return text
		}
	}
	_, end := clusters.Positions()
	return text[:end]
}
