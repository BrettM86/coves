package notifications

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Only the instance's automatic nsfw label on a post or comment notifies, and
// it notifies the subject's author: the indexed author when known, else the
// repo of a postv2 or comment URI. A legacy post's URI repo is its community,
// so without an indexed author it notifies nobody.
func TestModerationOutcomeFor(t *testing.T) {
	const (
		postURI       = "at://did:plc:postauthor/social.coves.community.postv2/3kpost"
		commentURI    = "at://did:plc:commenter/social.coves.community.comment/3kcomment"
		legacyPostURI = "at://did:plc:community/social.coves.community.post/3klegacy"
		accountURI    = "at://did:plc:member"
		communityURI  = "at://did:plc:community"
	)
	automaticNSFW := func(kind, uri, root, author string) ModerationChange {
		return ModerationChange{
			ActionID: "41", Scope: "instance", SubjectKind: kind, SubjectURI: uri, SubjectCID: "bafyreisubject",
			RootPostURI: root, Action: "label", Automatic: true, LabelValue: "nsfw", AuthorDID: author,
		}
	}
	decided := func(scope, kind, uri, action string) ModerationChange {
		return ModerationChange{
			ActionID: "42", Scope: scope, SubjectKind: kind, SubjectURI: uri, SubjectCID: "bafyreisubject",
			Action: action, ActorDID: "did:plc:moderator",
		}
	}
	adminLabel := automaticNSFW("post", postURI, "", "")
	adminLabel.Automatic = false
	adminLabel.ActorDID = "did:plc:admin"
	nonNSFWLabel := automaticNSFW("post", postURI, "", "")
	nonNSFWLabel.LabelValue = "spam"
	communityLabel := automaticNSFW("post", postURI, "", "")
	communityLabel.Scope = "community"

	for _, test := range []struct {
		name     string
		change   ModerationChange
		want     ModerationOutcome
		notifies bool
	}{
		{"automatic nsfw label on a postv2 notifies its URI repo", automaticNSFW("post", postURI, "", ""), ModerationOutcome{
			Reason: "contentLabeled", RecipientDID: "did:plc:postauthor", SubjectURI: postURI,
			SubjectCID: "bafyreisubject", RootPostURI: "", EventID: "41",
		}, true},
		{"automatic nsfw label on a comment notifies its URI repo and carries the root", automaticNSFW("comment", commentURI, postURI, ""), ModerationOutcome{
			Reason: "contentLabeled", RecipientDID: "did:plc:commenter", SubjectURI: commentURI,
			SubjectCID: "bafyreisubject", RootPostURI: postURI, EventID: "41",
		}, true},
		{"indexed author wins over the URI repo", automaticNSFW("post", postURI, "", "did:plc:indexedauthor"), ModerationOutcome{
			Reason: "contentLabeled", RecipientDID: "did:plc:indexedauthor", SubjectURI: postURI,
			SubjectCID: "bafyreisubject", RootPostURI: "", EventID: "41",
		}, true},
		{"legacy post without an indexed author notifies nobody", automaticNSFW("post", legacyPostURI, "", ""), ModerationOutcome{}, false},
		{"legacy post notifies its indexed author", automaticNSFW("post", legacyPostURI, "", "did:plc:legacyauthor"), ModerationOutcome{
			Reason: "contentLabeled", RecipientDID: "did:plc:legacyauthor", SubjectURI: legacyPostURI,
			SubjectCID: "bafyreisubject", RootPostURI: "", EventID: "41",
		}, true},
		{"admin label", adminLabel, ModerationOutcome{}, false},
		{"automatic label of another value", nonNSFWLabel, ModerationOutcome{}, false},
		{"community-scope automatic nsfw label", communityLabel, ModerationOutcome{}, false},
		{"grant role", decided("community", "account", accountURI, "grant-role"), ModerationOutcome{}, false},
		{"remove role", decided("community", "account", accountURI, "remove-role"), ModerationOutcome{}, false},
		{"instance removes a community", decided("instance", "community", communityURI, "remove"), ModerationOutcome{}, false},
		{"instance bans an account", decided("instance", "account", accountURI, "remove"), ModerationOutcome{}, false},
		{"community removal applied to a comment", decided("community", "comment", commentURI, "apply-removal"), ModerationOutcome{}, false},
		{"community removal retracted from a comment", decided("community", "comment", commentURI, "retract-removal"), ModerationOutcome{}, false},
		{"community removes an account", decided("community", "account", accountURI, "remove"), ModerationOutcome{}, false},
		{"community restores an account", decided("community", "account", accountURI, "restore"), ModerationOutcome{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, notifies := ModerationOutcomeFor(test.change)
			require.Equal(t, test.notifies, notifies)
			assert.Equal(t, test.want, got)
		})
	}
}

