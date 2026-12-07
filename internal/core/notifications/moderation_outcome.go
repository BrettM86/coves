package notifications

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"Coves/internal/core/posts"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/rivo/uniseg"
)

// Bounds of a ban reason snapshot, from the social.coves.moderation.ban
// lexicon.
const (
	maxBanReasonGraphemes = 2000
	maxBanReasonBytes     = 20000
)

// Bounds of a content removal reason snapshot, from the
// social.coves.community.removal lexicon.
const (
	maxRemovalReasonGraphemes = 1000
	maxRemovalReasonBytes     = 10000
)

// inheritedChangeFreshness is how old an inherited change's effect time may
// be and still notify, matching notificationRecordAllowed.
const inheritedChangeFreshness = 168 * time.Hour

// ModerationChange is one committed moderation change, as the moderation
// service hands it to the outcome writer.
type ModerationChange struct {
	// ActionID is the moderation action's identifier.
	ActionID string
	// Scope is the action's scope: "instance" or "community".
	Scope string
	// SubjectKind is "post", "comment", "account" or "community".
	SubjectKind string
	// SubjectURI and SubjectCID name the moderated subject.
	SubjectURI string
	SubjectCID string
	// RootPostURI is a comment subject's root post; empty otherwise.
	RootPostURI string
	// Action is the action kind, such as "label" or "remove".
	Action string
	// Automatic is true for an action no person decided.
	Automatic bool
	// LabelValue is a label action's value, such as "nsfw".
	LabelValue string
	// ActorDID is the DID that took the action.
	ActorDID string
	// AuthorDID is the subject's indexed author, when known.
	AuthorDID string
	// CommunityDID is a community ban change's community, or a content
	// removal or restore subject's community.
	CommunityDID string
	// Current is true when the change was not superseded.
	Current bool
	// ContentChanged is true when the ban's reason or expiry differ from the
	// previously indexed ban.
	ContentChanged bool
	// Inherited is true for a change with no local intent.
	Inherited bool
	// EffectTime is an inherited change's time: the record's createdAt for a
	// create or update, the firehose event time for a delete.
	EffectTime time.Time
	// IndexTime is when the change was indexed.
	IndexTime time.Time
	// ActivatedAt is when moderation outcome notifications were activated.
	ActivatedAt time.Time
	// ExpiresAt is the expiry of the ban created or lifted.
	ExpiresAt *time.Time
	// BanReason is the ban record's reason.
	BanReason string
	// RemovalScope is a content removal or restore's scope.
	RemovalScope RemovalScope
	// RemovalCode is the removal's reason code (for a restore, the lifted
	// removal's).
	RemovalCode string
	// RemovalReason is the removal's public reason (for a restore, the lifted
	// removal's).
	RemovalReason string
	// Held is true for a removal logged held, its subject not yet applied.
	Held bool
	// SubjectMoved is true for a change made because the subject moved to
	// another community.
	SubjectMoved bool
	// OutboxEcho is true for a community record this instance's outbox wrote.
	OutboxEcho bool
}

// ModerationDetail is the moderation-specific part of an outcome
// notification.
type ModerationDetail struct {
	ModeratorDID  string       `json:"moderatorDid,omitempty"`
	BanReason     string       `json:"banReason,omitempty"`
	BanExpiresAt  *time.Time   `json:"banExpiresAt,omitempty"`
	CommunityDID  string       `json:"communityDid,omitempty"`
	RemovalScope  RemovalScope `json:"removalScope,omitempty"`
	RemovalCode   string       `json:"removalCode,omitempty"`
	RemovalReason string       `json:"removalReason,omitempty"`
	LabelScope    LabelScope   `json:"labelScope,omitempty"`
}

// LabelScope is who applied a contentLabeled label or decided an
// appealResolved appeal. A stored detail without it is instance scope.
type LabelScope string

const (
	LabelScopeCommunity LabelScope = "community"
	LabelScopeInstance  LabelScope = "instance"
)

// RemovalScope is the scope of a content removal or restore.
type RemovalScope string

const (
	RemovalScopeCommunity RemovalScope = "community"
	RemovalScopeInstance  RemovalScope = "instance"
)

// NewContentRemovalDetail is the detail of a contentRemoved or
// contentRestored notification.
// An instance-scope detail never names the moderator.
func NewContentRemovalDetail(scope RemovalScope, communityDID, code, reason, moderatorDID string) ModerationDetail {
	detail := ModerationDetail{
		CommunityDID:  communityDID,
		RemovalScope:  scope,
		RemovalCode:   code,
		RemovalReason: reason,
	}
	if scope == RemovalScopeCommunity {
		detail.ModeratorDID = moderatorDID
	}
	return detail
}

