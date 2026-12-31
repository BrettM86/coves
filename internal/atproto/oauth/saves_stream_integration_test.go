//go:build integration

package oauth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"Coves/internal/atproto/spaces"
	"Coves/internal/core/saves"
	"Coves/internal/db/postgres/savesindex"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

const (
	streamKey     = "3l2rf77f6ww22"
	streamOther   = "3l2rf77f6ww23"
	streamSubject = "at://did:web:posts.example/social.coves.community.postv2/post"
	streamCID     = "bafyreigj3fwnwjuzr35k2kuzmb5dixxczrzjhqkr5srlqplsh6gq3bj3si"
)

type streamFixture struct {
	db          *sql.DB
	in          *savesCycleInstance
	web         *savesCaller
	owner, peer SavesGrantWork
	challenge   atomic.Int32
	provider    *savesCycleProvider
}

func newStreamFixture(t *testing.T) *streamFixture {
	t.Helper()
	return streamFixtureOn(t, testkit.DB(t))
}

func streamFixtureOn(t *testing.T, db *sql.DB) *streamFixture {
	t.Helper()
	_, err := db.Exec(`INSERT INTO saves_stream_checkpoints VALUES ($1,'archive-a',0)`, savesOrigin)
	require.NoError(t, err)
	f := newSavesFixture(t)
	s := &streamFixture{db: db, provider: installSavesCycleProvider(t, f)}
	inner := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/xrpc/com.atproto.space.getSpace" {
			switch s.challenge.Load() {
			case http.StatusForbidden:
				w.WriteHeader(http.StatusForbidden)
				return
			case http.StatusUnauthorized:
				w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"space":"` + r.URL.Query().Get("space") + `","policy":{"$type":"com.atproto.personalspace.policy"}}`))
			return
		}
		inner.ServeHTTP(w, r)
	})
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "archive-web")
	in.grant(t, web)
	enroll := func(uri string) SavesGrantWork {
		due := discoveryDue(t, in)
		require.Len(t, due, 1)
		require.NoError(t, in.Handler.RecordSavesSpace(t.Context(), due[0], uri))
		return due[0]
	}
	owner := enroll(discoverySpaceURI)
	withdrawalEnrollPeers(t, f, db, in)
	peer := enroll("at:space/" + savesModeratorDID + "/social.coves.feed.saves/self")
	s.in, s.web, s.owner, s.peer = in, web, owner, peer
	return s
}

func streamFrame(w SavesGrantWork, seq uint64, key string) saves.Frame {
	return saves.Frame{
		Cursor: seq, TimeUS: 1712102400000000, Space: "at:space/" + w.OwnerDID.String() + "/social.coves.feed.saves/self", Writer: w.OwnerDID.String(), Operation: "create", Collection: "social.coves.feed.bookmark", Key: key, CID: streamCID,
		Record: map[string]any{"$type": "social.coves.feed.bookmark", "subject": streamSubject, "createdAt": "2024-04-02T01:02:03Z"},
	}
}

func (s *streamFixture) process(t *testing.T, w SavesGrantWork, f saves.Frame, issue string) {
	t.Helper()
	c := saves.Consumer{Verify: func(_ context.Context, _ string) (SavesGrantWork, string, error) {
		return w, "com.atproto.personalspace.policy", nil
	}, Apply: s.in.Handler.ApplySavesChange, Alert: func() { t.Error("unexpected stream stop") }}
	got, err := c.Process(t.Context(), "archive-a", f)
	require.NoError(t, err)
	require.Equal(t, issue, got)
	s.progress(t, f.Cursor)
}

func (s *streamFixture) progress(t *testing.T, want uint64) {
	t.Helper()
	got, err := s.in.Handler.SavesStreamCursor(t.Context(), "archive-a")
	require.NoError(t, err)
	require.Equal(t, want, got, "durable private replay cursor")
}

func (s *streamFixture) records(t *testing.T, w SavesGrantWork, want ...string) {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), `SELECT rkey, subject_uri, saved_at = '2024-04-02 01:02:03+00', cid,
		space_uri, writer_did, collection, origin, incarnation, generation FROM saves_records WHERE owner_did=$1`, w.OwnerDID.String())
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var keys []string
	for rows.Next() {
		var key, subject, cid, space, writer, collection, origin, incarnation string
		var generation int64
		var saved bool
		require.NoError(t, rows.Scan(&key, &subject, &saved, &cid, &space, &writer, &collection, &origin, &incarnation, &generation))
		require.Equal(t, streamSubject, subject)
		require.True(t, saved)
		require.Equal(t, streamCID, cid)
		require.Equal(t, "at:space/"+w.OwnerDID.String()+"/social.coves.feed.saves/self", space)
		require.Equal(t, w.OwnerDID.String(), writer)
		require.Equal(t, "social.coves.feed.bookmark", collection)
		require.Equal(t, savesOrigin, origin)
		require.Equal(t, w.Incarnation, incarnation)
		require.Equal(t, w.Generation, generation)
		keys = append(keys, key)
	}
	require.NoError(t, rows.Err())
	require.ElementsMatch(t, want, keys)
}

func TestPrivateStreamProjection(t *testing.T) {
	s := newStreamFixture(t)
	first := streamFrame(s.owner, 3, streamKey)
	for range 2 {
		s.process(t, s.owner, first, "")
	}
	s.process(t, s.owner, streamFrame(s.owner, 5, streamKey), "")
	s.process(t, s.owner, streamFrame(s.owner, 7, streamOther), "")
	s.process(t, s.peer, streamFrame(s.peer, 11, streamKey), "")
	s.records(t, s.owner, streamKey, streamOther)
	s.records(t, s.peer, streamKey)
	deleted := streamFrame(s.owner, 14, streamKey)
	deleted.Operation, deleted.Record, deleted.CID = "delete", nil, ""
	s.process(t, s.owner, deleted, "")
	s.records(t, s.owner, streamOther)
	var cleared bool
	require.NoError(t, s.db.QueryRow(`SELECT retired AND cid IS NULL FROM saves_record_keys WHERE owner_did=$1 AND rkey=$2`, savesOwnerDID, streamKey).Scan(&cleared))
	require.True(t, cleared)
	s.process(t, s.owner, streamFrame(s.owner, 15, streamKey), "conflict")
	reused := streamFrame(s.owner, 16, streamKey)
	reused.Record["subject"] = "at://did:web:posts.example/social.coves.community.comment/other"
	reused.CID = "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"
	s.process(t, s.owner, reused, "conflict")
	s.records(t, s.owner, streamOther)
	reused.Cursor, reused.Key, reused.Operation = 18, streamOther, "update"
	s.process(t, s.owner, reused, "conflict")
	s.records(t, s.owner)
	s.process(t, s.owner, streamFrame(s.owner, 19, "3l2rf77f6ww24"), "")
	bad := streamFrame(s.owner, 21, "3l2rf77f6ww24")
	bad.Operation, bad.Record["subject"], bad.CID = "update", "private-canary", "bafyreib6tbnql2ux3whnfysbzabthaj2vvck53nimhbi5g5a7jgvgr5eqm"
	s.process(t, s.owner, bad, "invalid_subject")
	s.records(t, s.owner)
	s.process(t, s.owner, streamFrame(s.owner, 24, "3l2rf77f6ww25"), "")
	s.records(t, s.owner, "3l2rf77f6ww25")
	s.records(t, s.peer, streamKey)
}

func TestPrivateStreamLedger(t *testing.T) {
	s := newStreamFixture(t)
	bad := streamFrame(s.owner, 1, streamKey)
	bad.Record["subject"] = "invalid"
	s.process(t, s.owner, bad, "invalid_subject")
	s.records(t, s.owner)
	s.process(t, s.owner, streamFrame(s.owner, 2, streamKey), "conflict")
	s.process(t, s.owner, streamFrame(s.owner, 3, streamOther), "")
	s.process(t, s.owner, saves.Frame{Cursor: 4, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "sync"}, "")
	s.process(t, s.owner, streamFrame(s.owner, 5, streamOther), "")
	s.records(t, s.owner, streamOther)
	s.process(t, s.owner, saves.Frame{Cursor: 6, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "sync"}, "")
	replaced := streamFrame(s.owner, 7, streamOther)
	replaced.CID = "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"
	s.process(t, s.owner, replaced, "conflict")
	s.records(t, s.owner)
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT count(*) FROM saves_record_keys WHERE retired AND cid IS NULL`).Scan(&n))
	require.Equal(t, 2, n)
}

