package saves

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"
)

const (
	pageSubject = "at://did:web:posts.example/social.coves.community.postv2/one"
	pageSpace   = "at:space/did:web:owner.example/social.coves.feed.saves/self"
	pageKey     = "3l2rf77f6ww22"
	pageCID     = "bafyreigj3fwnwjuzr35k2kuzmb5dixxczrzjhqkr5srlqplsh6gq3bj3si"
)

func pageGrant() GrantWork {
	return GrantWork{OwnerDID: "did:web:owner.example", Origin: "https://a.example", Generation: 7, Incarnation: "early", GrantSessionID: "private-web"}
}

type pageSource struct {
	Catalogue
	current    GrantWork
	member     bool
	progress   Progress
	recorded   string
	loggedOut  bool
	grantErr   error
	afterState func()
	stateErr   error
}

var errDeniedPage = errors.New("requesting session unavailable")

func (s *pageSource) SavesReadGrant(_ context.Context, did syntax.DID, session string) (GrantWork, error) {
	if s.grantErr != nil {
		return GrantWork{}, s.grantErr
	}
	if s.loggedOut || did != s.current.OwnerDID || session != "web" {
		return GrantWork{}, errDeniedPage
	}
	return s.current, nil
}

func (s *pageSource) SavesReadState(_ context.Context, w GrantWork) (bool, Progress, error) {
	if s.afterState != nil {
		defer s.afterState()
		s.afterState = nil
	}
	if s.stateErr != nil {
		return false, Progress{}, s.stateErr
	}
	if w != s.current {
		return false, Progress{}, errDeniedPage
	}
	return s.member, s.progress, nil
}

func (s *pageSource) RecordSavesSpace(_ context.Context, w GrantWork, space string) error {
	if w != s.current {
		return errDeniedPage
	}
	s.member = true
	s.recorded = space
	return nil
}

func TestSavedProjectionPage(t *testing.T) {
	ctx := t.Context()
	w := pageGrant()
	source := &pageSource{current: w, member: true, progress: Progress{Authorized: true, Backfilled: true, Applied: true, Verification: 7}}
	date := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
	next := Position{SavedAt: date, Key: pageKey}
	ids := []Identity{{Key: pageKey, CID: pageCID}, {Key: "3l2rf77f6ww23", CID: pageCID}}
	service := PageService{Access: source, Tokens: PageTokens{7}, Groups: func(_ context.Context, work GrantWork, filter string, limit int, after Position) ([]Group, Position, error) {
		require.Equal(t, w, work)
		require.Equal(t, "posts", filter)
		require.Equal(t, 1, limit)
		if after == next {
			return []Group{{Subject: pageSubject + "2", SavedAt: date, Identities: []Identity{{Key: "3l2rf77f6ww24", CID: pageCID}}}}, Position{}, nil
		}
		require.Zero(t, after)
		return []Group{{Subject: pageSubject, SavedAt: date, Identities: ids}}, next, nil
	}}
	first, err := service.Read(ctx, w.OwnerDID, "web", "posts", 1, "")
	require.NoError(t, err)
	require.Equal(t, "ready", first.SyncState)
	require.Equal(t, int64(7), first.Verification)
	require.Len(t, first.Items, 1)
	require.NotEmpty(t, first.Cursor)
	item := first.Items[0]
	require.Equal(t, pageSubject, item.Subject)
	require.Equal(t, date, item.SavedAt)
	require.NotEmpty(t, item.SaveVersion)
	require.NoError(t, service.Tokens.CheckVersion(w, pageSubject, ids, item.SaveVersion))
	second, err := service.Read(ctx, w.OwnerDID, "web", "posts", 1, first.Cursor)
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	require.Equal(t, pageSubject+"2", second.Items[0].Subject)
	require.Empty(t, second.Cursor)
	_, err = service.Read(ctx, w.OwnerDID, "web", "comments", 1, first.Cursor)
	require.ErrorIs(t, err, ErrInvalidCursor)
	denied, err := service.Read(ctx, w.OwnerDID, "plain", "posts", 1, first.Cursor)
	require.ErrorIs(t, err, errDeniedPage)
	require.Empty(t, denied.Items)
	require.Empty(t, denied.Cursor)
	service.Groups = func(context.Context, GrantWork, string, int, Position) ([]Group, Position, error) {
		source.current.Incarnation = "replacement"
		return []Group{{Subject: pageSubject, SavedAt: date, Identities: ids}}, next, nil
	}
	stale, err := service.Read(ctx, w.OwnerDID, "web", "posts", 1, "")
	require.Error(t, err)
	require.Empty(t, stale.Items)
	require.Empty(t, stale.Cursor)
}