// Content removals and restores (PRD §5.1): a community post removal or
// restore notifies the post's author with the community, scope, code, reason
// and moderator; an instance post or comment removal or restore notifies the
// author with instance scope and never names the moderator. Community comment
// removals are chunk 05 and still notify nobody.
func TestModerationOutcomeFor_ContentRemovals(t *testing.T) {
	const (
		postURI       = "at://did:plc:postauthor/social.coves.community.postv2/3kpost"
		commentURI    = "at://did:plc:commenter/social.coves.community.comment/3kcomment"
		legacyPostURI = "at://did:plc:removalcommunity/social.coves.community.post/3klegacy"
		accountURI    = "at://did:plc:member"
		communityURI  = "at://did:plc:removalcommunity"
		spamToken     = "social.coves.moderation.defs#reasonSpam"
	)
	communityRemoval := func(action string) ModerationChange {
		return ModerationChange{
			ActionID: "81", Scope: "community", SubjectKind: "post", SubjectURI: postURI, SubjectCID: "bafyreisubject",
			Action: action, ActorDID: "did:plc:communitymoderator", CommunityDID: "did:plc:removalcommunity",
			Current: true, ContentChanged: true,
			RemovalScope: "community", RemovalCode: "off-topic", RemovalReason: "Not about gardening",
		}
	}
	instanceRemoval := func(kind, uri, root, action string) ModerationChange {
		return ModerationChange{
			ActionID: "82", Scope: "instance", SubjectKind: kind, SubjectURI: uri, SubjectCID: "bafyreisubject",
			RootPostURI: root, Action: action, ActorDID: "did:plc:instanceadmin", CommunityDID: "did:plc:removalcommunity",
			Current: true, ContentChanged: true,
			RemovalScope: "instance", RemovalCode: spamToken, RemovalReason: spamToken,
		}
	}
	legacyWithAuthor := instanceRemoval("post", legacyPostURI, "", "remove")
	legacyWithAuthor.AuthorDID = "did:plc:legacyauthor"
	legacyWithoutAuthor := instanceRemoval("post", legacyPostURI, "", "remove")
	selfRemoval := communityRemoval("remove")
	selfRemoval.ActorDID = "did:plc:postauthor"
	restoreWithoutCID := communityRemoval("restore")
	restoreWithoutCID.SubjectCID = ""
	adminLabel := ModerationChange{
		ActionID: "83", Scope: "instance", SubjectKind: "post", SubjectURI: postURI, SubjectCID: "bafyreisubject",
		Action: "label", LabelValue: "nsfw", ActorDID: "did:plc:instanceadmin",
	}
	decided := func(scope, kind, uri, action string) ModerationChange {
		return ModerationChange{
			ActionID: "84", Scope: scope, SubjectKind: kind, SubjectURI: uri, SubjectCID: "bafyreisubject",
			Action: action, ActorDID: "did:plc:instanceadmin", Current: true, ContentChanged: true,
		}
	}

	const (
		communityDetail = `{"communityDid":"did:plc:removalcommunity","removalScope":"community",` +
			`"removalCode":"off-topic","removalReason":"Not about gardening","moderatorDid":"did:plc:communitymoderator"}`
		instanceDetail = `{"communityDid":"did:plc:removalcommunity","removalScope":"instance",` +
			`"removalCode":"social.coves.moderation.defs#reasonSpam","removalReason":"social.coves.moderation.defs#reasonSpam"}`
	)
	type expected struct {
		Reason       Reason
		RecipientDID string
		SubjectURI   string
		SubjectCID   string
		RootPostURI  string
		EventID      string
		Detail       string
	}
	for _, test := range []struct {
		name     string
		change   ModerationChange
		want     expected
		notifies bool
	}{
		{"community removes a post", communityRemoval("remove"), expected{
			"contentRemoved", "did:plc:postauthor", postURI, "bafyreisubject", "", "81", communityDetail,
		}, true},
		{"community restores a post", communityRemoval("restore"), expected{
			"contentRestored", "did:plc:postauthor", postURI, "bafyreisubject", "", "81", communityDetail,
		}, true},
		{"instance removes a post", instanceRemoval("post", postURI, "", "remove"), expected{
			"contentRemoved", "did:plc:postauthor", postURI, "bafyreisubject", "", "82", instanceDetail,
		}, true},
		{"instance restores a post", instanceRemoval("post", postURI, "", "restore"), expected{
			"contentRestored", "did:plc:postauthor", postURI, "bafyreisubject", "", "82", instanceDetail,
		}, true},
		{"instance removes a comment and keeps its root", instanceRemoval("comment", commentURI, postURI, "remove"), expected{
			"contentRemoved", "did:plc:commenter", commentURI, "bafyreisubject", postURI, "82", instanceDetail,
		}, true},
		{"instance restores a comment and keeps its root", instanceRemoval("comment", commentURI, postURI, "restore"), expected{
			"contentRestored", "did:plc:commenter", commentURI, "bafyreisubject", postURI, "82", instanceDetail,
		}, true},
		{"legacy post notifies its indexed author, never the community", legacyWithAuthor, expected{
			"contentRemoved", "did:plc:legacyauthor", legacyPostURI, "bafyreisubject", "", "82", instanceDetail,
		}, true},
		{"legacy post without an indexed author notifies nobody", legacyWithoutAuthor, expected{}, false},
		{"moderator removing their own post notifies nobody", selfRemoval, expected{}, false},
		{"restore of a post with no known CID notifies nobody", restoreWithoutCID, expected{}, false},
		{"instance bans an account", decided("instance", "account", accountURI, "remove"), expected{}, false},
		{"instance removes a community", decided("instance", "community", communityURI, "remove"), expected{}, false},
		{"admin nsfw label", adminLabel, expected{}, false},
		{"community grants a role", decided("community", "account", accountURI, "grant-role"), expected{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, notifies := ModerationOutcomeFor(test.change)
			require.Equal(t, test.notifies, notifies)
			if !test.notifies {
				assert.Equal(t, ModerationOutcome{}, got)
				return
			}
			assert.Equal(t, test.want.Reason, got.Reason)
			assert.Equal(t, test.want.RecipientDID, got.RecipientDID)
			assert.Equal(t, test.want.SubjectURI, got.SubjectURI)
			assert.Equal(t, test.want.SubjectCID, got.SubjectCID)
			assert.Equal(t, test.want.RootPostURI, got.RootPostURI)
			assert.Equal(t, test.want.EventID, got.EventID)
			detail, err := json.Marshal(got.Detail)
			require.NoError(t, err)
			assert.JSONEq(t, test.want.Detail, string(detail))
		})
	}
}

