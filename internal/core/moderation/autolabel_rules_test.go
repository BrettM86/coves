package moderation_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	autoLabelResultID      int64 = 4242
	autoLabelOtherResultID int64 = 4343
	autoLabelModelID             = "vision-model-2026-11"
	autoLabelPolicyVersion       = "v3"
)

// autoLabelScenario is the label rules scenario (an indexed postv2 at
// postRulesCID) with a service built from a config the case may change.
type autoLabelScenario struct {
	removeRulesScenario
	request moderation.AutoLabelRequest
}

func newAutoLabelScenario(configure func(*moderation.Config)) autoLabelScenario {
	scenario := newPostRulesScenario(postRulesURI, postRulesAuthorDID, nil)
	config := moderation.Config{
		InstanceDID: removeRulesInstanceDID, IdempotencyRetention: 24 * time.Hour,
		MaxLiveIdempotencyKeys: 1000, Now: func() time.Time { return scenario.store.now }, Purger: scenario.purger,
	}
	if configure != nil {
		configure(&config)
	}
	scenario.service = moderation.NewService(scenario.reader, scenario.store, config)
	return autoLabelScenario{
		removeRulesScenario: scenario,
		request: moderation.AutoLabelRequest{
			Subject:  moderation.StrongRef{URI: postRulesURI, CID: postRulesCID},
			ResultID: autoLabelResultID, ModelID: autoLabelModelID, PolicyVersion: autoLabelPolicyVersion,
		},
	}
}

func autoLabelTargetComment(scenario *autoLabelScenario) {
	scenario.store.state.indexedComments[removeRulesURI] = moderation.IndexedComment{
		URI: removeRulesURI, CID: removeRulesCID, OwnerDID: removeRulesAuthorDID, CommunityDID: removeRulesCommunityDID,
	}
	scenario.reader.record = &moderation.IndexedRecord{URI: removeRulesURI, CID: removeRulesCID}
	scenario.request.Subject = moderation.StrongRef{URI: removeRulesURI, CID: removeRulesCID}
}

func autoLabelDecision(store *inMemoryModerationStore, uri string) (inMemoryModerationLabelDecision, bool) {
	decision, exists := store.state.labelDecisions[inMemoryModerationLabelKey{removeRulesInstanceDID, uri, moderation.LabelNSFW}]
	return decision, exists
}

func TestAutoLabelContentAppliesInstanceAttributedLabel(t *testing.T) {
	for _, test := range []struct {
		name         string
		change       func(*autoLabelScenario)
		uri          string
		collection   string
		communityDID string
		observedCID  string
	}{
		{"postv2", nil, postRulesURI, moderation.PostV2Collection, postRulesCommunityDID, postRulesCID},
		{"comment", autoLabelTargetComment, removeRulesURI, moderation.CommentCollection, removeRulesCommunityDID, removeRulesCID},
		{"instance actor already at its live idempotency key limit", func(scenario *autoLabelScenario) {
			scenario.store.state.idempotency[inMemoryModerationIdempotencyKey{removeRulesInstanceDID, removeRulesInstanceDID, "prior-instance-mutation"}] = moderation.IdempotencyRecord{
				ActorDID: removeRulesInstanceDID, AuthorityDID: removeRulesInstanceDID, Key: "prior-instance-mutation",
				CreatedAt: scenario.store.now, ExpiresAt: scenario.store.now.Add(time.Hour),
			}
			scenario.service = moderation.NewService(scenario.reader, scenario.store, moderation.Config{
				InstanceDID: removeRulesInstanceDID, IdempotencyRetention: 24 * time.Hour,
				MaxLiveIdempotencyKeys: 1, Now: func() time.Time { return scenario.store.now }, Purger: scenario.purger,
			})
		}, postRulesURI, moderation.PostV2Collection, postRulesCommunityDID, postRulesCID},
	} {
		t.Run(test.name, func(t *testing.T) {
			scenario := newAutoLabelScenario(nil)
			if test.change != nil {
				test.change(&scenario)
			}
			result, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
			require.NoError(t, err)
			require.NotNil(t, result, "an applied automatic label must return its mutation result")
			require.Equal(t, moderation.OutcomeApplied, result.Outcome)
			require.NotNil(t, result.Action)
			action := result.Action
			require.NotEmpty(t, action.ID)
			assert.Equal(t, "did:web:moderation.test", action.ActorDID)
			assert.Equal(t, "did:web:moderation.test", action.AuthorityDID)
			assert.Equal(t, moderation.ScopeInstance, action.ScopeKind)
			assert.Equal(t, moderation.OriginLocal, action.Origin)
			assert.Equal(t, moderation.ActionLabel, action.Action)
			assert.Equal(t, "nsfw", action.LabelValue)
			assert.Empty(t, action.Reason)
			assert.Equal(t, test.uri, action.SubjectURI)
			assert.Equal(t, test.collection, action.SubjectCollection)
			assert.Equal(t, test.communityDID, action.SubjectCommunityDID)
			assert.Equal(t, test.observedCID, action.ObservedCID)
			assert.Equal(t, &moderation.AutomaticAttribution{
				ResultID: 4242, ModelID: "vision-model-2026-11", PolicyVersion: "v3",
			}, action.Automatic)
			assert.Equal(t, "v1", result.State.Version)
			assert.Equal(t, []moderation.LocalLabel{{
				Value:  moderation.LabelNSFW,
				Action: moderation.ActionRef{ServiceDID: removeRulesInstanceDID, ActionID: action.ID},
			}}, result.State.LocalLabels)
			assert.Equal(t, map[string]moderation.Action{action.ID: *action}, scenario.store.state.actions)
			decision, exists := autoLabelDecision(scenario.store, test.uri)
			assert.True(t, exists, "the automatic label must write an nsfw label decision")
			assert.Equal(t, inMemoryModerationLabelDecision{actionID: action.ID, active: true}, decision)
			assert.Equal(t, int64(1), scenario.store.state.versions[test.uri])
			assert.Contains(t, scenario.store.state.idempotency,
				inMemoryModerationIdempotencyKey{removeRulesInstanceDID, removeRulesInstanceDID, "classification-result:4242:" + test.observedCID})
		})
	}
}

