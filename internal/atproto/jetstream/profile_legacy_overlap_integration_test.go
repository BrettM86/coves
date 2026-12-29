//go:build integration

package jetstream

import (
	"context"
	"testing"

	"Coves/internal/core/users"

	"github.com/stretchr/testify/require"
)

func TestLegacyProfileConfirmationOverlap(t *testing.T) {
	for _, change := range []string{"profile", "same URL refresh", "reinstatement"} {
		for _, order := range []string{"confirmation first", "change first"} {
			t.Run(change+"/"+order, func(t *testing.T) {
				name := "legacy"
				s := legacyProfile(t, users.UpdateProfileInput{DisplayName: &name})
				rev := increasingTIDs(t, 2)
				edit, newer := plainProfile(t, rev[0], "edit"), plainProfile(t, rev[1], "newer")
				pauseEdit := func(event *JetstreamEvent) func() error {
					return pausedProfile(t, func(pause func(context.Context)) error {
						return s.feed(nil, users.WithProfileBackfill(currentProfile(event, pause))).HandleEvent(s.ctx, event)
					})
				}
				finish := pauseEdit(edit)
				first := order == "confirmation first"
				if change == "profile" {
					other := pauseEdit(newer)
					name = "newer"
					if first {
						name = "edit"
						finish, other = other, finish
						edit, newer = newer, edit
					}
					require.NoError(t, other())
					s.guardedProgress(t, "", "")
				} else {
					if first {
						require.NoError(t, finish())
						name = "edit"
						require.Equal(t, name, s.row(t).DisplayName)
						s.guardedProgress(t, "", "")
					}
					if change == "reinstatement" {
						require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
						s.login(t)
						name = ""
					} else {
						_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
						require.NoError(t, err)
					}
				}
				winner := s.progress(t)
				check := func() {
					t.Helper()
					require.Equal(t, name, s.row(t).DisplayName)
					require.Equal(t, winner, s.progress(t))
				}
				if !first || change == "profile" {
					if change == "reinstatement" {
						require.NoError(t, finish()) // old lifetime is discarded
					} else {
						require.ErrorIs(t, finish(), ErrUnresolvedReference)
					}
				}
				check()
				s.deliverCurrent(t, edit, newer)
				check()
			})
		}
	}
}
