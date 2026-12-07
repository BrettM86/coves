package moderation_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const moderationNotificationAppellantDID = "did:plc:appellant"

// withIndexedPostAuthor sets the indexed post's author, which a legacy post
// keeps apart from its owning community repository.
func withIndexedPostAuthor(store *inMemoryModerationStore, uri, authorDID string) {
	post := store.state.indexedPosts[uri]
	post.AuthorDID = authorDID
	store.state.indexedPosts[uri] = post
}

func TestAdminLabelContentWritesNoModerationNotification(t *testing.T) {
	scenario, request := newLabelRulesScenario()
	withIndexedPostAuthor(scenario.store, postRulesURI, postRulesAuthorDID)
	result, err := scenario.service.LabelContent(t.Context(), removeRulesAdminDID, request)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, moderation.OutcomeApplied, result.Outcome)
	assert.Empty(t, scenario.store.state.moderationNotifications, "an admin label must not notify the author")
}

func TestAutoLabelContentUnchangedWritesNoModerationNotification(t *testing.T) {
	scenario := newAutoLabelScenario(nil)
	withIndexedPostAuthor(scenario.store, postRulesURI, postRulesAuthorDID)
	prior := labelRulesAction("admin-label", postRulesURI)
	prior.ActorDID = removeRulesAdminDID
	scenario.store.seedActiveLabel(prior)
	result, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, moderation.OutcomeUnchanged, result.Outcome)
	assert.Empty(t, scenario.store.state.moderationNotifications, "an unchanged automatic label must not notify")
}

func TestAutoLabelContentNotifiesTheAuthorOnce(t *testing.T) {
	for _, test := range []struct {
		name, uri, ownerDID string
	}{
		{"postv2", postRulesURI, postRulesAuthorDID},
		{"legacy post owned by its community", legacyPostRulesURI, postRulesCommunityDID},
	} {
		t.Run(test.name, func(t *testing.T) {
			scenario := newAutoLabelScenario(nil)
			if test.uri != postRulesURI {
				scenario.store.state.indexedPosts[test.uri] = moderation.IndexedPost{
					URI: test.uri, CID: postRulesCID, OwnerDID: test.ownerDID, CommunityDID: postRulesCommunityDID,
				}
				scenario.reader.record = &moderation.IndexedRecord{URI: test.uri, CID: postRulesCID}
				scenario.request.Subject = moderation.StrongRef{URI: test.uri, CID: postRulesCID}
			}
			withIndexedPostAuthor(scenario.store, test.uri, postRulesAuthorDID)
			result, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, moderation.OutcomeApplied, result.Outcome)
			require.NotNil(t, result.Action)
			assert.Equal(t, []moderation.ModerationNotification{{
				Reason:       "contentLabeled",
				EventID:      result.Action.ID,
				RecipientDID: "did:plc:postauthor",
				SubjectURI:   test.uri,
				SubjectCID:   "bafyreipostversion",
			}}, scenario.store.state.moderationNotifications)
		})
	}
}

func TestRetractContentLabelNotifiesGrantedAppellants(t *testing.T) {
	for _, test := range []struct {
		name    string
		granted []moderation.GrantedAppeal
		want    []moderation.ModerationNotification
	}{
		{"no open appeal", nil, nil},
		{"one granted appeal", []moderation.GrantedAppeal{{ID: 42, AppellantDID: moderationNotificationAppellantDID}}, []moderation.ModerationNotification{{
			Reason:        "appealResolved",
			EventID:       "42",
			RecipientDID:  "did:plc:appellant",
			SubjectURI:    postRulesURI,
			SubjectCID:    "bafyreipostversion",
			AppealOutcome: "granted",
		}}},
		{"two granted appeals", []moderation.GrantedAppeal{
			{ID: 42, AppellantDID: moderationNotificationAppellantDID},
			{ID: 43, AppellantDID: "did:plc:secondappellant"},
		}, []moderation.ModerationNotification{{
			Reason:        "appealResolved",
			EventID:       "42",
			RecipientDID:  "did:plc:appellant",
			SubjectURI:    postRulesURI,
			SubjectCID:    "bafyreipostversion",
			AppealOutcome: "granted",
		}, {
			Reason:        "appealResolved",
			EventID:       "43",
			RecipientDID:  "did:plc:secondappellant",
			SubjectURI:    postRulesURI,
			SubjectCID:    "bafyreipostversion",
			AppealOutcome: "granted",
		}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			scenario := newRetractLabelRulesScenario(t)
			scenario.store.grantedAppeals = test.granted
			result, err := scenario.service.RetractContentLabel(t.Context(), restoreRulesAdminDID, scenario.request)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, moderation.OutcomeApplied, result.Outcome)
			assert.Equal(t, test.want, scenario.store.state.moderationNotifications)
		})
	}
}