func TestAutoLabelContentLeavesAnActiveLabelUnchanged(t *testing.T) {
	for _, test := range []struct {
		name  string
		prior moderation.Action
	}{
		{"admin label already active", func() moderation.Action {
			action := labelRulesAction("admin-label", postRulesURI)
			action.ActorDID = removeRulesAdminDID
			return action
		}()},
		{"earlier automatic label from another result", func() moderation.Action {
			action := labelRulesAction("earlier-automatic-label", postRulesURI)
			action.ActorDID = removeRulesInstanceDID
			action.Automatic = &moderation.AutomaticAttribution{ResultID: 4343, ModelID: "vision-model-2026-10", PolicyVersion: "v2"}
			return action
		}()},
	} {
		t.Run(test.name, func(t *testing.T) {
			scenario := newAutoLabelScenario(nil)
			scenario.store.seedActiveLabel(test.prior)
			scenario.store.state.versions[postRulesURI] = 1
			result, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
			require.NoError(t, err)
			require.NotNil(t, result, "an unchanged automatic label must still return its mutation result")
			assert.Equal(t, moderation.OutcomeUnchanged, result.Outcome)
			assert.Nil(t, result.Action)
			assert.Equal(t, "v1", result.State.Version)
			assert.Equal(t, map[string]moderation.Action{test.prior.ID: test.prior}, scenario.store.state.actions)
			decision, _ := autoLabelDecision(scenario.store, postRulesURI)
			assert.Equal(t, inMemoryModerationLabelDecision{actionID: test.prior.ID, active: true}, decision)
		})
	}
}

func TestAutoLabelContentReplaysTheSameResult(t *testing.T) {
	scenario := newAutoLabelScenario(nil)
	first, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
	require.NoError(t, err)
	require.NotNil(t, first)
	require.Equal(t, moderation.OutcomeApplied, first.Outcome)
	second, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
	require.NoError(t, err)
	assert.Equal(t, first, second, "the same result must replay the stored outcome")
	assert.Len(t, scenario.store.state.actions, 1)
}

