package moderation_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Instance-scope NSFW label applies and retractions are omitted from the
// public modlog; community-scope ones are listed like other community entries.
// The admin log keeps them all.

const labelExclusionCommunityDID = "did:plc:labelcommunity"

// TestModlogPublicLabelActionFilters pins that the public log accepts an
// action=label or action=retract-label filter only together with a community
// filter, and then asks the store to withhold instance-scope label actions.
func TestModlogPublicLabelActionFilters(t *testing.T) {
	for _, action := range []string{moderation.ActionLabel, moderation.ActionRetractLabel} {
		t.Run(action+"/public with community", func(t *testing.T) {
			store := newInMemoryModerationStore(time.Now())
			_, err := modlogFilterList(t, modlogFilterService(store, nil, nil), false,
				moderation.ListActionsParams{Action: action, Community: labelExclusionCommunityDID}, "")
			require.NoError(t, err)
			require.Len(t, store.listQueries, 1)
			assert.Equal(t, action, store.listQueries[0].Action)
			assert.Equal(t, labelExclusionCommunityDID, store.listQueries[0].CommunityDID)
			assert.True(t, store.listQueries[0].ExcludeInstanceLabelActions)
		})
		t.Run(action+"/public without community", func(t *testing.T) {
			store := newInMemoryModerationStore(time.Now())
			page, err := modlogFilterList(t, modlogFilterService(store, nil, nil), false, moderation.ListActionsParams{Action: action}, "")
			require.ErrorIs(t, err, moderation.ErrInvalidRequest)
			assert.Nil(t, page)
			assert.Empty(t, store.listQueries, "a refused public filter must not reach the store")
		})
		t.Run(action+"/admin", func(t *testing.T) {
			store := newInMemoryModerationStore(time.Now())
			_, err := modlogFilterList(t, modlogFilterService(store, nil, nil), true, moderation.ListActionsParams{Action: action}, "")
			require.NoError(t, err)
			require.Len(t, store.listQueries, 1)
			assert.Equal(t, action, store.listQueries[0].Action)
			assert.False(t, store.listQueries[0].ExcludeInstanceLabelActions)
		})
	}
}

func TestModlogExcludeInstanceLabelActionsOnPublicQueriesOnly(t *testing.T) {
	for _, test := range []struct {
		name   string
		params moderation.ListActionsParams
	}{
		{"unfiltered", moderation.ListActionsParams{}},
		{"subject", moderation.ListActionsParams{Subject: modlogTestAction().SubjectURI}},
		{"collection", moderation.ListActionsParams{Collection: moderation.PostV2Collection}},
		{"community", moderation.ListActionsParams{Community: "did:plc:community"}},
		{"actor", moderation.ListActionsParams{Actor: "did:plc:actor"}},
		{"authority", moderation.ListActionsParams{Authority: "did:plc:authority"}},
		{"action", moderation.ListActionsParams{Action: moderation.ActionRemove}},
		{"origin", moderation.ListActionsParams{Origin: moderation.OriginLocal}},
		{"time range", moderation.ListActionsParams{Since: "2026-09-28T12:00:00Z", Until: "2026-09-29T12:00:00Z"}},
	} {
		for _, admin := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/admin=%t", test.name, admin), func(t *testing.T) {
				store := newInMemoryModerationStore(time.Now())
				store.listRows = modlogCursorRows()
				service := modlogFilterService(store, nil, nil)
				params := test.params
				params.Limit = modlogLimit(1)
				page, err := modlogFilterList(t, service, admin, params, "")
				require.NoError(t, err)
				params.Cursor = modlogPageCursor(t, page)
				require.NotEmpty(t, params.Cursor)
				_, err = modlogFilterList(t, service, admin, params, "")
				require.NoError(t, err)
				require.Len(t, store.listQueries, 2)
				for index, query := range store.listQueries {
					assert.Equal(t, !admin, query.ExcludeInstanceLabelActions, "query %d", index)
				}
				require.NotNil(t, store.listQueries[1].Before, "the second query must be a cursor page")
			})
		}
	}
}

// labelLeakingStore returns its rows whatever the query asks, standing in for
// SQL that disagrees with the Go rule.
type labelLeakingStore struct {
	*inMemoryModerationStore
	rows []moderation.Action
}

func (store *labelLeakingStore) ListActions(context.Context, moderation.ActionListQuery) ([]moderation.Action, error) {
	return append([]moderation.Action(nil), store.rows...), nil
}

