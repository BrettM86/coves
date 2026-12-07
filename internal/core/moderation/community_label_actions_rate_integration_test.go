//go:build integration

package moderation_test

import (
	"testing"
	"time"

	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// labelRateAttemptAt is when each attempt is made; the window of an hour
// starts at 11:30.
var labelRateAttemptAt = rosterClockStart.Add(30 * time.Minute)

// labelRatePriorURI is a post a prior label activity was about; nothing
// indexes it.
func labelRatePriorURI(rkey string) string {
	return "at://" + postDBAuthor + "/" + moderation.PostV2Collection + "/" + rkey
}

// insertLabelRateAction logs a local, non-admin community label or
// retract-label of subjectURI by actorDID in rosteralpha at createdAt.
func insertLabelRateAction(t *testing.T, f *communityLabelDBFixture, id, action, actorDID, subjectURI string, createdAt time.Time) {
	t.Helper()
	_, err := f.db.Exec(`
		INSERT INTO moderation_actions (id, actor_did, authority_did, scope_kind, scope_community_did,
			subject_uri, subject_collection, subject_community_did, action, label_value, origin, admin_acting, created_at)
		VALUES ($1, $2, $3, 'community', $3, $4, $5, $3, $6, 'nsfw', 'local', false, $7)
	`, id, actorDID, rosterCommunity, subjectURI, moderation.PostV2Collection, action, createdAt)
	require.NoError(t, err, "fixture: label action %s", id)
}

// insertLabelRateIntent stores M's non-admin intent writing the contentLabel
// record of subjectURI in rosteralpha, created at createdAt: open, or
// completed with actionID.
func insertLabelRateIntent(t *testing.T, f *communityLabelDBFixture, id, state, subjectURI string, createdAt time.Time, actionID string) {
	t.Helper()
	rkey := moderation.CommunityContentLabelRecordKey(subjectURI, moderation.CommunityContentLabelValueNSFW)
	var commitRev, finishedAt, action any
	if state == "completed" {
		commitRev, action, finishedAt = rosterHeadOneRev, actionID, createdAt.Add(time.Second)
	}
	_, err := f.db.Exec(`
		INSERT INTO community_write_intents (id, action, actor_did, admin_acting, community_did, subject_did, subject_uri,
			target_uri, op, record, guard_commit_cid, guard_rev, idempotency_key, fingerprint,
			idempotency_retention_microseconds, state, commit_rev, action_id, created_at, expires_at, finished_at)
		VALUES ($1, 'label', $2, false, $3, $4, $5,
			'at://' || $3 || '/' || $6 || '/' || $7, 'create', '{}'::jsonb, $8, $9, $1, $1,
			86400000000, $10, $11, $12, $13, $14, $15)
	`, id, rosterModerator, rosterCommunity, postDBAuthor, subjectURI,
		moderation.ContentLabelCollection, rkey, rosterHeadZeroCID, rosterHeadZeroRev,
		state, commitRev, action, createdAt, labelRateAttemptAt.Add(time.Hour), finishedAt)
	require.NoError(t, err, "fixture: label intent %s", id)
}

// B12: LabelLimits, set through the service config, count each moderator's
// and the community's local non-admin label and retract-label actions plus
// open label intents within the window, each once. Removals do not count.
// A refused mark writes nothing; an allowed one marks the subject.
func TestCommunityLabelActionsDB_LabelLimits(t *testing.T) {
	t.Parallel()
	start := rosterClockStart
	tests := []struct {
		name   string
		limits moderation.CommunityRemovalLimits
		// seed records the prior activity, before the attempt time.
		seed func(t *testing.T, f *communityLabelDBFixture)
		// actors each mark their own fresh post at labelRateAttemptAt.
		actors  []string
		wantErr error
	}{
		{
			name:   "per moderator: a label, a retract-label and an open label intent reach M's limit",
			limits: moderation.CommunityRemovalLimits{PerModerator: 3, PerCommunity: 100, Window: time.Hour},
			seed: func(t *testing.T, f *communityLabelDBFixture) {
				insertLabelRateAction(t, f, "rate-label-m", moderation.ActionLabel, rosterModerator,
					labelRatePriorURI("3klabelprior1"), start)
				insertLabelRateAction(t, f, "rate-retract-m", moderation.ActionRetractLabel, rosterModerator,
					labelRatePriorURI("3klabelprior1"), start.Add(time.Minute))
				insertLabelRateIntent(t, f, "rate-intent-open-m", "open", labelRatePriorURI("3klabelprior2"),
					start.Add(2*time.Minute), "")
			},
			actors:  []string{rosterModerator},
			wantErr: moderation.ErrRateLimited,
		},
		{
			name:   "per community: M's two labels and M2's retract-label reach the community limit for either",
			limits: moderation.CommunityRemovalLimits{PerModerator: 100, PerCommunity: 3, Window: time.Hour},
			seed: func(t *testing.T, f *communityLabelDBFixture) {
				insertLabelRateAction(t, f, "rate-label-m-1", moderation.ActionLabel, rosterModerator,
					labelRatePriorURI("3klabelprior1"), start)
				insertLabelRateAction(t, f, "rate-label-m-2", moderation.ActionLabel, rosterModerator,
					labelRatePriorURI("3klabelprior2"), start.Add(time.Minute))
				insertLabelRateAction(t, f, "rate-retract-m2", moderation.ActionRetractLabel, rosterSecondModerator,
					labelRatePriorURI("3klabelprior3"), start.Add(2*time.Minute))
			},
			actors:  []string{rosterModerator, rosterSecondModerator},
			wantErr: moderation.ErrRateLimited,
		},
		{
			name:   "removals do not count: M's two post removals and a comment removal",
			limits: moderation.CommunityRemovalLimits{PerModerator: 2, PerCommunity: 2, Window: time.Hour},
			seed: func(t *testing.T, f *communityLabelDBFixture) {
				for i, rkey := range []string{"3kremovalprior1", "3kremovalprior2"} {
					post := f.seedAcceptedPost(t, postDBSeedFor(rkey))
					f.clock.Set(start.Add(time.Duration(i) * time.Minute))
					_, err := f.removePost(rosterModerator, post.URI, "spam", postDBRemovalReason, postDBSeededVersion,
						"rate-remove-"+rkey)
					require.NoError(t, err, "fixture: M removes post %s", rkey)
				}
				thread := f.seedThread(t)
				f.clock.Set(start.Add(2 * time.Minute))
				_, err := f.removeComment(rosterModerator, thread.Comment.URI, "spam", commentRemovalReason,
					f.commentVersion(t, thread.Comment.URI), "rate-remove-comment")
				require.NoError(t, err, "fixture: M removes the comment")
				var removals int
				require.NoError(t, f.db.QueryRow(`
					SELECT COUNT(*) FROM moderation_actions
					WHERE scope_community_did = $1 AND actor_did = $2 AND origin = 'local'
					  AND action IN ('remove', 'apply-removal')
				`, rosterCommunity, rosterModerator).Scan(&removals))
				require.Equal(t, 3, removals, "fixture: M's three removals are logged")
			},
			actors: []string{rosterModerator},
		},
		{
			name:   "one below the limit: two completed labels, each with its completed intent, count twice",
			limits: moderation.CommunityRemovalLimits{PerModerator: 3, PerCommunity: 3, Window: time.Hour},
			seed: func(t *testing.T, f *communityLabelDBFixture) {
				for i, rkey := range []string{"3klabelprior1", "3klabelprior2"} {
					at := start.Add(time.Duration(i) * time.Minute)
					id := "rate-label-completed-" + rkey
					insertLabelRateAction(t, f, id, moderation.ActionLabel, rosterModerator, labelRatePriorURI(rkey), at)
					insertLabelRateIntent(t, f, "rate-intent-completed-"+rkey, "completed", labelRatePriorURI(rkey), at, id)
				}
			},
			actors: []string{rosterModerator},
		},
		{
			name:   "older than the window: a label, a retract-label and an open label intent at 10:00",
			limits: moderation.CommunityRemovalLimits{PerModerator: 1, PerCommunity: 1, Window: time.Hour},
			seed: func(t *testing.T, f *communityLabelDBFixture) {
				old := start.Add(-2 * time.Hour)
				insertLabelRateAction(t, f, "rate-label-old", moderation.ActionLabel, rosterModerator,
					labelRatePriorURI("3klabelprior1"), old)
				insertLabelRateAction(t, f, "rate-retract-old", moderation.ActionRetractLabel, rosterModerator,
					labelRatePriorURI("3klabelprior1"), old.Add(time.Minute))
				insertLabelRateIntent(t, f, "rate-intent-open-old", "open", labelRatePriorURI("3klabelprior2"),
					old.Add(2*time.Minute), "")
			},
			actors: []string{rosterModerator},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityLabelDBFixture(t)
			service := f.serviceWithLabelLimits(tt.limits)
			tt.seed(t, f)
			f.clock.Set(labelRateAttemptAt)

			for i, actor := range tt.actors {
				subject := f.seedLabelPost(t, postDBSeedFor("3klabelratetarget"+string(rune('a'+i))))
				f.requireUnlabelled(t, subject)
				version := f.labelVersion(t, subject)
				writesBefore := f.labelWrites()

				result, err := labelContentWith(service, actor, subject, subject.CID, version, "rate-label-"+subject.RecordKey)

				if tt.wantErr != nil {
					assert.ErrorIs(t, err, tt.wantErr, "attempt by %s", actor)
					assert.Nil(t, result)
					assert.Equal(t, writesBefore, f.labelWrites(), "a refused mark writes nothing to the community repo")
					assert.Empty(t, f.labelIntents(t, subject), "a refused mark stores no intent")
					assert.Empty(t, f.labelActions(t, subject), "a refused mark logs no action")
					assert.False(t, f.labelDecision(t, subject).Exists, "a refused mark makes no decision")
					assert.Equal(t, version, f.labelVersion(t, subject), "a refused mark leaves the version")
					continue
				}
				require.NoError(t, err, "attempt by %s is within both limits", actor)
				require.NotNil(t, result)
				decision := f.labelDecision(t, subject)
				assert.True(t, decision.Exists && decision.Active, "the subject is marked")
				assert.Equal(t, []storedLabelAction{localLabelAction(moderation.ActionLabel, actor, false, subject)},
					f.labelActions(t, subject), "one label action names the moderator")
			}
		})
	}
}
