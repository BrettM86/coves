package communities_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/communities"
)

// hostingGet is one scripted GetRecord answer, keyed by rkey.
type hostingGet struct {
	resp *pds.RecordResponse
	err  error
}

// hostingWrite is one hosting record the fake accepted.
type hostingWrite struct {
	collection string
	rkey       string
	recordType string
	community  string
	createdAt  string
}

// fakeHostingRecordClient serves scripted GetRecord answers (an unscripted
// rkey is missing: pds.ErrNotFound) and keeps every PutRecord it accepted.
// A PutRecord for an rkey in putErrs fails and is not kept.
type fakeHostingRecordClient struct {
	gets    map[string]hostingGet
	putErrs map[string]error
	writes  []hostingWrite
}

func (c *fakeHostingRecordClient) GetRecord(_ context.Context, collection, rkey string) (*pds.RecordResponse, error) {
	result, ok := c.gets[rkey]
	if !ok {
		return nil, fmt.Errorf("getRecord %s/%s: %w", collection, rkey, pds.ErrNotFound)
	}
	return result.resp, result.err
}

func (c *fakeHostingRecordClient) PutRecord(_ context.Context, collection, rkey string, record any, _ string) (string, string, error) {
	if err := c.putErrs[rkey]; err != nil {
		return "", "", err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return "", "", fmt.Errorf("fakeHostingRecordClient: marshal record: %w", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return "", "", fmt.Errorf("fakeHostingRecordClient: decode record: %w", err)
	}
	recordType, _ := decoded["$type"].(string)
	community, _ := decoded["community"].(string)
	createdAt, _ := decoded["createdAt"].(string)
	c.writes = append(c.writes, hostingWrite{
		collection: collection,
		rkey:       rkey,
		recordType: recordType,
		community:  community,
		createdAt:  createdAt,
	})
	return "at://did:web:coves.example/" + collection + "/" + rkey, "bafyreihostingcid", nil
}

func storedHostingRecord(rkey, community, createdAt string) *pds.RecordResponse {
	return &pds.RecordResponse{
		URI: "at://did:web:coves.example/social.coves.community.hosting/" + rkey,
		CID: "bafyreistoredhosting",
		Value: map[string]any{
			"$type":     "social.coves.community.hosting",
			"community": community,
			"createdAt": createdAt,
		},
	}
}

// EnsureHostingRecords creates a missing hosting record, rewrites one whose
// community differs from its key (keeping the stored createdAt), leaves a
// correct one alone, skips non-plc DIDs, and keeps going past a per-DID
// failure while still reporting it.
func TestEnsureHostingRecords(t *testing.T) {
	const (
		didA     = "did:plc:hostingcorrecta"
		didB     = "did:plc:hostingmissingb"
		didC     = "did:plc:hostingmismatchc"
		didOther = "did:plc:someothercommunity"
		didWeb   = "did:web:example.com"
	)
	now := time.Date(2026, 12, 10, 8, 9, 10, 0, time.UTC)
	const nowLiteral = "2026-12-10T08:09:10Z"

	missingB := hostingWrite{
		collection: "social.coves.community.hosting",
		rkey:       didB,
		recordType: "social.coves.community.hosting",
		community:  didB,
		createdAt:  nowLiteral,
	}

	for _, tc := range []struct {
		name       string
		dids       []string
		gets       map[string]hostingGet
		putErrs    map[string]error
		wantWrites []hostingWrite
		// wantErr: "nil", "non-nil", or "" (not asserted).
		wantErr string
	}{
		{
			name: "a record whose community equals its key is left alone",
			dids: []string{didA},
			gets: map[string]hostingGet{
				didA: {resp: storedHostingRecord(didA, didA, "2025-01-02T03:04:05Z")},
			},
			wantWrites: nil,
			wantErr:    "nil",
		},
		{
			name:       "a missing record is created with community = key and createdAt = now",
			dids:       []string{didB},
			wantWrites: []hostingWrite{missingB},
			wantErr:    "nil",
		},
		{
			name: "a record whose community differs from its key is rewritten keeping its stored createdAt",
			dids: []string{didC},
			gets: map[string]hostingGet{
				didC: {resp: storedHostingRecord(didC, didOther, "2025-03-04T05:06:07.123Z")},
			},
			wantWrites: []hostingWrite{{
				collection: "social.coves.community.hosting",
				rkey:       didC,
				recordType: "social.coves.community.hosting",
				community:  didC,
				createdAt:  "2025-03-04T05:06:07.123Z",
			}},
			wantErr: "nil",
		},
		{
			name: "a get failure for one DID still writes the others and returns an error",
			dids: []string{didA, didB},
			gets: map[string]hostingGet{
				didA: {err: errors.New("getRecord: 502 bad gateway")},
			},
			wantWrites: []hostingWrite{missingB},
			wantErr:    "non-nil",
		},
		{
			name:       "a put failure for one DID still writes the others and returns an error",
			dids:       []string{didC, didB},
			putErrs:    map[string]error{didC: errors.New("putRecord: 500 internal")},
			wantWrites: []hostingWrite{missingB},
			wantErr:    "non-nil",
		},
		{
			name:       "a non-plc DID is skipped and the others are still written",
			dids:       []string{didWeb, didB},
			wantWrites: []hostingWrite{missingB},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeHostingRecordClient{gets: tc.gets, putErrs: tc.putErrs}

			err := communities.EnsureHostingRecords(context.Background(), client, tc.dids, neverUnhosted, now)

			switch tc.wantErr {
			case "nil":
				if err != nil {
					t.Errorf("EnsureHostingRecords error = %v, want nil", err)
				}
			case "non-nil":
				if err == nil {
					t.Errorf("EnsureHostingRecords error = nil, want non-nil")
				}
			}

			got := append([]hostingWrite(nil), client.writes...)
			sort.Slice(got, func(i, j int) bool { return got[i].rkey < got[j].rkey })
			if len(got) != len(tc.wantWrites) {
				t.Fatalf("hosting records written = %+v, want %+v", got, tc.wantWrites)
			}
			for i := range got {
				if got[i] != tc.wantWrites[i] {
					t.Fatalf("hosting record written = %+v, want %+v", got[i], tc.wantWrites[i])
				}
			}
		})
	}
}

