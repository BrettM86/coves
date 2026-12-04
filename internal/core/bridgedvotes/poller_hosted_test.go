package bridgedvotes_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"Coves/internal/core/bridgedvotes"

	"github.com/stretchr/testify/require"
)

const (
	hostedSweepUpdatedAt = "2026-08-31T02:04:01.080Z"
	hostedSweepPostURI   = "at://did:plc:hostedsweep/social.coves.community.postv2/hosted-post"
	hostedSweepComment   = "at://did:plc:hostedsweepuser/social.coves.community.comment/hosted-comment"
	bridgedSweepPostURI  = "at://did:plc:bridgedsweep/social.coves.community.postv2/bridged-post"
)

func hostedSweepAsOf(t *testing.T) time.Time {
	t.Helper()
	asOf, err := time.Parse(time.RFC3339Nano, hostedSweepUpdatedAt)
	require.NoError(t, err)
	return asOf
}

func TestSweepHostedShareFetchesAppliesAndMarksHostedSubjects(t *testing.T) {
	t.Parallel()

	hostedBridge := &sweepBridge{aggregates: map[string]sweepServedAggregate{
		hostedSweepPostURI: {URI: hostedSweepPostURI, Upvotes: 4, Downvotes: 1, UpdatedAt: hostedSweepUpdatedAt},
		hostedSweepComment: {URI: hostedSweepComment, Upvotes: 2, Downvotes: 0, UpdatedAt: hostedSweepUpdatedAt},
	}}
	hostedServer := httptest.NewServer(hostedBridge)
	t.Cleanup(hostedServer.Close)
	// A stored community URL with candidates of its own must never become a
	// dial target just because a hosted bridge is configured.
	decoyBridge := &sweepBridge{}
	decoyServer := httptest.NewServer(decoyBridge)
	t.Cleanup(decoyServer.Close)
	decoyStored := decoyServer.URL + "/"
	store := &sweepStore{
		distinctURLs:     []string{decoyStored},
		candidates:       []bridgedvotes.Candidate{{URI: bridgedSweepPostURI, StoredPDSURL: decoyStored}},
		hostedCandidates: []string{hostedSweepPostURI, hostedSweepComment},
	}
	poller := newSweepPoller(t, store, hostedServer.Client(), nil, bridgedvotes.Options{
		SweepCap:                      10,
		HostedCommunityVoteBridgeHost: hostedServer.URL,
	})

	sweepOK(t, poller)
	require.ElementsMatch(t, []string{hostedSweepPostURI, hostedSweepComment}, flattenBatches(hostedBridge.batchesSnapshot()))
	require.Empty(t, decoyBridge.batchesSnapshot(), "a stored community URL is never a dial target")
	asOf := hostedSweepAsOf(t)
	require.ElementsMatch(t, []bridgedvotes.Aggregate{
		{URI: hostedSweepPostURI, Upvotes: 4, Downvotes: 1, AsOf: asOf},
		{URI: hostedSweepComment, Upvotes: 2, Downvotes: 0, AsOf: asOf},
	}, store.appliedSnapshot())
	require.ElementsMatch(t, []string{hostedSweepPostURI, hostedSweepComment}, flattenMarkedURIs(store.markedSnapshot()))
}

func TestSweepHostedShareBudget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		withBridgedHost bool
		cap             int
		wantLimit       int
	}{
		{name: "hosted only keeps the whole cap", withBridgedHost: false, cap: 400, wantLimit: 400},
		{name: "one bridged host and the hosted share split evenly", withBridgedHost: true, cap: 400, wantLimit: 200},
		{name: "split floors at one batch", withBridgedHost: true, cap: 150, wantLimit: 100},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			hostedServer := httptest.NewServer(&sweepBridge{})
			t.Cleanup(hostedServer.Close)
			store := &sweepStore{}
			var trusted []string
			if test.withBridgedHost {
				bridgedServer := httptest.NewServer(&sweepBridge{})
				t.Cleanup(bridgedServer.Close)
				trusted = []string{bridgedServer.URL}
				store.distinctURLs = []string{bridgedServer.URL + "/"}
			}
			poller := newSweepPoller(t, store, hostedServer.Client(), trusted, bridgedvotes.Options{
				Lookback:                      72 * time.Hour,
				SweepCap:                      test.cap,
				HostedCommunityVoteBridgeHost: hostedServer.URL,
			})

			sweepOK(t, poller)
			hostedCalls := store.hostedSelectCallsSnapshot()
			require.Len(t, hostedCalls, 1)
			require.Equal(t, test.wantLimit, hostedCalls[0].limit)
			require.Equal(t, 72*time.Hour, hostedCalls[0].lookback)
			bridgedCalls := store.selectCallsSnapshot()
			if test.withBridgedHost {
				require.Len(t, bridgedCalls, 1)
				require.Equal(t, test.wantLimit, bridgedCalls[0].limit)
			} else {
				require.Empty(t, bridgedCalls)
			}
		})
	}
}