// ParseModerationDetail decodes a stored moderation detail.
func ParseModerationDetail(raw []byte) (ModerationDetail, error) {
	var detail ModerationDetail
	if err := json.Unmarshal(raw, &detail); err != nil {
		return ModerationDetail{}, fmt.Errorf("decode moderation detail: %w", err)
	}
	return detail, nil
}

// SubjectTextFacts are the facts that decide whether a notification row may
// carry its subject's text.
type SubjectTextFacts struct {
	Reason            Reason
	RecipientIsAuthor bool
	State             ReferenceState
	Withheld          bool
	InstanceRemoved   bool
}

// SubjectTextVisible reports whether a row may carry its subject's text. No
// row carries the text of a deleted subject, a withheld one or one with an
// active instance removal. Otherwise a live subject's text is shown, and the
// author of a subject removed by its community still sees it on a
// contentRemoved or contentRestored row.
func SubjectTextVisible(f SubjectTextFacts) bool {
	if f.State == ReferenceDeleted || f.Withheld || f.InstanceRemoved {
		return false
	}
	switch f.State {
	case ReferenceLive:
		return true
	case ReferenceRemovedByModerator:
		return f.RecipientIsAuthor && isContentRemovalReason(f.Reason)
	}
	return false
}

// isContentRemovalReason reports whether reason is contentRemoved or
// contentRestored.
func isContentRemovalReason(reason Reason) bool {
	return reason == ReasonContentRemoved || reason == ReasonContentRestored
}

// ModerationOutcome is the notification a moderation change produces.
type ModerationOutcome struct {
	Reason       Reason
	RecipientDID string
	SubjectURI   string
	SubjectCID   string
	RootPostURI  string
	EventID      string
	Detail       ModerationDetail
}

// ModerationOutcomeFor maps a moderation change to its notification, if any.
// A community ban change maps through communityBanOutcomeFor, a content
// removal or restore through contentRemovalOutcomeFor, and a community label
// through communityLabelOutcomeFor. Otherwise only the instance's automatic
// nsfw label on a post or comment notifies:
// contentLabeled to the subject's author, which is AuthorDID when set, else
// the subject URI's repo DID. A legacy post's URI repo is its community, so a
// legacy post without AuthorDID notifies nobody, as does an unparsable URI.
func ModerationOutcomeFor(change ModerationChange) (ModerationOutcome, bool) {
	if change.Scope == "community" && change.SubjectKind == "account" {
		return communityBanOutcomeFor(change)
	}
	if change.Action == "remove" || change.Action == "restore" {
		return contentRemovalOutcomeFor(change)
	}
	if change.Scope == "community" && change.Action == "label" {
		return communityLabelOutcomeFor(change)
	}
	if change.Scope != "instance" || change.Action != "label" || !change.Automatic || change.LabelValue != "nsfw" {
		return ModerationOutcome{}, false
	}
	if change.SubjectKind != "post" && change.SubjectKind != "comment" {
		return ModerationOutcome{}, false
	}
	recipient, found := moderationSubjectAuthor(change.SubjectURI, change.AuthorDID)
	if !found {
		return ModerationOutcome{}, false
	}
	return ModerationOutcome{
		Reason:       ReasonContentLabeled,
		RecipientDID: recipient,
		SubjectURI:   change.SubjectURI,
		SubjectCID:   change.SubjectCID,
		RootPostURI:  change.RootPostURI,
		EventID:      change.ActionID,
	}, true
}

