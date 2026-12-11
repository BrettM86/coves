package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/config"
	"Coves/internal/core/feedgen"
)

// fakeHostedCommunityLister returns fixed hosted and unhosted DID lists or
// errors. unhostedLater lists DIDs the consumer unhosts after the sweep read
// the unhosted list: absent from unhosted, but reported by the per-DID check.
type fakeHostedCommunityLister struct {
	dids          []string
	err           error
	unhosted      []string
	unhostedErr   error
	unhostedLater []string
}

func (l fakeHostedCommunityLister) HostedCommunityDIDs(context.Context) ([]string, error) {
	return l.dids, l.err
}

func (l fakeHostedCommunityLister) UnhostedCommunityDIDs(context.Context) ([]string, error) {
	return l.unhosted, l.unhostedErr
}

func (l fakeHostedCommunityLister) IsCommunityUnhosted(_ context.Context, communityDID string) (bool, error) {
	return slices.Contains(l.unhosted, communityDID) || slices.Contains(l.unhostedLater, communityDID), nil
}

// Not parallel: each row replaces slog.Default while the sync runs.
func TestSyncCommunityHostingRecords(t *testing.T) {
	const (
		serverHandle = "instance.pds.test"
		didOne       = "did:plc:hostedcommunityone"
		didTwo       = "did:plc:hostedcommunitytwo"
	)
	withCredentials := config.PDSConfig{URL: "http://pds.test", ServerHandle: serverHandle, ServerRepoPassword: syncTestPassword}

	type hostingPut struct{ rkey, community string }

	for _, tc := range []struct {
		name          string
		pdsCfg        config.PDSConfig
		client        *syncRecordClient
		loginErr      error
		lister        fakeHostedCommunityLister
		wantLoginCall bool
		wantErrorLog  bool
		// wantErrorNamesHandle: an ERROR record's message or attrs contain the server handle.
		wantErrorNamesHandle bool
		// wantPuts, when non-nil, is the exact set of hosting records written.
		wantPuts []hostingPut
	}{
		{
			name:                 "server handle without a password logs an ERROR naming the handle and does not log in",
			pdsCfg:               config.PDSConfig{URL: "http://pds.test", ServerHandle: serverHandle},
			client:               &syncRecordClient{getErr: pds.ErrNotFound},
			lister:               fakeHostedCommunityLister{dids: []string{didOne}},
			wantLoginCall:        false,
			wantErrorLog:         true,
			wantErrorNamesHandle: true,
		},
		{
			name:                 "login failure logs an ERROR naming the handle",
			pdsCfg:               withCredentials,
			client:               &syncRecordClient{getErr: pds.ErrNotFound},
			loginErr:             errors.New("createSession: 401 AuthenticationRequired"),
			lister:               fakeHostedCommunityLister{dids: []string{didOne}},
			wantLoginCall:        true,
			wantErrorLog:         true,
			wantErrorNamesHandle: true,
		},
		{
			name:          "hosted community listing failure logs an ERROR",
			pdsCfg:        withCredentials,
			client:        &syncRecordClient{getErr: pds.ErrNotFound},
			lister:        fakeHostedCommunityLister{err: errors.New("list hosted communities: connection refused")},
			wantLoginCall: true,
			wantErrorLog:  true,
		},
		{
			name:   "a failed hosting record write logs an ERROR",
			pdsCfg: withCredentials,
			client: &syncRecordClient{
				getErr:  pds.ErrNotFound,
				putErrs: map[string]error{didOne: errors.New("putRecord: 500 internal")},
			},
			lister:        fakeHostedCommunityLister{dids: []string{didOne, didTwo}},
			wantLoginCall: true,
			wantErrorLog:  true,
		},
		{
			name:          "every hosted community gets its hosting record and nothing is logged at ERROR",
			pdsCfg:        withCredentials,
			client:        &syncRecordClient{getErr: pds.ErrNotFound},
			lister:        fakeHostedCommunityLister{dids: []string{didOne, didTwo}},
			wantLoginCall: true,
			wantErrorLog:  false,
			wantPuts: []hostingPut{
				{rkey: didOne, community: didOne},
				{rkey: didTwo, community: didTwo},
			},
		},
		{
			name:          "an unhosted community gets no hosting record while the other hosted community does",
			pdsCfg:        withCredentials,
			client:        &syncRecordClient{getErr: pds.ErrNotFound},
			lister:        fakeHostedCommunityLister{dids: []string{didOne, didTwo}, unhosted: []string{didOne}},
			wantLoginCall: true,
			wantErrorLog:  false,
			wantPuts: []hostingPut{
				{rkey: didTwo, community: didTwo},
			},
		},
		{
			name:          "a community unhosted after the unhosted list was read gets no hosting record",
			pdsCfg:        withCredentials,
			client:        &syncRecordClient{getErr: pds.ErrNotFound},
			lister:        fakeHostedCommunityLister{dids: []string{didOne, didTwo}, unhostedLater: []string{didOne}},
			wantLoginCall: true,
			wantErrorLog:  false,
			wantPuts: []hostingPut{
				{rkey: didTwo, community: didTwo},
			},
		},
		{
			name:   "unhosted community listing failure logs an ERROR and writes no hosting record",
			pdsCfg: withCredentials,
			client: &syncRecordClient{getErr: pds.ErrNotFound},
			lister: fakeHostedCommunityLister{
				dids:        []string{didOne, didTwo},
				unhostedErr: errors.New("list unhosted communities: connection refused"),
			},
			wantLoginCall: true,
			wantErrorLog:  true,
			wantPuts:      []hostingPut{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := slog.Default()
			handler := &syncLogHandler{}
			slog.SetDefault(slog.New(handler))
			t.Cleanup(func() { slog.SetDefault(previous) })

			loginCalled := false
			login := func(ctx context.Context, host, handle, password string) (feedgen.RecordClient, error) {
				loginCalled = true
				if tc.loginErr != nil {
					return nil, tc.loginErr
				}
				return tc.client, nil
			}
			now := time.Date(2026, 12, 10, 8, 9, 10, 0, time.UTC)

			syncCommunityHostingRecords(t.Context(), tc.pdsCfg, login, tc.lister, now)

			if loginCalled != tc.wantLoginCall {
				t.Fatalf("login called = %v, want %v", loginCalled, tc.wantLoginCall)
			}

			records := handler.snapshot()
			sawError, sawErrorNamingHandle := false, false
			for _, record := range records {
				text := record.Message
				record.Attrs(func(attr slog.Attr) bool {
					text += " " + attr.Value.String()
					return true
				})
				if strings.Contains(text, syncTestPassword) {
					t.Fatalf("a log record contains the server password (message %q)", record.Message)
				}
				if record.Level == slog.LevelError {
					sawError = true
					if strings.Contains(text, serverHandle) {
						sawErrorNamingHandle = true
					}
				}
			}
			if sawError != tc.wantErrorLog {
				t.Fatalf("ERROR-level record logged = %v, want %v (%d records)", sawError, tc.wantErrorLog, len(records))
			}
			if tc.wantErrorNamesHandle && !sawErrorNamingHandle {
				t.Fatalf("no ERROR record names the server handle %q", serverHandle)
			}

			if tc.wantPuts != nil {
				var got []hostingPut
				for i, rkey := range tc.client.putKeys {
					if tc.client.putErrs[rkey] != nil {
						continue
					}
					raw, err := json.Marshal(tc.client.putRecords[i])
					if err != nil {
						t.Fatalf("marshal put record: %v", err)
					}
					var decoded map[string]any
					if err := json.Unmarshal(raw, &decoded); err != nil {
						t.Fatalf("decode put record: %v", err)
					}
					community, _ := decoded["community"].(string)
					got = append(got, hostingPut{rkey: rkey, community: community})
				}
				sort.Slice(got, func(i, j int) bool { return got[i].rkey < got[j].rkey })
				if len(got) != len(tc.wantPuts) {
					t.Fatalf("hosting records written = %+v, want %+v", got, tc.wantPuts)
				}
				for i := range got {
					if got[i] != tc.wantPuts[i] {
						t.Fatalf("hosting records written = %+v, want %+v", got, tc.wantPuts)
					}
				}
			}
		})
	}
}

