//go:build integration

package moderation_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community comment removal and restore notifications written by the
// expired-intent sweep completing a lost removal or restore (C5).

// C5: M's removal or M2's restore of the comment commits with its response
// lost and no retry or firehose copy arrives. The expired-intent sweep
// completes the intent with one row naming the intent's actor; a second sweep
// and the removal's late firehose copy write nothing more. A forced write
// failure fails the sweep and leaves the intent open and the decision as it
// was.
func TestCommunityCommentRemovalNotificationDB_SweepCompletesTheIntent(t *testing.T) {
	t.Parallel()
	sweep := func(t *testing.T, f *communityCommentDBFixture, _ seededCommunityComment) error {
		f.pastIntentExpiry()
		_, err := f.service.SweepExpiredIntents(context.Background())
		return err
	}
	sweepAgain := func(t *testing.T, f *communityCommentDBFixture, _ seededCommunityComment) {
		swept, err := f.service.SweepExpiredIntents(context.Background())
		require.NoError(t, err, "the second sweep runs")
		assert.Zero(t, swept, "the second sweep finds no open intent")
	}
	removalCopy := func(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment) {
		require.NoError(t, deliverLostCommentRemovalCopy(t, f, comment), "the late firehose copy is handled")
	}
	loseRemoval := func(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment) {
		loseCommentRemoval(t, f, comment)
	}
	loseRestore := func(t *testing.T, f *communityCommentDBFixture, _ seededCommunityComment) {
		loseCommentRestore(t, f)
	}
	for _, row := range []struct {
		name  string
		setup func(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment)
		fail  bool
		// after runs once the sweep is checked and must change nothing.
		after []func(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment)
		want  commentRemovalNotificationOutcome
	}{
		{
			name: "lost removal swept, then swept again and copied by the firehose", setup: loseRemoval,
			after: []func(*testing.T, *communityCommentDBFixture, seededCommunityComment){sweepAgain, removalCopy},
			want:  commentRemovalNotificationOutcome{rows: []wantContentRow{commentRemovedByModerator}, removed: true, version: 1},
		},
		{
			name: "lost restore swept, then swept again", setup: loseRestore,
			after: []func(*testing.T, *communityCommentDBFixture, seededCommunityComment){sweepAgain},
			want: commentRemovalNotificationOutcome{
				rows: []wantContentRow{commentRemovedByModerator, commentRestoredBySecondModerator}, version: 2,
			},
		},
		{
			name: "lost removal whose notification write fails", setup: loseRemoval, fail: true,
			want: commentRemovalNotificationOutcome{err: true, rows: []wantContentRow{}, openIntents: 1},
		},
		{
			name: "lost restore whose notification write fails", setup: loseRestore, fail: true,
			want: commentRemovalNotificationOutcome{
				err: true, rows: []wantContentRow{commentRemovedByModerator}, removed: true, version: 1, openIntents: 1,
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityCommentDBFixture(t)
			comment := f.seedThread(t).Comment
			row.setup(t, f, comment)
			actionsBefore := f.commentActions(t, comment.URI)
			if row.fail {
				failModerationNotifications(t, f.db, postDBAuthor)
			}

			err := sweep(t, f, comment)

			assertCommentRemovalNotificationOutcome(t, f, err, row.want)
			if row.fail {
				assert.Equal(t, actionsBefore, f.commentActions(t, comment.URI), "no action is logged")
			}
			for _, after := range row.after {
				after(t, f, comment)
				assertCommentRemovalNotificationOutcome(t, f, nil, row.want)
			}
		})
	}
}