// communityBanOutcomeFor maps a community ban change: a ban ("remove") or an
// edit of its reason or expiry notifies communityBanned, an unban
// ("restore") communityUnbanned, to the banned account, with the community as
// subject. It notifies nothing for a superseded change, one that changed
// neither reason nor expiry, a ban that has expired by the index time (or an
// unban of one), a moderator acting on themself, or an inherited change whose
// effect time is unknown, before activation, or more than 168h before the
// index time. Freshness never applies to a change with local intent.
func communityBanOutcomeFor(change ModerationChange) (ModerationOutcome, bool) {
	var reason Reason
	switch change.Action {
	case "remove":
		reason = ReasonCommunityBanned
	case "restore":
		reason = ReasonCommunityUnbanned
	default:
		return ModerationOutcome{}, false
	}
	if !change.Current || !change.ContentChanged || change.CommunityDID == "" {
		return ModerationOutcome{}, false
	}
	recipient, found := strings.CutPrefix(change.SubjectURI, "at://")
	if !found || recipient == "" || change.ActorDID == recipient {
		return ModerationOutcome{}, false
	}
	if inheritedChangeStale(change) {
		return ModerationOutcome{}, false
	}
	if change.ExpiresAt != nil && !change.ExpiresAt.After(change.IndexTime) {
		return ModerationOutcome{}, false
	}
	detail := ModerationDetail{ModeratorDID: change.ActorDID}
	if reason == ReasonCommunityBanned {
		detail.BanReason = banReasonSnapshot(change.BanReason)
		detail.BanExpiresAt = change.ExpiresAt
	}
	return ModerationOutcome{
		Reason:       reason,
		RecipientDID: recipient,
		SubjectURI:   "at://" + change.CommunityDID,
		EventID:      change.ActionID,
		Detail:       detail,
	}, true
}

// contentRemovalOutcomeFor maps a content removal ("remove") to
// contentRemoved and its restore ("restore") to contentRestored, to the
// subject's author (as moderationSubjectAuthor finds it), for a community
// removal of a post or comment, or an instance removal of a post or comment.
// The detail snapshots the community, scope, code and reason (for a restore,
// the lifted removal's) and, for community scope, the moderator. A moderator
// acting on their own content notifies nobody, nor does a comment without a
// known root post, nor a subject with no known CID (the row requires one, so
// such a change must not fail its moderation transaction), nor an inherited
// change that is stale (inheritedChangeStale), nor a held removal, a change
// made because the subject moved community, or the community echo of a
// removal this instance's outbox wrote. A superseded community comment change
// notifies nobody. Instance account or community removals notify nobody here.
func contentRemovalOutcomeFor(change ModerationChange) (ModerationOutcome, bool) {
	reason := ReasonContentRemoved
	if change.Action == "restore" {
		reason = ReasonContentRestored
	}
	switch {
	case change.Scope == "community" && change.SubjectKind == "post" && change.RemovalScope == RemovalScopeCommunity:
	case change.Scope == "community" && change.SubjectKind == "comment" && change.RemovalScope == RemovalScopeCommunity &&
		change.RootPostURI != "" && change.Current:
	case change.Scope == "instance" && change.SubjectKind == "post" && change.RemovalScope == RemovalScopeInstance:
	case change.Scope == "instance" && change.SubjectKind == "comment" && change.RemovalScope == RemovalScopeInstance &&
		change.RootPostURI != "":
	default:
		return ModerationOutcome{}, false
	}
	if change.Held || change.SubjectMoved || change.OutboxEcho {
		return ModerationOutcome{}, false
	}
	if change.SubjectCID == "" || inheritedChangeStale(change) {
		return ModerationOutcome{}, false
	}
	recipient, found := moderationSubjectAuthor(change.SubjectURI, change.AuthorDID)
	if !found || change.ActorDID == recipient {
		return ModerationOutcome{}, false
	}
	return ModerationOutcome{
		Reason:       reason,
		RecipientDID: recipient,
		SubjectURI:   change.SubjectURI,
		SubjectCID:   change.SubjectCID,
		RootPostURI:  change.RootPostURI,
		EventID:      change.ActionID,
		Detail: NewContentRemovalDetail(change.RemovalScope, change.CommunityDID, change.RemovalCode,
			reasonSnapshot(change.RemovalReason, maxRemovalReasonGraphemes, maxRemovalReasonBytes), change.ActorDID),
	}, true
}

// communityLabelOutcomeFor maps a community moderator's nsfw mark on a post
// or comment to contentLabeled, to the subject's author (as
// moderationSubjectAuthor finds it), with community label scope, the
// community and, when the mark has an actor, the moderator. It notifies
// nothing for another label value, a superseded, held or subject-moved mark,
// a subject with no known CID, an inherited mark that is stale
// (inheritedChangeStale), or a moderator marking their own content.
func communityLabelOutcomeFor(change ModerationChange) (ModerationOutcome, bool) {
	if change.LabelValue != "nsfw" || (change.SubjectKind != "post" && change.SubjectKind != "comment") {
		return ModerationOutcome{}, false
	}
	if !change.Current || change.Held || change.SubjectMoved || change.CommunityDID == "" {
		return ModerationOutcome{}, false
	}
	if change.SubjectCID == "" || inheritedChangeStale(change) {
		return ModerationOutcome{}, false
	}
	recipient, found := moderationSubjectAuthor(change.SubjectURI, change.AuthorDID)
	if !found || change.ActorDID == recipient {
		return ModerationOutcome{}, false
	}
	return ModerationOutcome{
		Reason:       ReasonContentLabeled,
		RecipientDID: recipient,
		SubjectURI:   change.SubjectURI,
		SubjectCID:   change.SubjectCID,
		RootPostURI:  change.RootPostURI,
		EventID:      change.ActionID,
		Detail: ModerationDetail{
			ModeratorDID: change.ActorDID,
			CommunityDID: change.CommunityDID,
			LabelScope:   LabelScopeCommunity,
		},
	}, true
}