// A community removal of a comment notifies the comment's author like a post
// removal does, and carries the comment's root post. It notifies nobody when
// superseded, held, applied by a subject move, echoed from this instance's
// outbox, missing its root post, or taken by the author on their own comment.
func TestModerationOutcomeFor_CommunityCommentRemovals(t *testing.T) {
	const (
		commentURI = "at://did:plc:commenter/social.coves.community.comment/3kcomment"
		rootURI    = "at://did:plc:postauthor/social.coves.community.postv2/3kroot"
		detail     = `{"communityDid":"did:plc:removalcommunity","removalScope":"community",` +
			`"removalCode":"off-topic","removalReason":"Not about gardening","moderatorDid":"did:plc:communitymoderator"}`
	)
	commentRemoval := func(action string, edit func(*ModerationChange)) ModerationChange {
		change := ModerationChange{
			ActionID: "91", Scope: "community", SubjectKind: "comment", SubjectURI: commentURI,
			SubjectCID: "bafyreicomment", RootPostURI: rootURI, Action: action,
			ActorDID: "did:plc:communitymoderator", CommunityDID: "did:plc:removalcommunity",
			Current: true, ContentChanged: true,
			RemovalScope: "community", RemovalCode: "off-topic", RemovalReason: "Not about gardening",
		}
		if edit != nil {
			edit(&change)
		}
		return change
	}
	for _, test := range []struct {
		name       string
		change     ModerationChange
		wantReason Reason
		notifies   bool
	}{
		{"community removes a comment", commentRemoval("remove", nil), ReasonContentRemoved, true},
		{"community restores a comment", commentRemoval("restore", nil), ReasonContentRestored, true},
		{"superseded removal", commentRemoval("remove", func(c *ModerationChange) { c.Current = false }), "", false},
		{"superseded restore", commentRemoval("restore", func(c *ModerationChange) { c.Current = false }), "", false},
		{"held removal", commentRemoval("remove", func(c *ModerationChange) { c.Held = true }), "", false},
		{"subject-moved retract", commentRemoval("restore", func(c *ModerationChange) { c.SubjectMoved = true }), "", false},
		{"subject-moved re-application", commentRemoval("remove", func(c *ModerationChange) { c.SubjectMoved = true }), "", false},
		{"outbox echo of an instance removal", commentRemoval("remove", func(c *ModerationChange) { c.OutboxEcho = true }), "", false},
		{"outbox echo of an instance restore", commentRemoval("restore", func(c *ModerationChange) { c.OutboxEcho = true }), "", false},
		{"removal without a root post", commentRemoval("remove", func(c *ModerationChange) { c.RootPostURI = "" }), "", false},
		{"author removes their own comment", commentRemoval("remove", func(c *ModerationChange) { c.ActorDID = "did:plc:commenter" }), "", false},
		{"author restores their own comment", commentRemoval("restore", func(c *ModerationChange) { c.ActorDID = "did:plc:commenter" }), "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, notifies := ModerationOutcomeFor(test.change)
			require.Equal(t, test.notifies, notifies)
			if !test.notifies {
				assert.Equal(t, ModerationOutcome{}, got)
				return
			}
			assert.Equal(t, test.wantReason, got.Reason)
			assert.Equal(t, "did:plc:commenter", got.RecipientDID)
			assert.Equal(t, commentURI, got.SubjectURI)
			assert.Equal(t, "bafyreicomment", got.SubjectCID)
			assert.Equal(t, rootURI, got.RootPostURI)
			assert.Equal(t, "91", got.EventID)
			encoded, err := json.Marshal(got.Detail)
			require.NoError(t, err)
			assert.JSONEq(t, detail, string(encoded))
		})
	}
}

