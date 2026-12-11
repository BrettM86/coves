//go:build integration

package jetstream

import (
	"context"
	"testing"
	"time"
)

// The two reads the creation gate makes outside the firehose — the hosting
// record from the host's PDS and the profile from the community's PDS — must
// not let a stale copy undo a newer delete of the same record that another
// feed processes while the read is in flight. Each test serves the read, and
// before the response is written, deletes the record from the PDS and hands
// the delete event to the consumer from another goroutine. The test then waits
// until that delete has either finished or is blocked on the record's rev-gate
// row, and lets the stale response through.
//
// While the read is in flight the handler holds its event's gate transaction
// and the read's lock transaction, the delete holds its own, the handler then
// writes through repositories, and the test polls pg_stat_activity: more than
// testkit's three-connection clone pool, so these tests widen it.
const raceTestMaxOpenConns = 8

// deleteDuringRead runs handle in a goroutine and returns once it has finished
// or is waiting on a rev-gate row lock. The returned channel carries its error.
func (f *hostingGateFixture) deleteDuringRead(t *testing.T, handle func() error) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- handle() }()

	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var waiting int
		if err := f.db.QueryRowContext(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND query LIKE '%INSERT INTO jetstream_record_revs%'`).Scan(&waiting); err != nil {
			t.Errorf("query pg_stat_activity: %v", err)
			return done
		}
		if waiting > 0 {
			return done
		}
		select {
		case err := <-done:
			replay := make(chan error, 1)
			replay <- err
			return replay
		case <-deadline:
			t.Errorf("the delete neither finished nor waited on the rev gate within 10s")
			return done
		case <-tick.C:
		}
	}
}

func waitDelete(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("delete HandleEvent: expected nil, got %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("delete HandleEvent did not finish")
	}
}

// A hosting delete processed while the gate's read of that hosting record is
// in flight leaves no hosting row behind.
func TestCommunityHostingGate_ReadThroughRespectsHostingDelete(t *testing.T) {
	f := newHostingGateFixture(t)
	f.db.SetMaxOpenConns(raceTestMaxOpenConns)
	consumer := f.consumer(WithCommunityRevGate(NewRevGate(f.db)))
	ctx := context.Background()

	did, _ := f.newCommunity(t, "c-r", "coves.social", f.community.srv.URL)
	f.coves.put(gateCovesHost, "social.coves.community.hosting", did, gateHostingValue(did))

	var deleteDone <-chan error
	f.coves.setBeforeServe(func(string) {
		f.coves.setBeforeServe(nil)
		f.coves.remove(gateCovesHost, "social.coves.community.hosting", did)
		deleteDone = f.deleteDuringRead(t, func() error {
			return consumer.HandleEvent(ctx, &JetstreamEvent{
				Did:    gateCovesHost,
				TimeUS: time.Now().UnixMicro(),
				Kind:   "commit",
				Commit: &CommitEvent{
					Rev:        "3lgateracehost2",
					Operation:  "delete",
					Collection: "social.coves.community.hosting",
					RKey:       did,
				},
			})
		})
	})

	if err := consumer.HandleEvent(ctx,
		gateProfileEvent(did, "create", "3lgateraceprof1", gateCovesHost, "Firehose copy")); err != nil {
		t.Fatalf("profile HandleEvent: expected nil, got %v", err)
	}
	if deleteDone == nil {
		t.Fatalf("the host PDS was never read")
	}
	waitDelete(t, deleteDone)

	f.assertHostingRows(t, did, nil, []string{gateCovesHost})
}

// A profile delete processed while the arrival trigger's read of that profile
// is in flight leaves the community unindexed.
func TestCommunityHostingArrival_RespectsProfileDelete(t *testing.T) {
	f := newHostingGateFixture(t)
	f.db.SetMaxOpenConns(raceTestMaxOpenConns)
	consumer := f.consumer(WithCommunityRevGate(NewRevGate(f.db)))
	ctx := context.Background()

	did, _ := f.newCommunity(t, "c-p", "coves.social", f.community.srv.URL)
	f.community.put(did, "social.coves.community.profile", "self", gateProfileValue(gateCovesHost, "PDS copy"))

	// The profile arrives first and is refused: no hosting record yet.
	if err := consumer.HandleEvent(ctx,
		gateProfileEvent(did, "create", "3lgateraceprof1", gateCovesHost, "Firehose copy")); err != nil {
		t.Fatalf("profile HandleEvent: expected nil, got %v", err)
	}
	if f.communityIndexed(t, did) {
		t.Fatalf("expected no community before its hosting record arrived (%s)", did)
	}

	var deleteDone <-chan error
	f.community.setBeforeServe(func(string) {
		f.community.setBeforeServe(nil)
		f.community.remove(did, "social.coves.community.profile", "self")
		deleteDone = f.deleteDuringRead(t, func() error {
			return consumer.HandleEvent(ctx,
				gateProfileEvent(did, "delete", "3lgateraceprof2", gateCovesHost, "Firehose copy"))
		})
	})

	if err := consumer.HandleEvent(ctx, &JetstreamEvent{
		Did:    gateCovesHost,
		TimeUS: time.Now().UnixMicro(),
		Kind:   "commit",
		Commit: &CommitEvent{
			Rev:        "3lgateracehost1",
			Operation:  "create",
			Collection: "social.coves.community.hosting",
			RKey:       did,
			CID:        gateRecordCID,
			Record:     gateHostingValue(did),
		},
	}); err != nil {
		t.Fatalf("hosting HandleEvent: expected nil, got %v", err)
	}
	if deleteDone == nil {
		t.Fatalf("the community PDS was never read")
	}
	waitDelete(t, deleteDone)

	if f.communityIndexed(t, did) {
		t.Errorf("expected no community after its profile was deleted, but it was indexed from the stale read (%s)", did)
	}
}