func TestSweepBridgedFailureOnSameHostDoesNotStopHostedShare(t *testing.T) {
	t.Parallel()

	bridge := &sweepBridge{
		statusByURI: map[string]int{bridgedSweepPostURI: http.StatusInternalServerError},
		aggregates: map[string]sweepServedAggregate{
			hostedSweepPostURI: {URI: hostedSweepPostURI, Upvotes: 3, Downvotes: 0, UpdatedAt: hostedSweepUpdatedAt},
		},
	}
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	stored := server.URL + "/"
	store := &sweepStore{
		distinctURLs:     []string{stored},
		candidates:       []bridgedvotes.Candidate{{URI: bridgedSweepPostURI, StoredPDSURL: stored}},
		hostedCandidates: []string{hostedSweepPostURI},
	}
	poller := newSweepPoller(t, store, server.Client(), []string{server.URL}, bridgedvotes.Options{
		SweepCap:                      10,
		HostedCommunityVoteBridgeHost: server.URL,
	})

	_, err := poller.Sweep(context.Background())
	require.Error(t, err, "the failed bridged batch must surface")
	require.Equal(t, []bridgedvotes.Aggregate{
		{URI: hostedSweepPostURI, Upvotes: 3, Downvotes: 0, AsOf: hostedSweepAsOf(t)},
	}, store.appliedSnapshot())
	marked := flattenMarkedURIs(store.markedSnapshot())
	require.Contains(t, marked, hostedSweepPostURI)
	require.NotContains(t, marked, bridgedSweepPostURI, "a transient failure stays at its watermark for retry")
}

func TestSweepSelectionFailureInOneShareDoesNotStopTheOther(t *testing.T) {
	t.Parallel()

	selectionFailure := errors.New("selection failed")
	tests := []struct {
		name        string
		failHosted  bool
		failListing bool
		failBridged bool
		wantMarked  []string
	}{
		{name: "hosted selection fails", failHosted: true, wantMarked: []string{bridgedSweepPostURI}},
		{name: "community PDS URL listing fails", failListing: true, wantMarked: []string{hostedSweepPostURI}},
		{name: "bridged selection fails", failBridged: true, wantMarked: []string{hostedSweepPostURI}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			bridgedBridge := &sweepBridge{aggregates: map[string]sweepServedAggregate{
				bridgedSweepPostURI: {URI: bridgedSweepPostURI, Upvotes: 1, Downvotes: 0, UpdatedAt: hostedSweepUpdatedAt},
			}}
			bridgedServer := httptest.NewServer(bridgedBridge)
			t.Cleanup(bridgedServer.Close)
			hostedBridge := &sweepBridge{aggregates: map[string]sweepServedAggregate{
				hostedSweepPostURI: {URI: hostedSweepPostURI, Upvotes: 2, Downvotes: 0, UpdatedAt: hostedSweepUpdatedAt},
			}}
			hostedServer := httptest.NewServer(hostedBridge)
			t.Cleanup(hostedServer.Close)
			stored := bridgedServer.URL + "/"
			store := &sweepStore{
				distinctURLs:     []string{stored},
				candidates:       []bridgedvotes.Candidate{{URI: bridgedSweepPostURI, StoredPDSURL: stored}},
				hostedCandidates: []string{hostedSweepPostURI},
			}
			if test.failHosted {
				store.hostedSelectErr = selectionFailure
			}
			if test.failListing {
				store.distinctErr = selectionFailure
			}
			if test.failBridged {
				store.selectErrByStoredHost = map[string]error{stored: selectionFailure}
			}
			poller := newSweepPoller(t, store, bridgedServer.Client(), []string{bridgedServer.URL}, bridgedvotes.Options{
				SweepCap:                      10,
				HostedCommunityVoteBridgeHost: hostedServer.URL,
			})

			_, err := poller.Sweep(context.Background())
			require.ElementsMatch(t, test.wantMarked, flattenMarkedURIs(store.markedSnapshot()))
			require.ElementsMatch(t, test.wantMarked,
				append(flattenBatches(bridgedBridge.batchesSnapshot()), flattenBatches(hostedBridge.batchesSnapshot())...))
			require.Error(t, err, "the failed selection must surface")
		})
	}
}