// A community moderator's current nsfw mark on a post or comment notifies the
// indexed author contentLabeled with the community, the moderator and
// community label scope (PRD §4.9). An inherited mark notifies without a
// moderator when its effect time is known, after activation and within 168h
// of indexing. Nothing notifies for a held, superseded or subject-moved mark,
// a moderator marking their own content, a retraction, another label value, or
// a subject without a CID.
func TestModerationOutcomeFor_CommunityNSFWMarks(t *testing.T) {
	const (
		postURI       = "at://did:plc:markedauthor/social.coves.community.postv2/3kmarkedpost"
		commentURI    = "at://did:plc:markedauthor/social.coves.community.comment/3kmarkedcomment"
		rootURI       = "at://did:plc:rootauthor/social.coves.community.postv2/3kroot"
		legacyPostURI = "at://did:plc:markcommunity/social.coves.community.post/3klegacy"
	)
	indexTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	communityMark := func(kind, uri, root string, edit func(*ModerationChange)) ModerationChange {
		change := ModerationChange{
			ActionID: "97", Scope: "community", SubjectKind: kind, SubjectURI: uri, SubjectCID: "bafyreimarked",
			RootPostURI: root, Action: "label", LabelValue: "nsfw",
			ActorDID: "did:plc:markmoderator", AuthorDID: "did:plc:markedauthor", CommunityDID: "did:plc:markcommunity",
			Current:     true,
			IndexTime:   indexTime,
			ActivatedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		}
		if edit != nil {
			edit(&change)
		}
		return change
	}
	inherited := func(effectTime time.Time) func(*ModerationChange) {
		return func(c *ModerationChange) {
			c.Inherited = true
			c.ActorDID = ""
			c.EffectTime = effectTime
		}
	}
	localDetail := ModerationDetail{ModeratorDID: "did:plc:markmoderator", CommunityDID: "did:plc:markcommunity", LabelScope: "community"}

	for _, test := range []struct {
		name     string
		change   ModerationChange
		want     ModerationOutcome
		notifies bool
	}{
		{"community marks a post nsfw", communityMark("post", postURI, "", nil), ModerationOutcome{
			Reason: "contentLabeled", RecipientDID: "did:plc:markedauthor", SubjectURI: postURI,
			SubjectCID: "bafyreimarked", EventID: "97", Detail: localDetail,
		}, true},
		{"community marks a comment nsfw and carries the root", communityMark("comment", commentURI, rootURI, nil), ModerationOutcome{
			Reason: "contentLabeled", RecipientDID: "did:plc:markedauthor", SubjectURI: commentURI,
			SubjectCID: "bafyreimarked", RootPostURI: rootURI, EventID: "97", Detail: localDetail,
		}, true},
		{"community marks a legacy post and notifies its indexed author", communityMark("post", legacyPostURI, "", nil), ModerationOutcome{
			Reason: "contentLabeled", RecipientDID: "did:plc:markedauthor", SubjectURI: legacyPostURI,
			SubjectCID: "bafyreimarked", EventID: "97", Detail: localDetail,
		}, true},
		{
			"inherited fresh mark notifies without a moderator",
			communityMark("post", postURI, "", inherited(time.Date(2026, 11, 24, 13, 0, 0, 0, time.UTC))),
			ModerationOutcome{
				Reason: "contentLabeled", RecipientDID: "did:plc:markedauthor", SubjectURI: postURI,
				SubjectCID: "bafyreimarked", EventID: "97",
				Detail: ModerationDetail{CommunityDID: "did:plc:markcommunity", LabelScope: "community"},
			},
			true,
		},
		{"held mark", communityMark("post", postURI, "", func(c *ModerationChange) { c.Held = true }), ModerationOutcome{}, false},
		{"superseded mark", communityMark("post", postURI, "", func(c *ModerationChange) { c.Current = false }), ModerationOutcome{}, false},
		{"mark applied by a subject move", communityMark("post", postURI, "", func(c *ModerationChange) { c.SubjectMoved = true }), ModerationOutcome{}, false},
		{
			"inherited mark eight days old",
			communityMark("post", postURI, "", inherited(time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC))),
			ModerationOutcome{},
			false,
		},
		{"inherited mark before activation", communityMark("post", postURI, "", func(c *ModerationChange) {
			inherited(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))(c)
			c.ActivatedAt = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
		}), ModerationOutcome{}, false},
		{"inherited mark with unknown effect time", communityMark("post", postURI, "", inherited(time.Time{})), ModerationOutcome{}, false},
		{"moderator marks their own post", communityMark("post", postURI, "", func(c *ModerationChange) { c.ActorDID = "did:plc:markedauthor" }), ModerationOutcome{}, false},
		{"community retracts a mark", communityMark("post", postURI, "", func(c *ModerationChange) { c.Action = "retract-label" }), ModerationOutcome{}, false},
		{"community label of another value", communityMark("post", postURI, "", func(c *ModerationChange) { c.LabelValue = "spoiler" }), ModerationOutcome{}, false},
		{"mark on a subject without a CID", communityMark("post", postURI, "", func(c *ModerationChange) { c.SubjectCID = "" }), ModerationOutcome{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, notifies := ModerationOutcomeFor(test.change)
			require.Equal(t, test.notifies, notifies)
			assert.Equal(t, test.want, got)
		})
	}
}

