//go:build integration

package jetstream

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// voterErasureVoter is the account whose votes these tests send. It is the
// VOTER's erasure that is under test here, the mirror of
// TestVoteConsumer_SubjectInErasedAccount: the subject is live and its author
// is not erased, so the only reason to drop the vote is who cast it.
const voterErasureVoter = subjectGatePrefix + "erasedcaster"

// voterErasureWiring names how the consumer under test is built. The fix may
// read the erasure marker through the deleted-accounts lookup or through the
// notification repository's erasure gate, so both production-relevant shapes
// are exercised.
type voterErasureWiring int

const (
	// deleted-accounts lookup only, no notifications.
	wiringDeletedAccountsOnly voterErasureWiring = iota
	// what cmd/server buildVoteConsumer passes: the deleted-accounts lookup and
	// the notification repository.
	wiringProduction
	// deleted-accounts lookup only, with the deleted_accounts table renamed
	// away so the voter's marker cannot be read.
	wiringUnreadableMarkers
)

func voterErasureVoteEvent(subjectURI, direction string) *JetstreamEvent {
	return &JetstreamEvent{
		Kind:   "commit",
		Did:    voterErasureVoter,
		TimeUS: time.Now().UnixMicro(),
		Commit: &CommitEvent{
			Rev:        "3lvotererasedaa2a",
			Operation:  "create",
			Collection: "social.coves.feed.vote",
			RKey:       "erasedcastervote",
			CID:        "bafvotererasedvote",
			Record: map[string]interface{}{
				"$type":     "social.coves.feed.vote",
				"subject":   map[string]interface{}{"uri": subjectURI, "cid": "bafwithdrawsubject"},
				"direction": direction,
				"createdAt": "2026-03-01T01:00:00Z",
			},
		},
	}
}