func TestSavedProjectionTransitions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hidden bool
		change func(*pageSource)
		want   error
	}{
		{"logout", false, func(s *pageSource) { s.loggedOut = true }, errDeniedPage},
		{"new verification", false, func(s *pageSource) { s.progress.Verification++ }, ErrScopeRetry},
		{"import finished", true, func(s *pageSource) { s.progress.Hidden = false }, ErrScopeRetry},
		{"grant replaced during grouping", false, func(s *pageSource) {
			s.current.GrantSessionID = "replacement"
			s.stateErr = errors.New("broker grant gone")
		}, ErrScopeRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := pageGrant()
			source := &pageSource{current: w, member: true, progress: Progress{Authorized: true, Backfilled: true, Applied: true, Hidden: tc.hidden, Verification: 1}}
			if tc.hidden {
				source.afterState = func() { tc.change(source) }
			}
			service := PageService{Access: source, Tokens: PageTokens{4}, Groups: func(context.Context, GrantWork, string, int, Position) ([]Group, Position, error) {
				require.False(t, tc.hidden)
				tc.change(source)
				date := time.Unix(1700000000, 0).UTC()
				return []Group{{Subject: pageSubject, SavedAt: date, Identities: []Identity{{Key: pageKey, CID: pageCID}}}}, Position{SavedAt: date, Key: pageKey}, nil
			}}
			page, err := service.Read(t.Context(), w.OwnerDID, "web", "all", 1, "")
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, page)
		})
	}
}

func TestSavedProjectionRefresh(t *testing.T) {
	outage := errors.New("provider down")
	reconnect := errors.New("paused grant")
	for _, tc := range []struct {
		name, space       string
		lookupErr         error
		grantErr, wantErr error
		state, recorded   string
		change, hidden    bool
		delayed           bool
	}{
		{name: "confirmed absent", state: "ready"},
		{name: "delayed absence when mode turns on during lookup", delayed: true, state: "delayed"},
		{name: "fenced absence", hidden: true, state: "syncing"},
		{name: "found", space: pageSpace, state: "syncing", recorded: pageSpace},
		{name: "wrong self", space: pageSpace + "2"},
		{name: "unsupported", lookupErr: ErrSpacesUnsupported},
		{name: "paused during lookup", lookupErr: errors.Join(errDeniedPage, ErrScopeRetry), grantErr: reconnect, wantErr: reconnect},
		{name: "replaced before recording", change: true, space: pageSpace, wantErr: ErrScopeRetry},
		{name: "transient", lookupErr: outage},
		{name: "late absence", change: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := pageGrant()
			source := &pageSource{current: w, progress: Progress{Authorized: true, Hidden: tc.hidden, Delayed: tc.delayed}}
			service := PageService{Access: source, Tokens: PageTokens{3}, Discovery: &Discovery{Catalogue: source, Lookup: func(_ context.Context, work GrantWork) (string, error) {
				require.Equal(t, w, work)
				if tc.delayed {
					// Enabling mode clears the current delay while discovery is in flight.
					source.progress.Delayed = false
				}
				if tc.change {
					source.current.Generation++
				}
				source.grantErr = tc.grantErr
				return tc.space, tc.lookupErr
			}}}
			page, err := service.Read(t.Context(), w.OwnerDID, "web", "all", 1, "")
			if tc.state == "" {
				require.Zero(t, page)
				require.Error(t, err)
				if tc.wantErr != nil {
					require.ErrorIs(t, err, tc.wantErr)
					require.NotErrorIs(t, err, errDeniedPage)
				} else if tc.lookupErr != nil {
					require.ErrorIs(t, err, tc.lookupErr)
				}
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.recorded, source.recorded)
			require.Equal(t, tc.state, page.SyncState)
			if tc.delayed {
				require.Equal(t, "provider-unavailable", page.Reason)
				require.True(t, page.Retryable)
			}
			require.Empty(t, page.Items)
			require.Empty(t, page.Cursor)
		})
	}
}

