package saves

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSavesRecoveryEvidence(t *testing.T) {
	e := RecoveryEvidence{Captured: 21, Through: 21, SourceComplete: true, SourceAuthorized: true}
	require.False(t, e.Complete(), "daemon status and sealed cutover are not proof of a quiet tail")
	e.Private, e.Provider = map[string]string{}, map[string]string{}
	require.False(t, e.Complete(), "unfinished authenticated inventory")
	e.InventoryComplete = true
	require.True(t, e.Complete(), "verified empty scope")
	e.Through = 19
	require.False(t, e.Complete(), "replay did not reach the captured cursor")
	e.Through = 21
	e.Provider["3l2rf77f6ww22"] = "cid-a"
	require.False(t, e.Complete(), "PDS-only records must never fill a private stream gap")
	e.Private["3l2rf77f6ww22"] = "cid-b"
	require.False(t, e.Complete(), "same key with a different CID")
	e.Private["3l2rf77f6ww22"] = "cid-a"
	require.True(t, e.Complete())
	e.SourceAuthorized = false
	require.False(t, e.Complete(), "completed but deleted source")
}

func TestSavesRecoveryProgress(t *testing.T) {
	for _, tc := range []struct {
		name     string
		progress Progress
		want     SyncStatus
	}{
		{"tail pending", Progress{Authorized: true, Backfilled: true}, SyncStatus{State: "syncing"}},
		{"import pending", Progress{Authorized: true, Applied: true}, SyncStatus{State: "syncing"}},
		{"verified empty", Progress{Authorized: true, Applied: true, Backfilled: true}, SyncStatus{State: "ready", Visible: true}},
		{"partial", Progress{Authorized: true, Applied: true, Backfilled: true, Rejected: 3}, SyncStatus{State: "ready", Visible: true, Reason: "partial", Rejected: 3}},
		{"lag overrides partial", Progress{Authorized: true, Applied: true, Backfilled: true, Delayed: true, Rejected: 3}, SyncStatus{State: "delayed", Visible: true, Reason: "lag", Retryable: true}},
		{"failed rebuild", Progress{Authorized: true, Failed: true}, SyncStatus{State: "failed", Reason: "sync_failed", Retryable: true}},
		{"last complete view", Progress{Authorized: true, PreviouslyComplete: true}, SyncStatus{State: "delayed", Visible: true, Reason: "lag", Retryable: true}},
		{"lost grant", Progress{PreviouslyComplete: true, Applied: true, Backfilled: true, Rejected: 3}, SyncStatus{State: "failed", Reason: "reconnect", Retryable: true}},
		{"recovery fence", Progress{Authorized: true, PreviouslyComplete: true, Applied: true, Backfilled: true, Hidden: true}, SyncStatus{State: "syncing"}},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.want, tc.progress.Status()) })
	}
}

func TestSavesRecoveryTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	w := GrantWork{OwnerDID: "did:web:owner.example", Origin: "local", Generation: 1, Incarnation: "one", GrantSessionID: "grant"}
	f := Frame{Cursor: 1, Writer: w.OwnerDID.String(), Space: SpaceURI(w.OwnerDID), Operation: "sync"}
	var ops []string
	c := Consumer{Verify: func(ctx context.Context, space string) (GrantWork, string, error) {
		if space == f.Space {
			<-ctx.Done()
			return w, "", ErrScopeRetry
		}
		peer := w
		peer.OwnerDID = "did:web:peer.example"
		return peer, "com.atproto.personalspace.policy", nil
	}, Apply: func(ctx context.Context, _ string, _ GrantWork, c Change) (string, error) {
		ops = append(ops, c.Operation)
		return "", ctx.Err()
	}, Alert: func() { t.Error("timeout stopped peers") }}
	_, err := c.Process(ctx, "archive", f)
	require.NoError(t, err)
	_, err = c.Process(t.Context(), "archive", Frame{Cursor: 2, Writer: "did:web:peer.example", Space: SpaceURI("did:web:peer.example"), Operation: "sync"})
	require.NoError(t, err)
	require.Equal(t, []string{"recover", "sync"}, ops)
}

func TestSavesRecoveryTransient(t *testing.T) {
	const did = "did:web:owner.example"
	w := GrantWork{OwnerDID: did, Origin: "https://coves.example", Incarnation: "89d25d88-6104-4e35-bbe4-11abb1af94ad", Generation: 2, GrantSessionID: "grant"}
	f := Frame{Cursor: 17, TimeUS: 1712102400000000, Space: "at:space/" + did + "/social.coves.feed.saves/self", Writer: did, Operation: "delete", Collection: "social.coves.feed.bookmark", Key: "3l2rf77f6ww22"}
	for name, persistent := range map[string]bool{"recovers": false, "exhausted": true} {
		t.Run(name, func(t *testing.T) {
			attempts := 0
			var got Change
			c := Consumer{Verify: func(context.Context, string) (GrantWork, string, error) {
				attempts++
				if persistent || attempts == 1 {
					prior := w
					prior.GrantSessionID = "prior-session"
					if persistent {
						prior = w
					}
					return prior, "", ErrScopeRetry
				}
				return w, "com.atproto.personalspace.policy", nil
			}, Apply: func(_ context.Context, archive string, work GrantWork, change Change) (string, error) {
				require.Equal(t, "archive-a", archive)
				require.Equal(t, w, work)
				got = change
				return "", nil
			}, Alert: func() { t.Error("trusted transient failure stopped peers") }}
			_, err := c.Process(t.Context(), "archive-a", f)
			require.NoError(t, err)
			if persistent {
				require.Greater(t, attempts, 1)
				require.LessOrEqual(t, attempts, 3)
				require.Equal(t, Change{Cursor: 17, Space: f.Space, Writer: did, Operation: "recover"}, got)
			} else {
				require.Equal(t, "delete", got.Operation)
				require.Equal(t, f.Key, got.Key)
			}
		})
	}
}
