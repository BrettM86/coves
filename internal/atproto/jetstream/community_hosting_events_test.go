//go:build integration

package jetstream

import (
	"context"
	"testing"
	"time"
)

// Indexing social.coves.community.hosting records from a host's repo into
// community_hosting_records: host = event repo DID, community = rkey, only
// when the record's community equals its rkey and the rkey is a did:plc.
// Deletes remove the row; the rev gate keeps a stale create from bringing a
// deleted row back. The communities named here have no profile on their PDS
// (RecordNotFound), so the arrival trigger indexes nothing.
func TestCommunityHostingRecordEvents(t *testing.T) {
	f := newHostingGateFixture(t)
	consumer := f.consumer(WithCommunityRevGate(NewRevGate(f.db)))

	// rkey and community use "X" for the row's freshly registered did:plc.
	type step struct {
		operation string
		rev       string
		rkey      string
		community string
		wantRows  int // rows in community_hosting_records naming X, the rkey or the record's community
	}
	tests := []struct {
		name     string
		steps    []step
		checkRow bool // the remaining (coves.social, X) row carries its record URI
	}{
		{
			name: "create indexes, a duplicate is idempotent, a delete removes",
			steps: []step{
				{operation: "create", rev: "3lhostidx0001", rkey: "X", community: "X", wantRows: 1},
				{operation: "create", rev: "3lhostidx0001", rkey: "X", community: "X", wantRows: 1},
				{operation: "delete", rev: "3lhostidx0002", rkey: "X", wantRows: 0},
			},
		},
		{
			name: "a stale create after the delete is rejected",
			steps: []step{
				{operation: "create", rev: "3lhostidx0001", rkey: "X", community: "X", wantRows: 1},
				{operation: "delete", rev: "3lhostidx0002", rkey: "X", wantRows: 0},
				{operation: "create", rev: "3lhostidx0001", rkey: "X", community: "X", wantRows: 0},
			},
		},
		{
			name: "a record whose community differs from its rkey is ignored",
			steps: []step{
				{operation: "create", rev: "3lhostidx0001", rkey: "X", community: gateMismatchedID, wantRows: 0},
			},
		},
		{
			name: "an update naming another community removes the row",
			steps: []step{
				{operation: "create", rev: "3lhostidx0001", rkey: "X", community: "X", wantRows: 1},
				{operation: "update", rev: "3lhostidx0002", rkey: "X", community: gateMismatchedID, wantRows: 0},
			},
		},
		{
			name: "a did:web rkey is ignored",
			steps: []step{
				{operation: "create", rev: "3lhostidx0001", rkey: "did:web:alice.example", community: "did:web:alice.example", wantRows: 0},
			},
		},
		{
			name: "a created row carries the record URI",
			steps: []step{
				{operation: "create", rev: "3lhostidx0001", rkey: "X", community: "X", wantRows: 1},
			},
			checkRow: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			did, _ := f.newCommunity(t, "c-h", "coves.social", f.community.srv.URL)
			sub := func(s string) string {
				if s == "X" {
					return did
				}
				return s
			}

			for i, s := range tc.steps {
				commit := &CommitEvent{
					Rev:        s.rev,
					Operation:  s.operation,
					Collection: "social.coves.community.hosting",
					RKey:       sub(s.rkey),
				}
				if s.operation != "delete" {
					commit.CID = gateRecordCID
					commit.Record = gateHostingValue(sub(s.community))
				}
				err := consumer.HandleEvent(ctx, &JetstreamEvent{
					Did:    "did:web:coves.social",
					TimeUS: time.Now().UnixMicro(),
					Kind:   "commit",
					Commit: commit,
				})
				if err != nil {
					t.Fatalf("step %d (%s at %s): HandleEvent: expected nil, got %v", i, s.operation, s.rev, err)
				}

				var n int
				if err := f.db.QueryRowContext(ctx,
					`SELECT count(*) FROM community_hosting_records WHERE community_did IN ($1, $2, $3)`,
					did, sub(s.rkey), sub(s.community)).Scan(&n); err != nil {
					t.Fatalf("step %d: query community_hosting_records: %v", i, err)
				}
				if n != s.wantRows {
					t.Errorf("step %d (%s at %s): expected %d hosting rows, got %d", i, s.operation, s.rev, s.wantRows, n)
				}
			}

			if !tc.checkRow {
				return
			}
			var host, uri string
			if err := f.db.QueryRowContext(ctx,
				`SELECT host_did, record_uri FROM community_hosting_records WHERE community_did = $1`,
				did).Scan(&host, &uri); err != nil {
				t.Fatalf("query the created hosting row: %v", err)
			}
			if host != "did:web:coves.social" {
				t.Errorf("expected host_did %q, got %q", "did:web:coves.social", host)
			}
			if want := "at://did:web:coves.social/social.coves.community.hosting/" + did; uri != want {
				t.Errorf("expected record_uri %q, got %q", want, uri)
			}
			if f.communityIndexed(t, did) {
				t.Errorf("expected no community (its PDS has no profile) but %s was indexed", did)
			}
		})
	}
}

// A delete from one host removes only that host's row: another host's row for
// the same community stays.
func TestCommunityHostingRecordDeleteKeepsOtherHosts(t *testing.T) {
	f := newHostingGateFixture(t)
	consumer := f.consumer(WithCommunityRevGate(NewRevGate(f.db)))
	did, _ := f.newCommunity(t, "c-d", "coves.social", f.community.srv.URL)
	f.seedHostingRow(t, gateCovesHost, did)
	f.seedHostingRow(t, gateOtherHost, did)

	err := consumer.HandleEvent(context.Background(), &JetstreamEvent{
		Did:    gateCovesHost,
		TimeUS: time.Now().UnixMicro(),
		Kind:   "commit",
		Commit: &CommitEvent{
			Rev:        "3lhostdel0001",
			Operation:  "delete",
			Collection: "social.coves.community.hosting",
			RKey:       did,
		},
	})
	if err != nil {
		t.Fatalf("HandleEvent: expected nil, got %v", err)
	}
	f.assertHostingRows(t, did, []string{gateOtherHost}, []string{gateCovesHost})
}
