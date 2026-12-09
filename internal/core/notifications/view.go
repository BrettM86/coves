package notifications

import "Coves/internal/core/posts"

// ListNotificationsOutput is the social.coves.notification.listNotifications response.
type ListNotificationsOutput struct {
	Notifications []NotificationView `json:"notifications"`
	Cursor        string             `json:"cursor,omitempty"`
	SeenAt        string             `json:"seenAt,omitempty"`
}

// NotificationView is social.coves.notification.defs#notificationView.
type NotificationView struct {
	Reason         Reason        `json:"reason"`
	SortAt         string        `json:"sortAt"`
	IsRead         bool          `json:"isRead"`
	RootPost       *RootPostView `json:"rootPost,omitempty"`
	Subject        *SubjectView  `json:"subject,omitempty"`
	Record         *RecordView   `json:"record,omitempty"`
	Author         *ProfileView  `json:"author,omitempty"`
	UpvoteCount    int           `json:"upvoteCount,omitempty"`
	RecentUpvoters []ProfileView `json:"recentUpvoters,omitempty"`
	// Community is the inviting community of a communityInvitation, the
	// community of a communityReport, or the banning community of a
	// communityBanned or communityUnbanned.
	Community *posts.CommunityRef `json:"community,omitempty"`
	// ReportCount is a communityReport's count of open reports and undecided
	// community appeals.
	ReportCount int `json:"reportCount,omitempty"`
	// AppealOutcome is an appealResolved's outcome: granted or denied.
	AppealOutcome string `json:"appealOutcome,omitempty"`
	// BanReason is a communityBanned's ban reason.
	BanReason string `json:"banReason,omitempty"`
	// BanExpiresAt is a communityBanned's ban expiry; empty for a ban
	// without expiry.
	BanExpiresAt string `json:"banExpiresAt,omitempty"`
	// Moderator is the community moderator who banned or unbanned the
	// recipient, or removed, restored or labeled their content, or decided
	// their appeal (community-scope rows only); nil for an inherited change, a
	// moderator since erased, or one with no indexed profile.
	Moderator *ProfileView `json:"moderator,omitempty"`
	// RemovalScope is a contentRemoved or contentRestored's scope.
	RemovalScope string `json:"removalScope,omitempty"`
	// RemovalCode is a contentRemoved or contentRestored's removal code.
	RemovalCode string `json:"removalCode,omitempty"`
	// RemovalReason is a contentRemoved or contentRestored's removal reason.
	RemovalReason string `json:"removalReason,omitempty"`
	// LabelScope is a contentLabeled or appealResolved's label scope:
	// community or instance.
	LabelScope string `json:"labelScope,omitempty"`
}

// RootPostView is the thread's root post.
type RootPostView struct {
	URI          string                `json:"uri"`
	CID          string                `json:"cid"`
	Title        string                `json:"title,omitempty"`
	Community    *posts.CommunityRef   `json:"community,omitempty"`
	Status       string                `json:"status,omitempty"`
	Labels       *posts.SelfLabels     `json:"labels,omitempty"`
	Moderation   *posts.ModerationView `json:"moderation,omitempty"`
	Thumbnail    string                `json:"thumbnail,omitempty"`
	ThumbnailAlt string                `json:"thumbnailAlt,omitempty"`
	Author       *posts.AuthorView     `json:"author,omitempty"`
	CreatedAt    string                `json:"createdAt,omitempty"`
	Stats        *posts.PostStats      `json:"stats,omitempty"`
}

// SubjectView is the recipient's own post or comment.
type SubjectView struct {
	URI          string                `json:"uri"`
	CID          string                `json:"cid"`
	Preview      string                `json:"preview,omitempty"`
	Status       string                `json:"status,omitempty"`
	Labels       *posts.SelfLabels     `json:"labels,omitempty"`
	Moderation   *posts.ModerationView `json:"moderation,omitempty"`
	Thumbnail    string                `json:"thumbnail,omitempty"`
	ThumbnailAlt string                `json:"thumbnailAlt,omitempty"`
}

// RecordView is the record that produced the notification.
type RecordView struct {
	URI          string                `json:"uri"`
	CID          string                `json:"cid"`
	Excerpt      string                `json:"excerpt,omitempty"`
	CreatedAt    string                `json:"createdAt"`
	Status       string                `json:"status,omitempty"`
	Labels       *posts.SelfLabels     `json:"labels,omitempty"`
	Moderation   *posts.ModerationView `json:"moderation,omitempty"`
	Thumbnail    string                `json:"thumbnail,omitempty"`
	ThumbnailAlt string                `json:"thumbnailAlt,omitempty"`
}

// ProfileView is social.coves.actor.defs#profileView.
type ProfileView struct {
	DID            string  `json:"did"`
	Handle         string  `json:"handle,omitempty"`
	DisplayName    *string `json:"displayName,omitempty"`
	Avatar         *string `json:"avatar,omitempty"`
	Origin         string  `json:"origin,omitempty"`
	OriginUsername string  `json:"originUsername,omitempty"`
	OriginURL      string  `json:"originUrl,omitempty"`
	OriginSoftware string  `json:"originSoftware,omitempty"`
	Aggregator     bool    `json:"aggregator,omitempty"`
}