// cancellingHostingRecordClient cancels the sweep's context during its
// cancelAfter-th GetRecord and counts every GetRecord it receives. Like a real
// PDS client, a read whose context has ended fails with the context error.
type cancellingHostingRecordClient struct {
	fakeHostingRecordClient
	cancel      context.CancelFunc
	cancelAfter int
	gets        int
}

func (c *cancellingHostingRecordClient) GetRecord(ctx context.Context, collection, rkey string) (*pds.RecordResponse, error) {
	c.gets++
	if c.gets == c.cancelAfter {
		c.cancel()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("getRecord %s/%s: %w", collection, rkey, err)
	}
	return c.fakeHostingRecordClient.GetRecord(ctx, collection, rkey)
}

// Once the sweep's context ends, the remaining communities are not read: the
// sweep stops with one error that names how many communities it completed and
// wraps the context error, rather than one error for the interrupted read plus
// another for stopping. This holds when the final community is interrupted.
func TestEnsureHostingRecords_StopsWhenTheContextEnds(t *testing.T) {
	dids := []string{"did:plc:hostingstopa", "did:plc:hostingstopb", "did:plc:hostingstopc", "did:plc:hostingstopd"}
	now := time.Date(2026, 12, 10, 8, 9, 10, 0, time.UTC)

	for _, tc := range []struct {
		name        string
		cancelAfter int // 0: cancelled before the sweep starts
		wantGets    int
		wantMessage string
	}{
		{name: "cancelled before the sweep", cancelAfter: 0, wantGets: 0, wantMessage: "hosting record sweep stopped after 0 of 4"},
		{name: "cancelled during the second read", cancelAfter: 2, wantGets: 2, wantMessage: "hosting record sweep stopped after 1 of 4"},
		{name: "cancelled during the final read", cancelAfter: 4, wantGets: 4, wantMessage: "hosting record sweep stopped after 3 of 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := &cancellingHostingRecordClient{cancel: cancel, cancelAfter: tc.cancelAfter}
			if tc.cancelAfter == 0 {
				cancel()
			}

			err := communities.EnsureHostingRecords(ctx, client, dids, neverUnhosted, now)

			if client.gets != tc.wantGets {
				t.Errorf("GetRecord calls = %d, want %d", client.gets, tc.wantGets)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error %v does not wrap context.Canceled", err)
			}
			if !strings.Contains(err.Error(), tc.wantMessage) {
				t.Errorf("error %q does not contain %q", err, tc.wantMessage)
			}
			if n := strings.Count(err.Error(), context.Canceled.Error()); n != 1 {
				t.Errorf("error carries %d context errors, want 1: %q", n, err)
			}
		})
	}
}

// neverUnhosted is the per-DID unhosted check for sweeps where no community is
// unhosted.
func neverUnhosted(context.Context, string) (bool, error) { return false, nil }

// A failed unhosted check before a create fails that DID without writing its
// record; the other DIDs are still written.
func TestEnsureHostingRecords_UnhostedCheckFailure(t *testing.T) {
	const (
		didA = "did:plc:unhostedcheckfails"
		didB = "did:plc:unhostedcheckpasses"
	)
	client := &fakeHostingRecordClient{}
	isUnhosted := func(_ context.Context, communityDID string) (bool, error) {
		if communityDID == didA {
			return false, errors.New("connection refused")
		}
		return false, nil
	}

	err := communities.EnsureHostingRecords(context.Background(), client, []string{didA, didB}, isUnhosted, time.Now())

	if err == nil || !strings.Contains(err.Error(), didA) {
		t.Fatalf("EnsureHostingRecords error = %v, want one naming %s", err, didA)
	}
	if len(client.writes) != 1 || client.writes[0].rkey != didB {
		t.Fatalf("records written = %+v, want only %s", client.writes, didB)
	}
}