func TestSavedProjectionLagEndsDuringGrouping(t *testing.T) {
	for _, rejected := range []uint64{0, 1} {
		w := pageGrant()
		source := &pageSource{current: w, member: true, progress: Progress{Authorized: true, Applied: true, Backfilled: true, Delayed: true}}
		service := PageService{Access: source, Tokens: PageTokens{4}, Groups: func(context.Context, GrantWork, string, int, Position) ([]Group, Position, error) {
			source.progress.Delayed = false
			source.progress.Rejected = rejected
			return nil, Position{}, nil
		}}
		page, err := service.Read(t.Context(), w.OwnerDID, "web", "all", 1, "")
		require.NoError(t, err)
		require.False(t, source.progress.Delayed)
		require.Equal(t, Page{SyncState: "delayed", Reason: "provider-unavailable", Retryable: true}, page)
	}
}

func TestSavedProjectionProgress(t *testing.T) {
	for _, tc := range []struct {
		name           string
		progress       Progress
		state, reason  string
		retry, visible bool
	}{
		{"missing evidence", Progress{Authorized: true}, "syncing", "", false, false},
		{"not applied", Progress{Authorized: true, Backfilled: true}, "syncing", "", false, false},
		{"fenced", Progress{Authorized: true, Hidden: true, PreviouslyComplete: true, Applied: true, Backfilled: true}, "syncing", "", false, false},
		{"failed", Progress{Authorized: true, Failed: true}, "failed", "provider-unavailable", true, false},
		{"failed recheck", Progress{Authorized: true, Failed: true, PreviouslyComplete: true}, "delayed", "provider-unavailable", true, true},
		{"hidden failure", Progress{Authorized: true, Failed: true, PreviouslyComplete: true, Hidden: true}, "failed", "provider-unavailable", true, false},
		{"invalid", Progress{Authorized: true, Applied: true, Backfilled: true, Rejected: 37}, "ready", "invalid-records", false, true},
		{"delayed and invalid", Progress{Authorized: true, Applied: true, Backfilled: true, Delayed: true, Rejected: 37}, "delayed", "provider-unavailable", true, true},
		{"lag", Progress{Authorized: true, PreviouslyComplete: true}, "delayed", "provider-unavailable", true, true},
		{"lag and invalid", Progress{Authorized: true, PreviouslyComplete: true, Rejected: 37}, "delayed", "provider-unavailable", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := pageGrant()
			source := &pageSource{current: w, member: true, progress: tc.progress}
			service := PageService{Access: source, Tokens: PageTokens{4}, Groups: func(context.Context, GrantWork, string, int, Position) ([]Group, Position, error) {
				date := time.Unix(1700000000, 0).UTC()
				return []Group{{Subject: pageSubject, SavedAt: date, Identities: []Identity{{Key: pageKey, CID: pageCID}}}}, Position{SavedAt: date, Key: pageKey}, nil
			}}
			page, err := service.Read(t.Context(), w.OwnerDID, "web", "all", 1, "")
			require.NoError(t, err)
			require.Equal(t, tc.state, page.SyncState)
			require.Equal(t, tc.reason, page.Reason)
			require.Equal(t, tc.retry, page.Retryable)
			if tc.visible {
				require.Len(t, page.Items, 1)
				require.NotEmpty(t, page.Cursor)
			} else {
				require.Empty(t, page.Items)
				require.Empty(t, page.Cursor)
			}
			page.Items = nil
			page.Cursor = ""
			require.Equal(t, Page{SyncState: tc.state, Reason: tc.reason, Retryable: tc.retry}, page)
		})
	}
}