// SQL and Go must agree on the excluded kinds. An instance-scope label row
// returned under ExcludeInstanceLabelActions means they disagree, and the
// public page fails closed.
func TestModlogListFailsClosedWhenStoreReturnsInstanceLabelActionPublicly(t *testing.T) {
	for _, kind := range []string{moderation.ActionLabel, moderation.ActionRetractLabel} {
		for _, lookAhead := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/look-ahead=%t", kind, lookAhead), func(t *testing.T) {
				rows := modlogCursorRows()
				index := 0
				if lookAhead {
					index = 2 // The unprojected look-ahead row still proves the disagreement.
				}
				rows[index].Action = kind
				rows[index].LabelValue = moderation.LabelNSFW
				store := &labelLeakingStore{inMemoryModerationStore: newInMemoryModerationStore(time.Now()), rows: rows}
				service := moderation.NewService(&fakeSubjectReader{}, store,
					moderation.Config{InstanceDID: "did:web:instance.example", CursorSecret: "secret-one"})
				for _, params := range []moderation.ListActionsParams{
					{Limit: modlogLimit(2)},
					{Limit: modlogLimit(2), Subject: modlogTestAction().SubjectURI},
				} {
					page, err := modlogFilterList(t, service, false, params, "")
					require.ErrorIs(t, err, moderation.ErrModerationUnavailable)
					assert.Nil(t, page)
					_, err = modlogFilterList(t, service, true, params, "")
					require.NoError(t, err, "the admin log serves label actions")
				}
			})
		}
	}
}

// labelExclusionCommunityRow is a community-scope label action in
// labelExclusionCommunityDID by actorDID ("" for an actorless one).
func labelExclusionCommunityRow(row moderation.Action, kind, actorDID string) moderation.Action {
	row.Action = kind
	row.LabelValue = moderation.LabelNSFW
	row.ActorDID = actorDID
	row.AuthorityDID = labelExclusionCommunityDID
	row.ScopeKind = moderation.ScopeCommunity
	row.ScopeCommunityDID = labelExclusionCommunityDID
	row.SubjectCommunityDID = labelExclusionCommunityDID
	return row
}

// A community-scope label or retract-label row the store returns publicly is
// not a disagreement: the public page serves it, naming its actor when it has
// one and omitting the actor when it is actorless.
func TestModlogListServesCommunityLabelActionsPublicly(t *testing.T) {
	rows := modlogCursorRows()[:2]
	rows[0] = labelExclusionCommunityRow(rows[0], moderation.ActionLabel, "did:plc:communitymoderator")
	rows[1] = labelExclusionCommunityRow(rows[1], moderation.ActionRetractLabel, "")
	store := &labelLeakingStore{inMemoryModerationStore: newInMemoryModerationStore(time.Now()), rows: rows}
	service := moderation.NewService(&fakeSubjectReader{}, store,
		moderation.Config{InstanceDID: "did:web:instance.example", CursorSecret: "secret-one"})

	for _, params := range []moderation.ListActionsParams{
		{},
		{Community: labelExclusionCommunityDID},
		{Community: labelExclusionCommunityDID, Action: moderation.ActionLabel},
	} {
		page, err := service.ListActions(t.Context(), params)
		require.NoError(t, err, "params %+v", params)
		require.NotNil(t, page)
		require.Len(t, page.Actions, 2)
		labelEntry, retractionEntry := page.Actions[0], page.Actions[1]
		assert.Equal(t, moderation.ActionLabel, labelEntry.Action)
		assert.Equal(t, moderation.ScopeView{Kind: moderation.ScopeCommunity, CommunityDID: labelExclusionCommunityDID}, labelEntry.Scope)
		require.NotNil(t, labelEntry.Actor, "a moderator's label names its actor")
		assert.Equal(t, "did:plc:communitymoderator", labelEntry.Actor.DID)
		assert.Equal(t, moderation.ActionRetractLabel, retractionEntry.Action)
		assert.Nil(t, retractionEntry.Actor, "an actorless entry has no actor")
	}
}

// A label or retract-label row carries the post's current text, which the
// AppView may hide from the public (a pending or removed post). The public
// log withholds it on community-scope entries; the admin log keeps it.
func TestModlogWithholdsLabelContentSnapshotPublicly(t *testing.T) {
	snapshot := &moderation.ContentSnapshot{
		Title: "pending post title", Text: "pending post body", LinkURL: "https://example.com/pending", CapturedCID: "bafypending",
	}
	for _, kind := range []string{moderation.ActionLabel, moderation.ActionRetractLabel} {
		t.Run(kind, func(t *testing.T) {
			row := labelExclusionCommunityRow(modlogTestAction(), kind, "did:plc:communitymoderator")
			row.SubjectURI = "at://did:plc:author/" + moderation.PostV2Collection + "/3mwmypost"
			row.SubjectCollection = moderation.PostV2Collection
			row.ContentSnapshot = snapshot

			public := moderation.NewActionView(row)
			assert.Nil(t, public.ContentSnapshot, "a public label entry never carries the post's text")
			require.NotNil(t, public.Subject, "the public entry still names its subject")

			admin := moderation.NewAdminActionView(row)
			require.NotNil(t, admin.ContentSnapshot, "the admin log keeps the post's current text")
			assert.Equal(t, "pending post title", admin.ContentSnapshot.Title)
			assert.Equal(t, "pending post body", admin.ContentSnapshot.Text)
			assert.Equal(t, "https://example.com/pending", admin.ContentSnapshot.LinkURL)
			assert.Nil(t, admin.Action.ContentSnapshot, "the admin entry's public projection withholds it too")
		})
	}
}