// inheritedChangeStale reports whether an inherited change must not notify:
// its effect time is unknown, before activation, or more than 168h before
// the index time. Freshness never applies to a change with local intent.
func inheritedChangeStale(change ModerationChange) bool {
	return change.Inherited && (change.EffectTime.IsZero() ||
		change.EffectTime.Before(change.ActivatedAt) ||
		change.EffectTime.Before(change.IndexTime.Add(-inheritedChangeFreshness)))
}

// banReasonSnapshot is reason without NUL characters, cut to the ban
// record's limits of 2000 graphemes and 20000 UTF-8 bytes without splitting
// a grapheme.
func banReasonSnapshot(reason string) string {
	return reasonSnapshot(reason, maxBanReasonGraphemes, maxBanReasonBytes)
}

// reasonSnapshot is reason without NUL characters, cut to maxGraphemes
// graphemes and maxBytes UTF-8 bytes without splitting a grapheme.
func reasonSnapshot(reason string, maxGraphemes, maxBytes int) string {
	reason = strings.ReplaceAll(reason, "\x00", "")
	end, graphemes := 0, 0
	state := -1
	remaining := reason
	for len(remaining) > 0 && graphemes < maxGraphemes {
		var cluster string
		cluster, remaining, _, state = uniseg.FirstGraphemeClusterInString(remaining, state)
		if end+len(cluster) > maxBytes {
			break
		}
		end += len(cluster)
		graphemes++
	}
	return reason[:end]
}

// moderationSubjectAuthor is authorDID when set, else the repo DID of
// subjectURI unless that URI is unparsable or a legacy post's.
func moderationSubjectAuthor(subjectURI, authorDID string) (string, bool) {
	if authorDID != "" {
		return authorDID, true
	}
	subject, err := syntax.ParseATURI(subjectURI)
	if err != nil || subject.Collection().String() == posts.LegacyPostCollection {
		return "", false
	}
	return subject.Authority().String(), true
}

// ModerationOutcomeGates are the recipient gates every moderation outcome
// notification passes through.
type ModerationOutcomeGates struct {
	authorityDID string
	bridgeHosts  BridgeHostChecker
}

// NewModerationOutcomeGates builds the gates from the instance authority DID
// and the trusted-bridge host checker.
// Both are required.
func NewModerationOutcomeGates(authorityDID string, bridgeHosts BridgeHostChecker) (ModerationOutcomeGates, error) {
	if authorityDID == "" {
		return ModerationOutcomeGates{}, errors.New("moderation outcome gates need the instance authority DID")
	}
	if bridgeHosts == nil || isNilPointer(bridgeHosts) {
		return ModerationOutcomeGates{}, errors.New("moderation outcome gates need a bridge host checker")
	}
	return ModerationOutcomeGates{authorityDID: authorityDID, bridgeHosts: bridgeHosts}, nil
}

// isNilPointer reports whether value holds a nil pointer.
func isNilPointer(value any) bool {
	reflected := reflect.ValueOf(value)
	return reflected.Kind() == reflect.Pointer && reflected.IsNil()
}

// AuthorityDID is the instance DID whose bans and restrictions gate recipients.
func (gates ModerationOutcomeGates) AuthorityDID() string {
	return gates.authorityDID
}

// BridgeHosts excludes recipients on trusted-bridge PDS hosts.
func (gates ModerationOutcomeGates) BridgeHosts() BridgeHostChecker {
	return gates.bridgeHosts
}

// TrustNoBridgeHosts is a BridgeHostChecker that trusts no host.
type TrustNoBridgeHosts struct{}

// TrustsPDS reports false for every host.
func (TrustNoBridgeHosts) TrustsPDS(string) bool { return false }