// The startup launch runs the sweep off the boot path: it returns while the
// sweep is still running, gives the sweep a context with its own deadline, and
// closes the returned channel once the sweep returns.
func TestStartCommunityHostingRecordSync(t *testing.T) {
	const bound = 5 * time.Second

	started := make(chan context.Context, 1)
	release := make(chan struct{})
	sync := func(ctx context.Context) {
		started <- ctx
		<-release
	}

	returned := make(chan (<-chan struct{}), 1)
	go func() { returned <- startCommunityHostingRecordSync(t.Context(), sync) }()

	var done <-chan struct{}
	select {
	case done = <-returned:
	case <-time.After(bound):
		close(release)
		t.Fatal("startCommunityHostingRecordSync did not return while the sync was still running")
	}

	var syncCtx context.Context
	select {
	case syncCtx = <-started:
	case <-time.After(bound):
		close(release)
		t.Fatal("startCommunityHostingRecordSync never started the sync")
	}

	if _, hasDeadline := syncCtx.Deadline(); !hasDeadline {
		close(release)
		t.Fatal("the sync context has no deadline; the sweep needs its own timeout budget")
	}

	select {
	case <-done:
		close(release)
		t.Fatal("the returned channel closed before the sync returned")
	default:
	}

	close(release)
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatal("the returned channel did not close after the sync returned")
	}
}

// The startup job is registered with the background wait group, so shutdown's
// drain waits for a running sweep before the database closes, and it runs on
// the background context, so stopping background work ends the sweep.
func TestStartCommunityHostingRecordJob(t *testing.T) {
	const bound = 5 * time.Second

	backgroundCtx, stopBackground := context.WithCancel(t.Context())
	defer stopBackground()
	var wg sync.WaitGroup

	started := make(chan struct{})
	release := make(chan struct{})
	startCommunityHostingRecordJob(backgroundCtx, &wg, func(ctx context.Context) {
		close(started)
		select {
		case <-ctx.Done():
		case <-release:
		}
	})

	select {
	case <-started:
	case <-time.After(bound):
		t.Fatal("the hosting record job never started the sweep")
	}

	drained := make(chan struct{})
	go func() { wg.Wait(); close(drained) }()
	select {
	case <-drained:
		close(release)
		t.Fatal("the background wait group drained while the sweep was still running")
	case <-time.After(50 * time.Millisecond):
	}

	stopBackground()
	select {
	case <-drained:
	case <-time.After(bound):
		close(release)
		t.Fatal("stopping background work did not end the sweep and drain the wait group")
	}
}