func TestAutoLabelContentRejectsWithoutWrites(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*autoLabelScenario)
		want   error
	}{
		{"indexed CID differs from the classified CID", func(scenario *autoLabelScenario) {
			scenario.request.Subject.CID = "bafyreidifferentpostcid"
		}, moderation.ErrContentChanged},
		{"community profile subject", func(scenario *autoLabelScenario) {
			scenario.request.Subject.URI = "at://did:plc:postcommunity/social.coves.community.profile/self"
		}, moderation.ErrInvalidSubject},
	} {
		t.Run(test.name, func(t *testing.T) {
			scenario := newAutoLabelScenario(nil)
			test.change(&scenario)
			result, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
			require.ErrorIs(t, err, test.want)
			assert.Nil(t, result)
			assert.Empty(t, scenario.store.state.actions)
			assert.Empty(t, scenario.store.state.labelDecisions)
		})
	}
}

// autoLabelPreCheckCall is what a pre-check saw when it ran.
type autoLabelPreCheckCall struct {
	subject       moderation.StrongRef
	subjectLocked bool
}

func recordingPreCheck(calls *[]autoLabelPreCheckCall, proceed bool, err error) moderation.AutoLabelPreCheck {
	return func(_ context.Context, tx moderation.Transaction, subject moderation.StrongRef) (bool, error) {
		locked := false
		if transaction, ok := tx.(*inMemoryModerationTransaction); ok {
			locked = transaction.lockedSubjects[subject.URI]
		}
		*calls = append(*calls, autoLabelPreCheckCall{subject: subject, subjectLocked: locked})
		return proceed, err
	}
}

func TestAutoLabelContentPreChecks(t *testing.T) {
	injected := errors.New("injected pre-check failure")
	for _, test := range []struct {
		name        string
		proceed     bool
		preCheckErr error
		priorLabel  bool
		wantErr     error
		wantOutcome string
	}{
		{name: "declining pre-check leaves the subject unlabelled", proceed: false, wantOutcome: moderation.OutcomeUnchanged},
		{name: "pre-check runs when a label is already active", proceed: true, priorLabel: true, wantOutcome: moderation.OutcomeUnchanged},
		{name: "failing pre-check fails the call", proceed: false, preCheckErr: injected, wantErr: injected},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls []autoLabelPreCheckCall
			scenario := newAutoLabelScenario(func(config *moderation.Config) {
				config.AutoLabelPreChecks = []moderation.AutoLabelPreCheck{recordingPreCheck(&calls, test.proceed, test.preCheckErr)}
			})
			prior := labelRulesAction("admin-label", postRulesURI)
			prior.ActorDID = removeRulesAdminDID
			wantActions := map[string]moderation.Action{}
			if test.priorLabel {
				scenario.store.seedActiveLabel(prior)
				wantActions[prior.ID] = prior
			}
			result, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
			assert.Equal(t, []autoLabelPreCheckCall{{
				subject:       moderation.StrongRef{URI: postRulesURI, CID: postRulesCID},
				subjectLocked: true,
			}}, calls, "the pre-check must run once, on the request subject, with the subject locked")
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				assert.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, test.wantOutcome, result.Outcome)
				assert.Nil(t, result.Action)
			}
			assert.Equal(t, wantActions, scenario.store.state.actions)
			decision, exists := autoLabelDecision(scenario.store, postRulesURI)
			if test.priorLabel {
				assert.Equal(t, inMemoryModerationLabelDecision{actionID: prior.ID, active: true}, decision)
			} else {
				assert.False(t, exists, "no label decision may be written")
			}
		})
	}
}

func TestAutoLabelContentResultIdempotencyAfterAdminRetraction(t *testing.T) {
	scenario := newAutoLabelScenario(nil)
	applied, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
	require.NoError(t, err)
	require.NotNil(t, applied)
	require.NotNil(t, applied.Action)
	retracted, err := scenario.service.RetractContentLabel(t.Context(), removeRulesAdminDID, moderation.RetractContentLabelRequest{
		ActionID: applied.Action.ID, ReviewedSubject: &moderation.StrongRef{URI: postRulesURI, CID: postRulesCID},
		ExpectedVersion: applied.State.Version, IdempotencyKey: "retract-automatic",
	})
	require.NoError(t, err)
	require.NotNil(t, retracted)
	require.Equal(t, moderation.OutcomeApplied, retracted.Outcome)
	require.Len(t, scenario.store.state.actions, 2)

	replayed, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
	require.NoError(t, err)
	require.NotNil(t, replayed)
	assert.Len(t, scenario.store.state.actions, 2, "the same result must not label again after a retraction")
	decision, _ := autoLabelDecision(scenario.store, postRulesURI)
	assert.False(t, decision.active, "the retracted label must stay inactive")

	newResult := scenario.request
	newResult.ResultID = autoLabelOtherResultID
	relabelled, err := scenario.service.AutoLabelContent(t.Context(), newResult)
	require.NoError(t, err)
	require.NotNil(t, relabelled)
	require.Equal(t, moderation.OutcomeApplied, relabelled.Outcome)
	require.NotNil(t, relabelled.Action)
	assert.Equal(t, &moderation.AutomaticAttribution{
		ResultID: 4343, ModelID: "vision-model-2026-11", PolicyVersion: "v3",
	}, relabelled.Action.Automatic)
	assert.Len(t, scenario.store.state.actions, 3)
	decision, _ = autoLabelDecision(scenario.store, postRulesURI)
	assert.Equal(t, inMemoryModerationLabelDecision{actionID: relabelled.Action.ID, active: true}, decision)
}