// An instance removal and its restore notify the post's author with instance
// scope, the subject's community, and the public reason token as both code
// and reason (a restore carries the lifted removal's). The admin's private
// note reaches neither the change nor the notification detail, and the
// detail never names the admin.
func TestInstancePostRemovalAndRestoreSnapshotThePublicReasonOnly(t *testing.T) {
	const (
		removalNote = "private-note-literal"
		restoreNote = "private-restore-note-literal"
		spamToken   = "social.coves.moderation.defs#reasonSpam"
		wantDetail  = `{"communityDid":"did:plc:postcommunity","removalScope":"instance",` +
			`"removalCode":"social.coves.moderation.defs#reasonSpam",` +
			`"removalReason":"social.coves.moderation.defs#reasonSpam"}`
	)
	scenario := newPostRulesScenario(postRulesURI, postRulesAuthorDID, nil)
	withIndexedPostAuthor(scenario.store, postRulesURI, postRulesAuthorDID)
	scenario.request.Reason = spamToken
	scenario.request.PrivateNote = removalNote
	removed, err := scenario.service.RemoveContent(t.Context(), removeRulesAdminDID, scenario.request)
	require.NoError(t, err)
	require.NotNil(t, removed)
	require.NotNil(t, removed.Action)
	require.Equal(t, moderation.OutcomeApplied, removed.Outcome)

	restored, err := scenario.service.RestoreContent(t.Context(), restoreRulesAdminDID, moderation.RestoreContentRequest{
		ActionID: removed.Action.ID, ReviewedSubject: &moderation.StrongRef{URI: postRulesURI, CID: postRulesCID},
		ExpectedVersion: removed.State.Version, IdempotencyKey: "restore-snapshot",
		Reason: "social.coves.moderation.defs#reasonModeratorDiscretion", PrivateNote: restoreNote,
	})
	require.NoError(t, err)
	require.NotNil(t, restored)
	require.NotNil(t, restored.Action)
	require.Equal(t, moderation.OutcomeApplied, restored.Outcome)

	changes := scenario.store.state.moderationChanges
	require.Len(t, changes, 2, "the removal and the restore each report one change")
	for index, want := range []struct{ action, eventID string }{
		{"remove", removed.Action.ID},
		{"restore", restored.Action.ID},
	} {
		change := changes[index]
		assert.Equal(t, "instance", change.Scope, want.action)
		assert.Equal(t, "post", change.SubjectKind, want.action)
		assert.Equal(t, want.action, change.Action)
		assert.Equal(t, postRulesURI, change.SubjectURI, want.action)
		assert.Equal(t, notifications.RemovalScopeInstance, change.RemovalScope, want.action)
		assert.Equal(t, "social.coves.moderation.defs#reasonSpam", change.RemovalCode, want.action)
		assert.Equal(t, "social.coves.moderation.defs#reasonSpam", change.RemovalReason, want.action)
		assert.Equal(t, "did:plc:postcommunity", change.CommunityDID, want.action)
		assert.Equal(t, "did:plc:postauthor", change.AuthorDID, want.action)
		dump := fmt.Sprintf("%#v", change)
		assert.NotContains(t, dump, removalNote, want.action)
		assert.NotContains(t, dump, restoreNote, want.action)
	}

	assert.Equal(t, []moderation.ModerationNotification{
		{
			Reason: "contentRemoved", EventID: removed.Action.ID, RecipientDID: "did:plc:postauthor",
			SubjectURI: postRulesURI, SubjectCID: "bafyreipostversion",
		},
		{
			Reason: "contentRestored", EventID: restored.Action.ID, RecipientDID: "did:plc:postauthor",
			SubjectURI: postRulesURI, SubjectCID: "bafyreipostversion",
		},
	}, scenario.store.state.moderationNotifications)
	details := scenario.store.state.moderationOutcomeDetails
	require.Len(t, details, 2)
	for _, detail := range details {
		encoded, err := json.Marshal(detail)
		require.NoError(t, err)
		assert.JSONEq(t, wantDetail, string(encoded))
		assert.NotContains(t, string(encoded), removalNote)
		assert.NotContains(t, string(encoded), restoreNote)
	}
}