func TestSweepHostedFetchFailureDoesNotStopBridgedShare(t *testing.T) {
	t.Parallel()

	bridgedBridge := &sweepBridge{aggregates: map[string]sweepServedAggregate{
		bridgedSweepPostURI: {URI: bridgedSweepPostURI, Upvotes: 5, Downvotes: 2, UpdatedAt: hostedSweepUpdatedAt},
	}}
	bridgedServer := httptest.NewServer(bridgedBridge)
	t.Cleanup(bridgedServer.Close)
	hostedBridge := &sweepBridge{status: http.StatusServiceUnavailable}
	hostedServer := httptest.NewServer(hostedBridge)
	t.Cleanup(hostedServer.Close)
	stored := bridgedServer.URL + "/"
	store := &sweepStore{
		distinctURLs:     []string{stored},
		candidates:       []bridgedvotes.Candidate{{URI: bridgedSweepPostURI, StoredPDSURL: stored}},
		hostedCandidates: []string{hostedSweepPostURI},
	}
	poller := newSweepPoller(t, store, bridgedServer.Client(), []string{bridgedServer.URL}, bridgedvotes.Options{
		SweepCap:                      10,
		HostedCommunityVoteBridgeHost: hostedServer.URL,
	})

	report, err := poller.Sweep(context.Background())
	require.Equal(t, [][]string{{hostedSweepPostURI}}, hostedBridge.batchesSnapshot(), "the hosted share must be attempted")
	require.Equal(t, 1, report.FailedHosts, "the failed hosted share must count as one failed host")
	require.Equal(t, []bridgedvotes.Aggregate{
		{URI: bridgedSweepPostURI, Upvotes: 5, Downvotes: 2, AsOf: hostedSweepAsOf(t)},
	}, store.appliedSnapshot())
	marked := flattenMarkedURIs(store.markedSnapshot())
	require.Contains(t, marked, bridgedSweepPostURI)
	require.NotContains(t, marked, hostedSweepPostURI, "a transient failure stays at its watermark for retry")
	require.Error(t, err, "the failed hosted batch must surface")
}

func TestSweepStoreFaultInTrustedShareStopsHostedShare(t *testing.T) {
	t.Parallel()

	bridgedBridge := &sweepBridge{aggregates: map[string]sweepServedAggregate{
		bridgedSweepPostURI: {URI: bridgedSweepPostURI, Upvotes: 5, Downvotes: 2, UpdatedAt: hostedSweepUpdatedAt},
	}}
	bridgedServer := httptest.NewServer(bridgedBridge)
	t.Cleanup(bridgedServer.Close)
	hostedBridge := &sweepBridge{aggregates: map[string]sweepServedAggregate{
		hostedSweepPostURI: {URI: hostedSweepPostURI, Upvotes: 3, Downvotes: 1, UpdatedAt: hostedSweepUpdatedAt},
	}}
	hostedServer := httptest.NewServer(hostedBridge)
	t.Cleanup(hostedServer.Close)
	stored := bridgedServer.URL + "/"
	storeFault := errors.New("store unavailable")
	store := &sweepStore{
		distinctURLs:     []string{stored},
		candidates:       []bridgedvotes.Candidate{{URI: bridgedSweepPostURI, StoredPDSURL: stored}},
		hostedCandidates: []string{hostedSweepPostURI},
		applyErr:         storeFault,
	}
	poller := newSweepPoller(t, store, bridgedServer.Client(), []string{bridgedServer.URL}, bridgedvotes.Options{
		SweepCap:                      10,
		HostedCommunityVoteBridgeHost: hostedServer.URL,
	})

	_, err := poller.Sweep(context.Background())
	require.ErrorIs(t, err, storeFault)
	require.Equal(t, [][]string{{bridgedSweepPostURI}}, bridgedBridge.batchesSnapshot(), "the trusted share must be fetched")
	require.Empty(t, hostedBridge.batchesSnapshot(), "a store fault must stop the hosted share before it is fetched")
	require.Empty(t, store.markedSnapshot())
}