func TestAdminActionViewAutomaticAttribution(t *testing.T) {
	automatic := modlogTestAction()
	automatic.Action = moderation.ActionLabel
	automatic.LabelValue = moderation.LabelNSFW
	automatic.Reason = ""
	automatic.PrivateNote = ""
	automatic.ActorDID = automatic.AuthorityDID
	automatic.Automatic = &moderation.AutomaticAttribution{ResultID: 4242, ModelID: "vision-model-2026-11", PolicyVersion: "v3"}

	adminObject, _ := modlogJSON(t, moderation.NewAdminActionView(automatic))
	assert.Equal(t, map[string]any{
		"resultId": float64(4242), "modelId": "vision-model-2026-11", "policyVersion": "v3",
	}, adminObject["automatic"])

	publicObject, _ := modlogJSON(t, moderation.NewActionView(automatic))
	assert.NotContains(t, publicObject, "automatic", "the public log must not carry automatic attribution")

	manual := automatic
	manual.Automatic = nil
	manualObject, _ := modlogJSON(t, moderation.NewAdminActionView(manual))
	assert.NotContains(t, manualObject, "automatic")
}

// TestAlreadyMarkedNSFWSuppression: with the pre-check registered, a subject
// the transaction reports as already marked nsfw (self-labelled or in an nsfw
// community) is left unlabelled and the skip is logged; an unmarked subject
// is labelled; a failed check fails the call. Not parallel: it captures the
// default logger.
func TestAlreadyMarkedNSFWSuppression(t *testing.T) {
	injected := errors.New("injected marked check failure")
	for _, test := range []struct {
		name        string
		change      func(*autoLabelScenario)
		marked      bool
		checkErr    error
		wantErr     error
		wantOutcome string
		wantActions int
		wantLogged  bool
	}{
		{name: "post already marked", marked: true, wantOutcome: moderation.OutcomeUnchanged, wantLogged: true},
		{name: "comment already marked", change: autoLabelTargetComment, marked: true, wantOutcome: moderation.OutcomeUnchanged, wantLogged: true},
		{name: "post not marked", wantOutcome: moderation.OutcomeApplied, wantActions: 1},
		{name: "marked check fails", checkErr: injected, wantErr: injected},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logged bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo})))
			t.Cleanup(func() { slog.SetDefault(previous) })

			scenario := newAutoLabelScenario(func(config *moderation.Config) {
				config.AutoLabelPreChecks = []moderation.AutoLabelPreCheck{moderation.AlreadyMarkedNSFWSuppression()}
			})
			if test.change != nil {
				test.change(&scenario)
			}
			scenario.store.markedNSFW = map[string]bool{scenario.request.Subject.URI: test.marked}
			scenario.store.failSubjectMarkedNSFW = test.checkErr

			result, err := scenario.service.AutoLabelContent(t.Context(), scenario.request)
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				assert.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, test.wantOutcome, result.Outcome)
			}
			assert.Len(t, scenario.store.state.actions, test.wantActions, "label actions written")
			_, decided := autoLabelDecision(scenario.store, scenario.request.Subject.URI)
			assert.Equal(t, test.wantActions == 1, decided, "label decision written")
			if test.wantLogged {
				assert.Contains(t, logged.String(), "auto_label_skipped_already_marked")
			} else {
				assert.NotContains(t, logged.String(), "auto_label_skipped_already_marked")
			}
		})
	}
}