// nilBridgeHosts is a BridgeHostChecker whose nil pointer, stored in the
// interface, makes a non-nil interface that cannot answer.
type nilBridgeHosts struct{}

func (*nilBridgeHosts) TrustsPDS(string) bool { return false }

func TestNewModerationOutcomeGates(t *testing.T) {
	var nilPointer *nilBridgeHosts
	for _, test := range []struct {
		name         string
		authorityDID string
		bridgeHosts  BridgeHostChecker
	}{
		{"empty authority", "", TrustNoBridgeHosts{}},
		{"nil checker", "did:web:coves.test", nil},
		{"nil pointer checker", "did:web:coves.test", nilPointer},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := NewModerationOutcomeGates(test.authorityDID, test.bridgeHosts)
			require.Error(t, err)
		})
	}

	t.Run("authority and a checker that trusts no host", func(t *testing.T) {
		gates, err := NewModerationOutcomeGates("did:web:coves.test", TrustNoBridgeHosts{})
		require.NoError(t, err)
		assert.Equal(t, "did:web:coves.test", gates.AuthorityDID())
		assert.NotNil(t, gates.BridgeHosts())
	})
}

// A community ban change notifies the banned account: communityBanned for a
// new ban or a change to its reason or expiry, communityUnbanned when a ban in
// force is lifted. The subject is the community; the detail carries the
// acting moderator (none for an inherited change), and for a ban the reason
// and expiry. Freshness bounds only inherited changes, by their effect time.
func TestModerationOutcomeFor_CommunityBans(t *testing.T) {
	const (
		bannedDID    = "did:plc:bannedmember"
		communityDID = "did:plc:bancommunity"
		moderatorDID = "did:plc:communitymoderator"
	)
	indexTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	activatedAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	freshEffect := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	banExpiry := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	pastExpiry := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	expiryAtIndexTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	inheritedBan := func() ModerationChange {
		return ModerationChange{
			ActionID: "71", Scope: "community", SubjectKind: "account", SubjectURI: "at://" + bannedDID,
			Action: "remove", CommunityDID: communityDID, Current: true, ContentChanged: true,
			Inherited: true, EffectTime: freshEffect, IndexTime: indexTime, ActivatedAt: activatedAt,
			ExpiresAt: &banExpiry, BanReason: "Repeated spam",
		}
	}
	localBan := func() ModerationChange {
		change := inheritedBan()
		change.ActionID = "72"
		change.Inherited = false
		change.EffectTime = time.Time{}
		change.ActorDID = moderatorDID
		return change
	}
	localUnban := func() ModerationChange {
		change := localBan()
		change.ActionID = "73"
		change.Action = "restore"
		return change
	}
	with := func(change ModerationChange, edit func(*ModerationChange)) ModerationChange {
		edit(&change)
		return change
	}

	for _, test := range []struct {
		name     string
		change   ModerationChange
		want     ModerationOutcome
		notifies bool
	}{
		{"new inherited ban notifies the banned account with no moderator", inheritedBan(), ModerationOutcome{
			Reason: "communityBanned", RecipientDID: bannedDID, SubjectURI: "at://" + communityDID, EventID: "71",
			Detail: ModerationDetail{BanReason: "Repeated spam", BanExpiresAt: &banExpiry},
		}, true},
		{"local ban names the acting moderator", localBan(), ModerationOutcome{
			Reason: "communityBanned", RecipientDID: bannedDID, SubjectURI: "at://" + communityDID, EventID: "72",
			Detail: ModerationDetail{ModeratorDID: moderatorDID, BanReason: "Repeated spam", BanExpiresAt: &banExpiry},
		}, true},
		{"reason change notifies with the new reason", with(localBan(), func(c *ModerationChange) { c.BanReason = "Harassment" }), ModerationOutcome{
			Reason: "communityBanned", RecipientDID: bannedDID, SubjectURI: "at://" + communityDID, EventID: "72",
			Detail: ModerationDetail{ModeratorDID: moderatorDID, BanReason: "Harassment", BanExpiresAt: &banExpiry},
		}, true},
		{"expiry removed notifies a ban without expiry", with(localBan(), func(c *ModerationChange) { c.ExpiresAt = nil }), ModerationOutcome{
			Reason: "communityBanned", RecipientDID: bannedDID, SubjectURI: "at://" + communityDID, EventID: "72",
			Detail: ModerationDetail{ModeratorDID: moderatorDID, BanReason: "Repeated spam"},
		}, true},
		{"unban of a ban in force carries the moderator only", localUnban(), ModerationOutcome{
			Reason: "communityUnbanned", RecipientDID: bannedDID, SubjectURI: "at://" + communityDID, EventID: "73",
			Detail: ModerationDetail{ModeratorDID: moderatorDID},
		}, true},
		{"inherited ban exactly 168h old notifies", with(inheritedBan(), func(c *ModerationChange) {
			c.EffectTime = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
		}), ModerationOutcome{
			Reason: "communityBanned", RecipientDID: bannedDID, SubjectURI: "at://" + communityDID, EventID: "71",
			Detail: ModerationDetail{BanReason: "Repeated spam", BanExpiresAt: &banExpiry},
		}, true},
		{"freshness never applies to a local ban, even one 8 days old", with(localBan(), func(c *ModerationChange) {
			c.EffectTime = time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
		}), ModerationOutcome{
			Reason: "communityBanned", RecipientDID: bannedDID, SubjectURI: "at://" + communityDID, EventID: "72",
			Detail: ModerationDetail{ModeratorDID: moderatorDID, BanReason: "Repeated spam", BanExpiresAt: &banExpiry},
		}, true},
		{"CID-only re-index", with(inheritedBan(), func(c *ModerationChange) { c.ContentChanged = false }), ModerationOutcome{}, false},
		{"superseded change", with(localBan(), func(c *ModerationChange) { c.Current = false }), ModerationOutcome{}, false},
		{"inherited ban 168h and 1s old", with(inheritedBan(), func(c *ModerationChange) {
			c.EffectTime = time.Date(2026, 11, 24, 11, 59, 59, 0, time.UTC)
		}), ModerationOutcome{}, false},
		{"inherited ban before activation", with(inheritedBan(), func(c *ModerationChange) {
			c.ActivatedAt = time.Date(2026, 12, 1, 11, 30, 0, 0, time.UTC)
		}), ModerationOutcome{}, false},
		{"inherited ban with no effect time", with(inheritedBan(), func(c *ModerationChange) { c.EffectTime = time.Time{} }), ModerationOutcome{}, false},
		{"ban already expired", with(inheritedBan(), func(c *ModerationChange) { c.ExpiresAt = &pastExpiry }), ModerationOutcome{}, false},
		{"ban expiring at the index time", with(localBan(), func(c *ModerationChange) { c.ExpiresAt = &expiryAtIndexTime }), ModerationOutcome{}, false},
		{"unban of an already-expired ban", with(localUnban(), func(c *ModerationChange) { c.ExpiresAt = &pastExpiry }), ModerationOutcome{}, false},
		{"moderator banning themself", with(localBan(), func(c *ModerationChange) { c.ActorDID = bannedDID }), ModerationOutcome{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, notifies := ModerationOutcomeFor(test.change)
			require.Equal(t, test.notifies, notifies)
			assert.Equal(t, test.want, got)
		})
	}
}

