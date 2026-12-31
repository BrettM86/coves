//go:build integration

package oauth

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/saves"
	"Coves/internal/db/postgres/savesindex"
)

type queuedAccess struct {
	saves.PageAccess
	waiting atomic.Bool
	pinned  chan struct{}
}

func (a *queuedAccess) SavesReadGrant(ctx context.Context, owner syntax.DID, session string) (saves.GrantWork, error) {
	w, err := a.PageAccess.SavesReadGrant(ctx, owner, session)
	if a.waiting.Swap(false) {
		close(a.pinned)
	}
	return w, err
}

func TestUnsaveStreamCycle(t *testing.T) {
	for _, scenario := range []string{"queued change", "withdrawal", "restart after partial", "pilot cutoff", "withdrawal and cutoff"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			f := newStreamFixture(t)
			f.process(t, f.owner, streamFrame(f.owner, 1, streamKey), "")
			h := f.in.Handler
			access := &queuedAccess{PageAccess: h, pinned: make(chan struct{})}
			ids := []saves.Identity{{Key: streamKey, CID: streamCID}}
			if scenario != "queued change" {
				f.process(t, f.owner, streamFrame(f.owner, 2, streamOther), "")
				ids = append(ids, saves.Identity{Key: streamOther, CID: streamCID})
			}
			var deleted []string
			s := &saves.SaveService{
				Provisioner: saves.Provisioner{Access: access, Visible: func(context.Context, string, string) (bool, error) { return true, nil }, Discovery: knownSpaceDiscovery(h)},
				Tokens:      saves.PageTokens{7}, KeyHistory: h.SavesKeyHistory,
				Indexed: func(ctx context.Context, w saves.GrantWork, _ []string) (map[string][]saves.Identity, error) {
					groups, _, err := savesindex.Groups(ctx, f.db, w, "all", 1, saves.Position{})
					indexed := make(map[string][]saves.Identity)
					for _, g := range groups {
						indexed[g.Subject] = g.Identities
					}
					return indexed, err
				},
				SyncIssue: func(context.Context, saves.GrantWork) {},
				Observe: func(context.Context, saves.GrantWork, string, string) (saves.Group, error) {
					return saves.Group{Subject: streamSubject, Identities: ids}, nil
				},
				Delete: func(_ context.Context, _ saves.GrantWork, _, key string) error {
					deleted = append(deleted, key)
					if scenario == "withdrawal" || scenario == "withdrawal and cutoff" {
						require.NoError(t, withdrawalConfirm(t.Context(), f.in))
					}
					if scenario == "pilot cutoff" || scenario == "withdrawal and cutoff" {
						setPilot(t, h, "off")
					}
					if scenario == "restart after partial" && len(deleted) == 2 {
						return saves.ErrScopeRetry
					}
					return nil
				},
			}
			version := s.Tokens.Version(f.owner, streamSubject, ids)
			unsave := func() (saves.PageItem, error) {
				return s.Unsave(ctx, f.web.DID, f.web.SessionID, streamSubject, version)
			}
			if scenario != "queued change" {
				got, err := unsave()
				require.Zero(t, got)
				if scenario == "withdrawal" || scenario == "withdrawal and cutoff" {
					require.ErrorIs(t, err, ErrSavesNotAuthorized)
					require.NotErrorIs(t, err, ErrSavesPilotOff)
					require.Len(t, deleted, 1)
					return
				}
				require.ErrorIs(t, err, saves.ErrOutcomeUnknown)
				if scenario == "pilot cutoff" {
					require.Len(t, deleted, 1)
					return
				}
				restarted := newSavesCycleInstance(t, f.in.f, f.db).Handler
				s.Provisioner.Access = restarted
				_, err = unsave()
				require.ErrorIs(t, err, ErrSavesReconnect)
				complete, err := restarted.CheckSavesGrantCoverage(t.Context())
				require.True(t, complete)
				require.ErrorIs(t, err, errSavesRefreshUnavailable, "fixture peer cannot refresh")
				_, err = restarted.SavesReadGrant(ctx, f.web.DID, f.web.SessionID)
				require.NoError(t, err)
				require.ElementsMatch(t, []string{streamKey, streamOther}, deleted)
				f.records(t, f.owner, streamKey, streamOther)
				return
			}

			// Hold Save inside observation while Unsave pins its requesting grant.
			observe := s.Observe
			entered, release := make(chan struct{}), make(chan struct{})
			var first atomic.Bool
			s.Observe = func(ctx context.Context, w saves.GrantWork, session, subject string) (saves.Group, error) {
				if !first.Swap(true) {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						return saves.Group{}, ctx.Err()
					}
				} else {
					select {
					case <-release:
					default:
						t.Error("observed during Save")
					}
				}
				return observe(ctx, w, session, subject)
			}
			saved, removed := make(chan error, 1), make(chan error, 1)
			go func() { _, err := s.Save(ctx, f.web.DID, f.web.SessionID, streamSubject); saved <- err }()
			select {
			case <-entered:
			case err := <-saved:
				t.Fatalf("Save exited before observation: %v", err)
			}
			access.waiting.Store(true)
			go func() { _, err := unsave(); removed <- err }()
			select {
			case <-access.pinned:
			case err := <-removed:
				t.Fatalf("Unsave finished before Save released: %v", err)
			}
			f.process(t, f.owner, streamFrame(f.owner, 2, streamOther), "")
			close(release)
			require.NoError(t, <-saved)
			require.ErrorIs(t, <-removed, saves.ErrStaleVersion)
			require.Empty(t, deleted)

			// Refresh, then a later save arrives outside the frozen pair.
			ids = append(ids, saves.Identity{Key: streamOther, CID: streamCID})
			version = s.Tokens.Version(f.owner, streamSubject, ids)
			_, err := unsave()
			require.NoError(t, err)
			require.ElementsMatch(t, []string{streamKey, streamOther}, deleted)
			f.records(t, f.owner, streamKey, streamOther)
			const fresh = "3l2rf77f6ww24"
			f.process(t, f.owner, streamFrame(f.owner, 3, fresh), "")
			for i, key := range deleted {
				frame := streamFrame(f.owner, uint64(4+i), key)
				frame.Operation, frame.CID, frame.Record = "delete", "", nil
				f.process(t, f.owner, frame, "")
			}
			groups, _, err := savesindex.Groups(ctx, f.db, f.owner, "all", 1, saves.Position{})
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Equal(t, []saves.Identity{{Key: fresh, CID: streamCID}}, groups[0].Identities)
		})
	}
}