func TestNewPollerRejectsInvalidHostedCommunityVoteBridgeHost(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	tests := []struct {
		name string
		host string
	}{
		{name: "no scheme", host: "bridge.example"},
		{name: "path", host: "https://bridge.example/pds"},
		{name: "query", host: "https://bridge.example?x=1"},
		{name: "credentials", host: "https://user:secret@bridge.example"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := bridgedvotes.NewPoller(&sweepStore{}, bridgedvotes.NewClient(server.Client()), nil,
				bridgedvotes.Options{HostedCommunityVoteBridgeHost: test.host})
			require.Error(t, err)
			require.Contains(t, err.Error(), "creating bridged vote poller")
			require.Contains(t, err.Error(), "bridge.example", "the configuration error must name the offending dial target")
		})
	}
}

func TestSweepWithoutHostedSettingNeverPollsHostedSubjects(t *testing.T) {
	t.Parallel()

	bridge := &sweepBridge{}
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	stored := server.URL + "/"
	store := &sweepStore{
		distinctURLs:     []string{stored},
		candidates:       []bridgedvotes.Candidate{{URI: bridgedSweepPostURI, StoredPDSURL: stored}},
		hostedCandidates: []string{hostedSweepPostURI},
	}
	poller := newSweepPoller(t, store, server.Client(), []string{server.URL}, bridgedvotes.Options{SweepCap: 10})

	sweepOK(t, poller)
	require.Equal(t, []string{bridgedSweepPostURI}, flattenBatches(bridge.batchesSnapshot()))
	require.Empty(t, store.hostedSelectCallsSnapshot(), "an unset hosted setting must not select hosted subjects")
	require.Equal(t, []string{bridgedSweepPostURI}, flattenMarkedURIs(store.markedSnapshot()))
}

func TestSweepRoutesEachShareToItsOwnHost(t *testing.T) {
	t.Parallel()

	bridgedBridge := &sweepBridge{aggregates: map[string]sweepServedAggregate{
		bridgedSweepPostURI: {URI: bridgedSweepPostURI, Upvotes: 7, Downvotes: 0, UpdatedAt: hostedSweepUpdatedAt},
	}}
	bridgedServer := httptest.NewServer(bridgedBridge)
	t.Cleanup(bridgedServer.Close)
	hostedBridge := &sweepBridge{aggregates: map[string]sweepServedAggregate{
		hostedSweepPostURI: {URI: hostedSweepPostURI, Upvotes: 3, Downvotes: 1, UpdatedAt: hostedSweepUpdatedAt},
	}}
	hostedServer := httptest.NewServer(hostedBridge)
	t.Cleanup(hostedServer.Close)
	stored := bridgedServer.URL + "/"
	store := &sweepStore{
		distinctURLs:     []string{stored},
		candidates:       []bridgedvotes.Candidate{{URI: bridgedSweepPostURI, StoredPDSURL: stored}},
		hostedCandidates: []string{hostedSweepPostURI},
	}
	poller := newSweepPoller(t, store, bridgedServer.Client(), []string{bridgedServer.URL}, bridgedvotes.Options{
		SweepCap:                      10,
		HostedCommunityVoteBridgeHost: hostedServer.URL,
	})

	sweepOK(t, poller)
	require.Equal(t, []string{bridgedSweepPostURI}, flattenBatches(bridgedBridge.batchesSnapshot()))
	require.Equal(t, []string{hostedSweepPostURI}, flattenBatches(hostedBridge.batchesSnapshot()))
	asOf := hostedSweepAsOf(t)
	require.ElementsMatch(t, []bridgedvotes.Aggregate{
		{URI: bridgedSweepPostURI, Upvotes: 7, Downvotes: 0, AsOf: asOf},
		{URI: hostedSweepPostURI, Upvotes: 3, Downvotes: 1, AsOf: asOf},
	}, store.appliedSnapshot())
	require.ElementsMatch(t, []string{bridgedSweepPostURI, hostedSweepPostURI}, flattenMarkedURIs(store.markedSnapshot()))
}