// The ban reason snapshot drops NUL characters, then keeps at most 2000
// graphemes and 20000 UTF-8 bytes, cutting only between graphemes.
func TestModerationOutcomeFor_BanReasonSnapshot(t *testing.T) {
	// One grapheme of 61 bytes: "e" and 30 combining acute accents (2 bytes
	// each). 400 of them are 24400 bytes in 400 graphemes; the longest
	// whole-grapheme prefix within 20000 bytes is 327 of them (19947 bytes).
	longCluster := "e" + strings.Repeat("́", 30)

	for _, test := range []struct {
		name   string
		reason string
		want   string
	}{
		{"NUL characters are dropped", "Repeated\x00 spam", "Repeated spam"},
		{"NUL characters are dropped before cutting", strings.Repeat("\x00a", 2001), strings.Repeat("a", 2000)},
		{"ASCII over 2000 graphemes keeps exactly 2000", strings.Repeat("a", 2500), strings.Repeat("a", 2000)},
		{"under 2000 graphemes but over 20000 bytes keeps whole graphemes", strings.Repeat(longCluster, 400), strings.Repeat(longCluster, 327)},
	} {
		t.Run(test.name, func(t *testing.T) {
			expiry := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
			got, notifies := ModerationOutcomeFor(ModerationChange{
				ActionID: "81", Scope: "community", SubjectKind: "account", SubjectURI: "at://did:plc:bannedmember",
				Action: "remove", ActorDID: "did:plc:communitymoderator", CommunityDID: "did:plc:bancommunity",
				Current: true, ContentChanged: true,
				IndexTime:   time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
				ActivatedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
				ExpiresAt:   &expiry, BanReason: test.reason,
			})
			require.True(t, notifies)
			assert.Equal(t, test.want, got.Detail.BanReason)
		})
	}
}