// TestVoteConsumer_VoterInErasedAccount pins that a vote cast by an erased
// account (a migration-036 deleted_accounts marker on the VOTER's DID) is
// dropped: no votes row, no change to the subject's counts, and a nil return
// so the event is not redriven. An identical replay is dropped the same way.
// A vote that was dead-lettered before the erasure and is redriven after it is
// dropped too, and so is an erased voter's vote whose subject is not indexed.
// A marker read that fails must refuse the event transiently, without claiming
// its rev, rather than index it.
func TestVoteConsumer_VoterInErasedAccount(t *testing.T) {
	t.Parallel()

	const (
		postSubject    = 0
		commentSubject = 1
	)
	// Seeded counts are deliberately nonzero, so "unchanged" cannot be
	// satisfied by a write that floors at zero.
	seeded := subjectCounts{Upvotes: 3, Downvotes: 1, Score: 2}

	cases := []struct {
		name      string
		subject   int
		direction string
		wiring    voterErasureWiring
		erased    bool
		// redriven: the event first arrives before its subject is indexed and
		// before the voter is erased; the erasure and the subject land; the
		// identical event is then replayed.
		redriven bool
		// noSubject: the subject is never indexed, so the vote would be refused
		// by the ordering gate if the voter check did not run first.
		noSubject  bool
		wantErr    bool
		wantRow    bool
		wantCounts subjectCounts
	}{
		{
			name: "control: a live voter's upvote on a post is counted", subject: postSubject,
			direction: "up", wiring: wiringProduction, erased: false,
			wantRow: true, wantCounts: subjectCounts{Upvotes: 4, Downvotes: 1, Score: 3},
		},
		{
			name: "erased voter upvotes a post, deleted-accounts wiring", subject: postSubject,
			direction: "up", wiring: wiringDeletedAccountsOnly, erased: true, wantCounts: seeded,
		},
		{
			name: "erased voter upvotes a post, production wiring", subject: postSubject,
			direction: "up", wiring: wiringProduction, erased: true, wantCounts: seeded,
		},
		{
			name: "erased voter upvotes a comment, deleted-accounts wiring", subject: commentSubject,
			direction: "up", wiring: wiringDeletedAccountsOnly, erased: true, wantCounts: seeded,
		},
		{
			name: "erased voter upvotes a comment, production wiring", subject: commentSubject,
			direction: "up", wiring: wiringProduction, erased: true, wantCounts: seeded,
		},
		{
			name: "erased voter downvotes a post, production wiring", subject: postSubject,
			direction: "down", wiring: wiringProduction, erased: true, wantCounts: seeded,
		},
		{
			name: "erased voter downvotes a comment, deleted-accounts wiring", subject: commentSubject,
			direction: "down", wiring: wiringDeletedAccountsOnly, erased: true, wantCounts: seeded,
		},
		{
			name: "vote dead-lettered before erasure, redriven after, post, production wiring", subject: postSubject,
			direction: "up", wiring: wiringProduction, erased: true, redriven: true, wantCounts: seeded,
		},
		{
			name: "vote dead-lettered before erasure, redriven after, comment, deleted-accounts wiring", subject: commentSubject,
			direction: "up", wiring: wiringDeletedAccountsOnly, erased: true, redriven: true, wantCounts: seeded,
		},
		{
			name: "erased voter upvotes a subject that is not indexed, production wiring", subject: postSubject,
			direction: "up", wiring: wiringProduction, erased: true, noSubject: true,
		},
		{
			name: "erased voter upvotes a subject that is not indexed, deleted-accounts wiring", subject: commentSubject,
			direction: "up", wiring: wiringDeletedAccountsOnly, erased: true, noSubject: true,
		},
		{
			name: "erasure marker cannot be read: refused, nothing indexed", subject: postSubject,
			direction: "up", wiring: wiringUnreadableMarkers, erased: false,
			wantErr: true, wantCounts: seeded,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			ctx := context.Background()

			subject := countSubjects[tc.subject]
			subjectURI := "at://" + subject.repoDID + "/" + subject.collection + "/withdrawsubject"
			voteURI := "at://" + voterErasureVoter + "/social.coves.feed.vote/erasedcastervote"

			var consumer *VoteEventConsumer
			switch tc.wiring {
			case wiringDeletedAccountsOnly:
				consumer = NewVoteEventConsumer(postgres.NewVoteRepository(db), newMockUserService(), db,
					WithVoteDeletedAccounts(postgres.NewDeletedAccountRepository(db)))
			case wiringProduction:
				consumer = NewVoteEventConsumer(postgres.NewVoteRepository(db), newMockUserService(), db,
					WithVoteDeletedAccounts(postgres.NewDeletedAccountRepository(db)),
					WithVoteNotifications(postgres.NewNotificationRepository(db)))
			case wiringUnreadableMarkers:
				consumer = NewVoteEventConsumer(postgres.NewVoteRepository(db), newMockUserService(), db,
					WithVoteDeletedAccounts(postgres.NewDeletedAccountRepository(db)))
			}

			// One event value, handled every time, so a replay is identical by
			// construction (same URI, CID and rev).
			event := voterErasureVoteEvent(subjectURI, tc.direction)

			if tc.redriven {
				err := consumer.HandleEvent(ctx, event)
				require.Error(t, err, "setup: the first delivery precedes its subject and must be refused")
				require.ErrorIs(t, err, ErrUnresolvedReference,
					"setup: the first delivery must be refused as an unresolved reference so it is redriven")
				exists, _ := voteRowState(t, db, voteURI)
				require.False(t, exists, "setup: the refused first delivery must leave no row")
			}

			if !tc.noSubject {
				subject.seedLive(t, db, subjectURI, seeded)
			}
			if tc.wiring == wiringUnreadableMarkers {
				_, err := db.Exec(`ALTER TABLE deleted_accounts RENAME TO deleted_accounts_unreadable`)
				require.NoError(t, err, "setup: make the erasure marker table unreadable")
			}
			if tc.erased {
				markAccountDeleted(t, db, voterErasureVoter)
			}

			err := consumer.HandleEvent(ctx, event)
			if tc.wantErr {
				require.Error(t, err,
					"a vote whose voter's erasure marker cannot be read must be refused, not indexed")
				var databaseError *pq.Error
				assert.True(t, errors.As(err, &databaseError) && databaseError.Code == "42P01",
					"the refusal must come from the failed erasure marker read, got %v", err)
				assert.NotErrorIs(t, err, ErrPermanentEvent,
					"an unreadable marker table is transient; the redrive must be able to retry")
			} else {
				require.NoError(t, err,
					"the vote must be accepted or dropped, not refused into the dead letter queue")
			}

			exists, _ := voteRowState(t, db, voteURI)
			assert.Equal(t, tc.wantRow, exists,
				"votes row at %s: an erased voter's vote must leave no row", voteURI)
			if !tc.noSubject {
				assert.Equal(t, tc.wantCounts, readSubjectCounts(t, db, subject.countsQuery, subjectURI),
					"subject counts (upvotes, downvotes, score)")
			}

			// A refused event must leave its rev unclaimed so the redrive can
			// apply it; a dropped one claims it as a tombstone.
			var revClaims int
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT count(*) FROM jetstream_record_revs WHERE record_uri = $1 AND rev = $2`,
				voteURI, event.Commit.Rev).Scan(&revClaims))
			if tc.wantErr {
				assert.Zero(t, revClaims, "a refused vote must not claim its rev, or the redrive is skipped as stale")
				return
			}
			assert.Equal(t, 1, revClaims, "an accepted or dropped vote must claim its rev")

			// The identical replay (a duplicate delivery or a redrive) must
			// change nothing further.
			require.NoError(t, consumer.HandleEvent(ctx, event), "an identical replay must not be refused")
			exists, _ = voteRowState(t, db, voteURI)
			assert.Equal(t, tc.wantRow, exists, "votes row at %s after the identical replay", voteURI)
			if !tc.noSubject {
				assert.Equal(t, tc.wantCounts, readSubjectCounts(t, db, subject.countsQuery, subjectURI),
					"subject counts after the identical replay")
			}
		})
	}
}

// TestVoteConsumer_VoterErasureCommittingDuringIndexDropsVote pins that the
// deleted-accounts-only wiring reads the voter's erasure marker under the
// voter's shared erasure lock in the index transaction. A fixture transaction
// does what user_repo.Delete does: it holds the exclusive erasure lock and
// writes the marker. The consumer must wait on that lock, then see the
// committed marker and drop the vote. A marker read outside the transaction,
// or without the lock, sees "not erased" before the deletion commits and
// counts a vote by an erased account.
func TestVoteConsumer_VoterErasureCommittingDuringIndexDropsVote(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel) // registered before the open fixture transaction

	subject := countSubjects[0]
	subjectURI := "at://" + subject.repoDID + "/" + subject.collection + "/withdrawsubject"
	voteURI := "at://" + voterErasureVoter + "/social.coves.feed.vote/erasedcastervote"
	seeded := subjectCounts{Upvotes: 3, Downvotes: 1, Score: 2}
	subject.seedLive(t, db, subjectURI, seeded)

	connection, err := db.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	transaction, err := connection.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		rollbackError := transaction.Rollback()
		require.True(t, rollbackError == nil || errors.Is(rollbackError, sql.ErrTxDone),
			"rolling back fixture transaction: %v", rollbackError)
	})
	var fixtureProcessID int
	require.NoError(t, transaction.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&fixtureProcessID))
	_, err = transaction.ExecContext(ctx, "SELECT pg_advisory_xact_lock("+postgres.ErasureLockKeySQL+")", voterErasureVoter)
	require.NoError(t, err)
	_, err = transaction.ExecContext(ctx,
		`INSERT INTO deleted_accounts (did, deleted_at) VALUES ($1, NOW())`, voterErasureVoter)
	require.NoError(t, err)

	consumer := NewVoteEventConsumer(postgres.NewVoteRepository(db), newMockUserService(), db,
		WithVoteDeletedAccounts(postgres.NewDeletedAccountRepository(db)))
	event := voterErasureVoteEvent(subjectURI, "up")
	results := make(chan error, 1)
	started, finished := false, false
	voteGroupResultsCleanup(t, ctx, results, &started, &finished, "HandleEvent(erased voter's vote)")
	started = true
	go func() { results <- consumer.HandleEvent(ctx, event) }()

	commentErasureBlockedByFixture(t, ctx, transaction, fixtureProcessID, "pg_advisory_xact_lock_shared")
	require.NoError(t, transaction.Commit())
	commentErasureResult(t, ctx, results, "HandleEvent(erased voter's vote)")
	finished = true

	exists, _ := voteRowState(t, db, voteURI)
	assert.False(t, exists, "a vote whose voter's erasure committed while it waited must leave no row")
	assert.Equal(t, seeded, readSubjectCounts(t, db, subject.countsQuery, subjectURI),
		"a vote whose voter's erasure committed while it waited must not change counts")
}
