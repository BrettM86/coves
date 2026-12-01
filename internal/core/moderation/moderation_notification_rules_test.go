package moderation_test

import (
	"testing"

	"Coves/internal/core/moderation"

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