// A content removal's reason is snapshotted with NUL characters dropped and
// cut to the removal record's limits of 1000 graphemes and 10000 UTF-8 bytes
// without splitting a grapheme (PRD §4.2).
func TestModerationOutcomeFor_RemovalReasonSnapshot(t *testing.T) {
	// One grapheme of 61 bytes: "e" and 30 combining acute accents (2 bytes
	// each). 200 of them are 12200 bytes in 200 graphemes; the longest
	// whole-grapheme prefix within 10000 bytes is 163 of them (9943 bytes).
	longCluster := "e" + strings.Repeat("\u0301", 30)

	for _, test := range []struct {
		name   string
		reason string
		want   string
	}{
		{"NUL characters are dropped", "Not about\x00 gardening", "Not about gardening"},
		{"NUL characters are dropped before cutting", strings.Repeat("\x00a", 1001), strings.Repeat("a", 1000)},
		{"ASCII over 1000 graphemes keeps exactly 1000", strings.Repeat("a", 1500), strings.Repeat("a", 1000)},
		{"under 1000 graphemes but over 10000 bytes keeps whole graphemes", strings.Repeat(longCluster, 200), strings.Repeat(longCluster, 163)},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, notifies := ModerationOutcomeFor(ModerationChange{
				ActionID: "85", Scope: "community", SubjectKind: "post",
				SubjectURI: "at://did:plc:postauthor/social.coves.community.postv2/3kpost", SubjectCID: "bafyreisubject",
				Action: "remove", ActorDID: "did:plc:communitymoderator", CommunityDID: "did:plc:removalcommunity",
				Current: true, ContentChanged: true,
				RemovalScope: "community", RemovalCode: "off-topic", RemovalReason: test.reason,
			})
			require.True(t, notifies)
			assert.Equal(t, test.want, got.Detail.RemovalReason)
		})
	}
}

func TestIsModerationOutcome_BanAndRemovalReasons(t *testing.T) {
	for _, reason := range []Reason{"communityBanned", "communityUnbanned", "contentRemoved", "contentRestored"} {
		t.Run(string(reason), func(t *testing.T) {
			assert.True(t, IsModerationOutcome(reason))
		})
	}
}