func TestPrivateStreamIssues(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	bad := streamFrame(s.owner, 1, "bad")
	s.process(t, s.owner, bad, "invalid_key")
	s.process(t, s.owner, bad, "")
	_, err := s.db.Exec(`ALTER TABLE saves_stream_checkpoints ADD CONSTRAINT crash CHECK (cursor <> 2)`)
	require.NoError(t, err)
	_, err = s.in.Handler.ApplySavesChange(ctx, "archive-a", s.owner, saves.Change{Cursor: 2, Space: discoverySpaceURI, Writer: savesOwnerDID, Issue: "invalid_key"})
	require.Error(t, err)
	s.progress(t, 1)
	var count int
	require.NoError(t, s.db.QueryRow(`SELECT total FROM saves_stream_issues WHERE owner_did=$1 AND code='invalid_key'`, savesOwnerDID).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, withdrawalConfirm(t.Context(), s.in))
	_, jobs := withdrawalPending(t, s.in.Private)
	require.NoError(t, s.in.Private.EraseSaves(ctx, jobs[0]))
	require.NoError(t, s.db.QueryRow(`SELECT count(*) FROM saves_stream_issues`).Scan(&count))
	require.Zero(t, count)
}

func TestPrivateStreamWideSubject(t *testing.T) {
	s := newStreamFixture(t)
	ctx := t.Context()
	w := s.owner
	w.OwnerDID = "did:web:abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyz.test"
	_, err := s.db.Exec(`INSERT INTO saves_enrollment_fences(owner_did,origin) VALUES ($1,$2)`, w.OwnerDID.String(), w.Origin)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO saves_catalogue VALUES ($1,$2,$3,$4)`, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation)
	require.NoError(t, err)
	b := make([]byte, 1276)
	_, err = rand.Read(b)
	require.NoError(t, err)
	subject := "at://did:web:" + hex.EncodeToString(b[:1020]) + "/social.coves.community.comment/" + hex.EncodeToString(b[1020:])
	f := streamFrame(w, 1, streamKey)
	f.Record["subject"] = subject
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	c := saves.Consumer{Verify: func(context.Context, string) (SavesGrantWork, string, error) {
		return w, "com.atproto.personalspace.policy", nil
	}, Apply: func(ctx context.Context, id string, w SavesGrantWork, c saves.Change) (string, error) {
		issue, err := savesindex.Apply(ctx, tx, id, w, c)
		require.NoError(t, err)
		return issue, err
	}, Alert: func() { t.Error("unexpected stop") }}
	issue, err := c.Process(ctx, "archive-a", f)
	require.NoError(t, err)
	require.Empty(t, issue)
	require.NoError(t, tx.Commit())
	var got string
	require.NoError(t, s.db.QueryRow(`SELECT subject_uri FROM saves_records`).Scan(&got))
	require.Equal(t, subject, got)
	s.process(t, s.peer, streamFrame(s.peer, 2, streamKey), "")
}

func TestPrivateStreamGrantDenial(t *testing.T) {
	for _, status := range []int32{http.StatusForbidden, http.StatusUnauthorized} {
		t.Run(http.StatusText(int(status)), func(t *testing.T) {
			s := newStreamFixture(t)
			ctx := t.Context()
			s.challenge.Store(status)
			s.provider.rejectNextRefresh()
			err := s.in.Handler.WithSavesGrant(ctx, s.owner, discoveryGetSpaceThrough)
			_, sessionErr := s.in.Private.GetSession(ctx, s.owner.OwnerDID, s.owner.GrantSessionID)
			if status == http.StatusForbidden {
				require.ErrorIs(t, err, ErrSavesResourceDenied)
				require.NoError(t, sessionErr)
			} else {
				require.ErrorIs(t, err, ErrRefreshRejected)
				require.NotErrorIs(t, err, saves.ErrFenced)
				require.ErrorIs(t, sessionErr, ErrSessionNotFound)
			}
			_, err = s.in.Handler.SavesStreamWork(ctx, discoverySpaceURI)
			require.Error(t, err)
			_, err = s.in.Handler.SavesStreamWork(ctx, saves.SpaceURI(s.peer.OwnerDID))
			require.NoError(t, err)
		})
	}
}

func TestPrivateStreamRejectedRefreshStorageFailure(t *testing.T) {
	s := newStreamFixture(t)
	s.challenge.Store(http.StatusUnauthorized)
	s.provider.rejectNextRefresh()
	err := s.in.Handler.WithSavesGrant(t.Context(), s.owner, func(ctx context.Context, host string, send SavesResourceRequest) error {
		rejected := discoveryGetSpaceThrough(ctx, host, send)
		require.ErrorIs(t, rejected, ErrRefreshRejected)
		require.NoError(t, withdrawalConfirm(t.Context(), s.in))
		// Break the pending session deletion in this disposable database.
		_, err := s.db.ExecContext(ctx, `ALTER TABLE saves_grant_sessions RENAME TO unavailable_sessions`)
		require.NoError(t, err)
		return rejected
	})
	require.ErrorIs(t, err, errSavesRefreshUnavailable)
	require.NotErrorIs(t, err, saves.ErrFenced)
	s.progress(t, 0)
}

func TestPrivateStreamCoordinatedDenial(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		s := newStreamFixture(t)
		h := s.in.Handler
		if failWrite {
			_, err := s.db.Exec(`ALTER TABLE saves_authorizations ADD CONSTRAINT refuse_loss CHECK (failed_checks=0)`)
			require.NoError(t, err)
		}
		s.challenge.Store(http.StatusForbidden)
		alerts := 0
		c := saves.Consumer{Verify: func(ctx context.Context, space string) (SavesGrantWork, string, error) {
			w, err := h.SavesStreamWork(ctx, space)
			if err == nil && w == s.owner {
				err = h.WithSavesGrant(ctx, w, discoveryGetSpaceThrough)
				require.ErrorIs(t, err, ErrSavesResourceDenied)
			}
			return w, "com.atproto.personalspace.policy", err
		}, Apply: h.ApplySavesChange, Alert: func() { alerts++ }}
		_, err := c.Process(t.Context(), "archive-a", streamFrame(s.owner, 1, streamKey))
		if failWrite {
			require.Error(t, err)
			require.Equal(t, 1, alerts)
			s.progress(t, 0)
			continue
		}
		require.NoError(t, err)
		s.records(t, s.owner)
		var target int
		require.NoError(t, s.db.QueryRow(`SELECT target FROM saves_stream_recovery WHERE owner_did=$1`, savesOwnerDID).Scan(&target))
		require.Equal(t, 1, target)
		_, err = c.Process(t.Context(), "archive-a", streamFrame(s.peer, 2, streamKey))
		require.NoError(t, err)
		s.records(t, s.peer, streamKey)
		s.progress(t, 2)
		require.Zero(t, alerts)
	}
}

func TestPrivateStreamMidFlightWithdrawal(t *testing.T) {
	for _, timing := range []string{"before dispatch", "during refresh", "during rejected refresh", "after getSpace"} {
		t.Run(timing, func(t *testing.T) {
			s := newStreamFixture(t)
			c := saves.Consumer{Verify: func(ctx context.Context, space string) (SavesGrantWork, string, error) {
				w, err := s.in.Handler.SavesStreamWork(ctx, space)
				require.NoError(t, err)
				err = s.in.Handler.WithSavesGrant(ctx, w, func(ctx context.Context, host string, send SavesResourceRequest) error {
					if w == s.owner && timing != "after getSpace" {
						if timing == "before dispatch" {
							require.NoError(t, withdrawalConfirm(t.Context(), s.in))
						} else {
							s.challenge.Store(http.StatusUnauthorized)
							s.provider.holdNextRefresh()
							if timing == "during rejected refresh" {
								s.provider.rejectNextRefresh()
							}
							result := make(chan error, 1)
							go func() { result <- discoveryGetSpaceThrough(ctx, host, send) }()
							s.provider.awaitHeldRefresh(t)
							require.NoError(t, withdrawalConfirm(t.Context(), s.in))
							s.provider.releaseRefresh()
							refreshErr := <-result
							require.Error(t, refreshErr)
							s.challenge.Store(0)
							if timing == "during rejected refresh" {
								require.ErrorIs(t, refreshErr, ErrRefreshRejected)
								return refreshErr
							}
							return spaces.ErrUnavailable
						}
						require.Error(t, discoveryGetSpaceThrough(ctx, host, send))
						return spaces.ErrUnavailable // the verifier redacts dispatch errors
					}
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/xrpc/com.atproto.space.getSpace?space="+space, nil)
					require.NoError(t, err)
					resp, err := send(req)
					require.NoError(t, err)
					require.NoError(t, resp.Body.Close())
					require.Equal(t, http.StatusOK, resp.StatusCode)
					if w == s.owner {
						require.NoError(t, withdrawalConfirm(t.Context(), s.in))
					}
					return nil
				})
				return w, "com.atproto.personalspace.policy", err
			}, Apply: s.in.Handler.ApplySavesChange, Alert: func() { t.Error("withdrawal stopped peer") }}
			issue, err := c.Process(t.Context(), "archive-a", streamFrame(s.owner, 1, streamKey))
			require.NoError(t, err)
			require.Equal(t, "fenced", issue)
			s.progress(t, 1)
			s.records(t, s.owner)
			issue, err = c.Process(t.Context(), "archive-a", streamFrame(s.peer, 2, streamKey))
			require.NoError(t, err)
			require.Empty(t, issue)
			s.progress(t, 2)
			s.records(t, s.peer, streamKey)
		})
	}
}

func TestPrivateStreamAtomicReset(t *testing.T) {
	s := newStreamFixture(t)
	s.process(t, s.owner, streamFrame(s.owner, 4, streamKey), "")
	s.process(t, s.peer, streamFrame(s.peer, 9, streamKey), "")
	ctx := t.Context()
	reset := saves.Change{Cursor: 13, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "sync"}
	_, err := s.db.ExecContext(ctx, `ALTER TABLE saves_stream_checkpoints ADD CONSTRAINT crash CHECK (cursor <> 13)`)
	require.NoError(t, err)
	_, err = s.in.Handler.ApplySavesChange(ctx, "archive-a", s.owner, reset)
	require.Error(t, err)
	s.progress(t, 9)
	s.records(t, s.owner, streamKey)
	_, err = s.db.ExecContext(ctx, `ALTER TABLE saves_stream_checkpoints DROP CONSTRAINT crash`)
	require.NoError(t, err)
	_, err = s.in.Handler.ApplySavesChange(ctx, "archive-b", s.owner, reset)
	require.Error(t, err)
	other, err := s.in.Handler.SavesStreamCursor(ctx, "archive-b")
	require.Zero(t, other)
	require.Error(t, err)
	s.progress(t, 9)
	s.records(t, s.owner, streamKey)
	s.process(t, s.owner, saves.Frame{Cursor: 13, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "sync"}, "")
	s.records(t, s.owner)
	s.records(t, s.peer, streamKey)
	s.process(t, s.owner, streamFrame(s.owner, 20, streamOther), "")
	// A replayed reset must not discard the later replacement set.
	_, err = s.in.Handler.ApplySavesChange(ctx, "archive-a", s.owner, reset)
	require.NoError(t, err)
	s.progress(t, 20)
	s.records(t, s.owner, streamOther)
}

func TestPrivateStreamErasure(t *testing.T) {
	s := newStreamFixture(t)
	s.process(t, s.owner, streamFrame(s.owner, 3, streamKey), "")
	stale := s.owner
	stale.Incarnation = "3514d74f-0086-4c28-a7b0-25b23be12f9e"
	change := saves.Change{Cursor: 8, Writer: savesOwnerDID, Space: discoverySpaceURI, Operation: "delete", Collection: "social.coves.feed.bookmark", Key: streamKey}
	ctx := t.Context()
	_, err := s.in.Handler.ApplySavesChange(ctx, "archive-a", stale, change)
	require.Error(t, err)
	stale = s.owner
	stale.Generation++
	_, err = s.in.Handler.ApplySavesChange(ctx, "archive-a", stale, change)
	require.Error(t, err)
	s.progress(t, 3)
	s.records(t, s.owner, streamKey)
	require.NoError(t, withdrawalConfirm(t.Context(), s.in))
	_, pending := withdrawalPending(t, s.in.Private)
	require.Len(t, pending, 1)
	require.NoError(t, s.in.Private.EraseSaves(ctx, pending[0]))
	s.records(t, s.owner)
	s.in.grant(t, s.in.session(t, savesOwnerDID, "archive-return"))
	due := discoveryDue(t, s.in)
	require.Len(t, due, 1)
	require.NoError(t, s.in.Handler.RecordSavesSpace(ctx, due[0], discoverySpaceURI))
	change.Operation, change.CID, change.Subject = "create", streamCID, streamSubject
	change.SavedAt = time.Date(2024, 4, 2, 1, 2, 3, 0, time.UTC)
	issue, err := s.in.Handler.ApplySavesChange(ctx, "archive-a", s.owner, change)
	require.NoError(t, err)
	require.Equal(t, "fenced", issue)
	s.progress(t, 8)
	s.process(t, s.peer, streamFrame(s.peer, 10, streamKey), "")
	s.records(t, s.owner)
	s.records(t, s.peer, streamKey)
}
