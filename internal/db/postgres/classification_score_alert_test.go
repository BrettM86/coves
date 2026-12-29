//go:build integration

package postgres

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"Coves/internal/atproto/embedblobs"
	"Coves/internal/classifier/cloudflare/cloudflaretest"
	"Coves/internal/core/classification"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Classifier score alerts: the worker stores an alert row per met
// (result, question) pair with its result, and the alert service delivers it
// after commit and from its sweep, through the real Postgres repositories.

// scoreAlertMinorsAndSpam are the thresholds the suites run with.
var scoreAlertMinorsAndSpam = []classification.ScoreAlertThreshold{
	{QuestionKey: "sexual_minors", Threshold: 0.3},
	{QuestionKey: "fraud_scam", Threshold: 0.5},
}

// scoreAlertProbabilities is a full answer whose sexual_minors and
// spam_scam probabilities are minors and spam; every other key is low.
func scoreAlertProbabilities(minors, spam float64) map[string]float64 {
	return map[string]float64{
		"sexual_explicit":   0.01,
		"sexual_suggestive": 0.02,
		"sexual_minors":     minors,
		"graphic_violence":  0.04,
		"hate_harassment":   0.05,
		"fraud_scam":        spam,
		"commercial_spam":   0.07,
	}
}

type scoreAlertRow struct {
	ResultID      int64
	QuestionKey   string
	SubjectKind   string
	DeliveredAt   sql.NullTime
	Attempts      int
	LastErrorCode sql.NullString
	NextAttemptAt sql.NullTime
}

// scoreAlerts reads every classification_score_alerts row, ordered by
// question key, with its times in UTC.
func (f *classificationFixture) scoreAlerts(t *testing.T) []scoreAlertRow {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), `
		SELECT result_id, question_key, subject_kind, delivered_at, attempts, last_error_code, next_attempt_at
		FROM classification_score_alerts
		ORDER BY question_key, id
	`)
	require.NoError(t, err, "reading classification_score_alerts")
	defer func() { _ = rows.Close() }()
	var out []scoreAlertRow
	for rows.Next() {
		var row scoreAlertRow
		require.NoError(t, rows.Scan(&row.ResultID, &row.QuestionKey, &row.SubjectKind, &row.DeliveredAt,
			&row.Attempts, &row.LastErrorCode, &row.NextAttemptAt))
		row.DeliveredAt.Time = row.DeliveredAt.Time.UTC()
		row.NextAttemptAt.Time = row.NextAttemptAt.Time.UTC()
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

// resultID reads the id of the single result of subjectURI.
func (f *classificationFixture) resultID(t *testing.T, subjectURI string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, f.db.QueryRowContext(t.Context(),
		`SELECT id FROM classification_results WHERE subject_uri = $1`, subjectURI).Scan(&id))
	return id
}

// scoreAlertWorker builds the alert service over the real repository with
// sender and cfg, on the fixture's clock, and a worker that reads subject
// images from pds, raises alerts against thresholds and notifies that
// service.
func (f *classificationFixture) scoreAlertWorker(t *testing.T, pds *classificationImagePDS, thresholds []classification.ScoreAlertThreshold, sender classification.MessageSender, cfg classification.ScoreAlertDeliveryConfig) (*classification.Worker, *classification.ScoreAlertService) {
	t.Helper()
	service := classification.NewScoreAlertService(NewClassificationScoreAlertRepository(f.db), sender, cfg, f.clock.Now, signalLogger())
	worker := f.imageWorker(t, pds, nil, classification.WithScoreAlerts(thresholds, service))
	return worker, service
}

// imagePost seeds a visible post carrying one fetchable, referenced image
// from pds, so its request is asked every question, sexual_minors included.
// It returns the post URI.
func (f *classificationFixture) imagePost(t *testing.T, pds *classificationImagePDS, authorDID, rkey, title string) string {
	t.Helper()
	postURI := postV2URI(authorDID, rkey)
	cid := pds.addImage(t, 701)
	f.referenceBlobs(t, authorDID, postURI, postImageReferences(cid))
	require.Equal(t, postURI, f.visiblePostWithEmbed(t, f.community, authorDID, rkey, title, "", classificationGalleryJSON(cid)))
	return postURI
}

// sweepAt sets the clock to at and runs one alert sweep.
func (f *classificationFixture) sweepAt(t *testing.T, service *classification.ScoreAlertService, at time.Time) {
	t.Helper()
	f.clock.Set(at)
	require.NoError(t, service.Sweep(t.Context()))
}

// scoreAlertFailed is the send_failed error code column value.
func scoreAlertFailed() sql.NullString {
	return sql.NullString{String: "send_failed", Valid: true}
}

// scoreAlertTime is a set timestamp column value.
func scoreAlertTime(at time.Time) sql.NullTime { return sql.NullTime{Time: at, Valid: true} }

// TestClassificationScoreAlertRetriesThenDeliversOnce: a post whose
// sexual_minors probability meets its threshold stores one alert with its
// result; the after-commit send fails and is retried by the sweep after the
// base delay, which delivers it once (B4).
func TestClassificationScoreAlertRetriesThenDeliversOnce(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(scoreAlertProbabilities(0.31, 0.2), classificationCannedInputTokens))
	sender := &signalSender{err: errors.New("telegram unavailable")}
	pds := &classificationImagePDS{}
	worker, service := f.scoreAlertWorker(t, pds, scoreAlertMinorsAndSpam, sender,
		classification.ScoreAlertDeliveryConfig{AttemptLimit: 8, RetryBaseDelay: time.Minute, WebBaseURL: "https://coves.test"})

	postURI := f.imagePost(t, pds, f.author(t, "clsalertpost"), "3lclsalert0001", "Alert lighthouse gulls")
	f.enqueue(t, postURI, classificationT0)

	f.run(t, worker, classificationT0)

	assert.Equal(t, "classified", f.job(t, postURI).Status)
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM classification_results WHERE subject_uri = $1`, postURI))
	resultID := f.resultID(t, postURI)
	assert.Equal(t, []scoreAlertRow{{
		ResultID:      resultID,
		QuestionKey:   "sexual_minors",
		SubjectKind:   "post",
		Attempts:      1,
		LastErrorCode: scoreAlertFailed(),
		NextAttemptAt: scoreAlertTime(time.Date(2026, 11, 12, 12, 1, 0, 0, time.UTC)),
	}}, f.scoreAlerts(t), "one alert for the met question; the failed after-commit send is retried after the base delay")
	require.Len(t, sender.Attempts(), 1, "the after-commit delivery sends once")

	f.sweepAt(t, service, time.Date(2026, 11, 12, 12, 0, 30, 0, time.UTC))
	assert.Len(t, sender.Attempts(), 1, "an alert before its next attempt is not sent")

	sender.SetErr(nil)
	f.sweepAt(t, service, time.Date(2026, 11, 12, 12, 1, 0, 0, time.UTC))
	assert.Equal(t, []string{fmt.Sprintf("Classifier score alert: result %d, question sexual_minors, subject post\n"+
		"URI: at://did:plc:clsalertpost/social.coves.community.postv2/3lclsalert0001\n"+
		"Open: https://coves.test/c/did:plc:visclscommunity/post/did:plc:clsalertpost/3lclsalert0001", resultID)},
		sender.Delivered(), "the due alert is delivered once, naming its result and linking its subject")
	alerts := f.scoreAlerts(t)
	require.Len(t, alerts, 1)
	assert.Equal(t, scoreAlertTime(time.Date(2026, 11, 12, 12, 1, 0, 0, time.UTC)), alerts[0].DeliveredAt)

	f.sweepAt(t, service, time.Date(2026, 11, 12, 13, 0, 0, 0, time.UTC))
	assert.Len(t, sender.Attempts(), 2, "a delivered alert is not sent again")
}

// TestClassificationScoreAlertOnePerMetPair: the worker stores one alert per
// met question with the result, carrying the subject kind, and none when no
// question is met (B4b).
func TestClassificationScoreAlertOnePerMetPair(t *testing.T) {
	for _, row := range []struct {
		name          string
		probabilities map[string]float64
		seed          func(t *testing.T, f *classificationFixture, pds *classificationImagePDS) string
		// want lists the expected alerts' (question, subject kind).
		want [][2]string
	}{
		{
			name:          "comment meeting both thresholds",
			probabilities: scoreAlertProbabilities(0.5, 0.9),
			seed: func(t *testing.T, f *classificationFixture, pds *classificationImagePDS) string {
				root := f.visiblePost(t, f.community, f.author(t, "clsalertroot"), "3lclsalertrt01", "Alert root heron")
				commenterDID := f.author(t, "clsalertcmt")
				cid := pds.addImage(t, 702)
				comment := seedClassificationCommentWithEmbed(t, f.db, commenterDID, "3lclsalertcm01", root, root, "Alert reply heron",
					classificationGalleryJSON(cid))
				f.referenceBlobs(t, commenterDID, comment, []embedblobs.Reference{{CID: cid, Kind: embedblobs.KindCommentImage}})
				f.enqueueComment(t, comment, classificationT0)
				return comment
			},
			want: [][2]string{{"fraud_scam", "comment"}, {"sexual_minors", "comment"}},
		},
		{
			name:          "post meeting no threshold",
			probabilities: scoreAlertProbabilities(0.29, 0.49),
			seed: func(t *testing.T, f *classificationFixture, pds *classificationImagePDS) string {
				post := f.imagePost(t, pds, f.author(t, "clsalertnone"), "3lclsalertno01", "Quiet harbour terns")
				f.enqueue(t, post, classificationT0)
				return post
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newClassificationFixture(t, cloudflaretest.Canned(row.probabilities, classificationCannedInputTokens))
			sender := &signalSender{}
			pds := &classificationImagePDS{}
			worker, _ := f.scoreAlertWorker(t, pds, scoreAlertMinorsAndSpam, sender,
				classification.ScoreAlertDeliveryConfig{AttemptLimit: 8, RetryBaseDelay: time.Minute})
			subjectURI := row.seed(t, f, pds)

			f.run(t, worker, classificationT0)

			assert.Equal(t, "classified", f.job(t, subjectURI).Status)
			assert.Equal(t, row.probabilities["sexual_minors"], f.result(t, subjectURI).Probabilities["sexual_minors"],
				"the subject carries an image, so its sexual_minors score is stored")
			resultID := f.resultID(t, subjectURI)
			got := [][2]string{}
			for _, alert := range f.scoreAlerts(t) {
				assert.Equal(t, resultID, alert.ResultID, "each alert names the stored result")
				got = append(got, [2]string{alert.QuestionKey, alert.SubjectKind})
			}
			want := row.want
			if want == nil {
				want = [][2]string{}
			}
			assert.Equal(t, want, got)
			assert.Len(t, sender.Delivered(), len(row.want), "each stored alert is delivered after commit, and nothing else is sent")
		})
	}
}

// TestClassificationScoreAlertStopsAtTheAttemptLimit: an alert whose sends
// always fail is sent AttemptLimit times with backoff, then left undelivered
// (B5).
func TestClassificationScoreAlertStopsAtTheAttemptLimit(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(scoreAlertProbabilities(0.9, 0.1), classificationCannedInputTokens))
	sender := &signalSender{err: errors.New("telegram unavailable")}
	pds := &classificationImagePDS{}
	worker, service := f.scoreAlertWorker(t, pds, scoreAlertMinorsAndSpam, sender,
		classification.ScoreAlertDeliveryConfig{AttemptLimit: 2, RetryBaseDelay: time.Minute})

	postURI := f.imagePost(t, pds, f.author(t, "clsalertlimit"), "3lclsalertlm01", "Limit puffin burrow")
	f.enqueue(t, postURI, classificationT0)

	f.run(t, worker, classificationT0)
	require.Len(t, sender.Attempts(), 1, "the after-commit send is the first attempt")

	f.sweepAt(t, service, time.Date(2026, 11, 12, 12, 1, 0, 0, time.UTC))
	require.Len(t, sender.Attempts(), 2, "the sweep at the retry time is the second attempt")
	assert.Equal(t, []scoreAlertRow{{
		ResultID:      f.resultID(t, postURI),
		QuestionKey:   "sexual_minors",
		SubjectKind:   "post",
		Attempts:      2,
		LastErrorCode: scoreAlertFailed(),
		NextAttemptAt: scoreAlertTime(time.Date(2026, 11, 12, 12, 3, 0, 0, time.UTC)),
	}}, f.scoreAlerts(t), "the second failure backs off twice the base delay")

	f.sweepAt(t, service, time.Date(2026, 11, 12, 13, 1, 0, 0, time.UTC))
	assert.Len(t, sender.Attempts(), 2, "an alert at the attempt limit is not sent again")
	alerts := f.scoreAlerts(t)
	require.Len(t, alerts, 1)
	assert.Equal(t, 2, alerts[0].Attempts)
	assert.False(t, alerts[0].DeliveredAt.Valid, "an abandoned alert stays undelivered")
}

// TestClassificationScoreAlertNotRaisedForADiscardedResult: a result whose
// job was closed while its request was in flight is discarded with no alert
// row and no send (B6).
func TestClassificationScoreAlertNotRaisedForADiscardedResult(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(scoreAlertProbabilities(0.9, 0.9), classificationCannedInputTokens))
	sender := &signalSender{}
	worker, service := f.scoreAlertWorker(t, &classificationImagePDS{}, scoreAlertMinorsAndSpam, sender,
		classification.ScoreAlertDeliveryConfig{AttemptLimit: 8, RetryBaseDelay: time.Minute})

	postURI := f.visiblePost(t, f.community, f.author(t, "clsalertgone"), "3lclsalertgn01", "Discarded cormorant roost")
	f.enqueue(t, postURI, classificationT0)
	var (
		once     sync.Once
		closeErr error
	)
	f.transport.SetBeforeAnswer(func(*http.Request) {
		once.Do(func() {
			_, closeErr = f.db.ExecContext(t.Context(),
				`UPDATE classification_jobs SET status = 'closed', close_reason = 'superseded' WHERE subject_uri = $1`, postURI)
		})
	})

	f.run(t, worker, classificationT0)

	require.NoError(t, closeErr)
	require.Len(t, f.transport.Requests(), 1)
	assert.Equal(t, "closed", f.job(t, postURI).Status)
	assert.Equal(t, 0, f.count(t, `SELECT count(*) FROM classification_results WHERE subject_uri = $1`, postURI))
	assert.Empty(t, f.scoreAlerts(t), "a discarded result raises no alert")
	f.sweepAt(t, service, time.Date(2026, 11, 12, 12, 5, 0, 0, time.UTC))
	assert.Empty(t, sender.Attempts(), "nothing is sent for a discarded result")
}

// TestClassificationScoreAlertDeliveryIsExactlyOnce: two due alerts of one
// stored result are each sent once when an after-commit delivery and a sweep
// overlap, and when a sweep's run outlives its first claim's lease; an
// outcome written under an expired lease is refused (B7).
func TestClassificationScoreAlertDeliveryIsExactlyOnce(t *testing.T) {
	// seedTwoAlerts stores one post result meeting both thresholds with no
	// notifier, so its two alerts (sexual_minors, spam_scam) are due and
	// unsent. It returns the result's job ID and the two alert messages,
	// whose post is by did:plc:<label>.
	seedTwoAlerts := func(t *testing.T, f *classificationFixture, label string) (jobID int64, minorsText, spamText string) {
		t.Helper()
		pds := &classificationImagePDS{}
		worker := f.imageWorker(t, pds, nil, classification.WithScoreAlerts(scoreAlertMinorsAndSpam, nil))
		postURI := f.imagePost(t, pds, f.author(t, label), "3lclsalertxo01", "Exactly once kittiwake ledge")
		f.enqueue(t, postURI, classificationT0)
		f.run(t, worker, classificationT0)
		require.Len(t, f.scoreAlerts(t), 2, "both thresholds are met, so two alerts are stored")
		require.NoError(t, f.db.QueryRowContext(t.Context(),
			`SELECT id FROM classification_jobs WHERE subject_uri = $1`, postURI).Scan(&jobID))
		resultID := f.resultID(t, postURI)
		// The services below have no WebBaseURL, so the messages carry no
		// Open line.
		subjectLine := "\nURI: at://did:plc:" + label + "/social.coves.community.postv2/3lclsalertxo01"
		return jobID,
			fmt.Sprintf("Classifier score alert: result %d, question sexual_minors, subject post", resultID) + subjectLine,
			fmt.Sprintf("Classifier score alert: result %d, question fraud_scam, subject post", resultID) + subjectLine
	}

	t.Run("sweep during a blocked after-commit send", func(t *testing.T) {
		f := newClassificationFixture(t, cloudflaretest.Canned(scoreAlertProbabilities(0.5, 0.9), classificationCannedInputTokens))
		jobID, minorsText, spamText := seedTwoAlerts(t, f, "clsalertxoa")
		sender := &blockingSignalSender{entered: make(chan struct{}), release: make(chan struct{})}
		repo := NewClassificationScoreAlertRepository(f.db)
		cfg := classification.ScoreAlertDeliveryConfig{AttemptLimit: 8, RetryBaseDelay: time.Minute}
		afterCommit := classification.NewScoreAlertService(repo, sender, cfg, f.clock.Now, signalLogger())
		sweeper := classification.NewScoreAlertService(repo, sender, cfg, f.clock.Now, signalLogger())

		delivered := make(chan struct{})
		go func() {
			defer close(delivered)
			afterCommit.DeliverPending(t.Context(), jobID)
		}()
		select {
		case <-sender.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("DeliverPending never sent a due alert")
		}
		require.NoError(t, sweeper.Sweep(t.Context()), "sweep while the after-commit send is in flight")
		close(sender.release)
		<-delivered

		assert.ElementsMatch(t, []string{minorsText, spamText}, sender.Attempts(), "each alert is sent exactly once")
		for _, alert := range f.scoreAlerts(t) {
			assert.Equal(t, scoreAlertTime(classificationT0), alert.DeliveredAt, "%s is delivered", alert.QuestionKey)
			assert.Equal(t, 0, alert.Attempts, "%s records no failed attempt", alert.QuestionKey)
		}
	})

	t.Run("sweep outliving its first lease", func(t *testing.T) {
		f := newClassificationFixture(t, cloudflaretest.Canned(scoreAlertProbabilities(0.5, 0.9), classificationCannedInputTokens))
		_, minorsText, spamText := seedTwoAlerts(t, f, "clsalertxob")
		sender := newGatedFailingSender(1, 2)
		repo := NewClassificationScoreAlertRepository(f.db)
		// A ten-minute backoff keeps a failed alert out of the second sweep.
		cfg := classification.ScoreAlertDeliveryConfig{AttemptLimit: 8, RetryBaseDelay: 10 * time.Minute}
		slow := classification.NewScoreAlertService(repo, sender, cfg, f.clock.Now, signalLogger())
		other := classification.NewScoreAlertService(repo, sender, cfg, f.clock.Now, signalLogger())

		swept := make(chan error, 1)
		go func() { swept <- slow.Sweep(t.Context()) }()

		// The first send takes four minutes, inside the lease taken at T0.
		sender.waitEntered(t, 1)
		f.clock.Set(time.Date(2026, 11, 12, 12, 4, 0, 0, time.UTC))
		close(sender.release[1])

		// The second send is still running at T0+6m, past a lease taken at T0.
		sender.waitEntered(t, 2)
		f.clock.Set(time.Date(2026, 11, 12, 12, 6, 0, 0, time.UTC))
		require.NoError(t, other.Sweep(t.Context()), "a second sweep while the slow sweep sends")
		close(sender.release[2])
		require.NoError(t, <-swept)

		assert.Equal(t, 1, sender.sendsContaining(minorsText), "the first alert is sent once")
		assert.Equal(t, 1, sender.sendsContaining(spamText), "the second alert is sent once")
		alerts := f.scoreAlerts(t)
		require.Len(t, alerts, 2)
		assert.Equal(t, []scoreAlertRow{
			{
				ResultID:      alerts[0].ResultID,
				QuestionKey:   "fraud_scam",
				SubjectKind:   "post",
				Attempts:      1,
				LastErrorCode: scoreAlertFailed(),
				NextAttemptAt: scoreAlertTime(time.Date(2026, 11, 12, 12, 16, 0, 0, time.UTC)),
			},
			{
				ResultID:      alerts[0].ResultID,
				QuestionKey:   "sexual_minors",
				SubjectKind:   "post",
				Attempts:      1,
				LastErrorCode: scoreAlertFailed(),
				NextAttemptAt: scoreAlertTime(time.Date(2026, 11, 12, 12, 14, 0, 0, time.UTC)),
			},
		}, alerts, "each failed send counts one attempt and backs off from the slow sweep's clock")
	})

	t.Run("outcome under an expired lease", func(t *testing.T) {
		f := newClassificationFixture(t, cloudflaretest.Canned(scoreAlertProbabilities(0.5, 0.9), classificationCannedInputTokens))
		jobID, _, _ := seedTwoAlerts(t, f, "clsalertxoc")
		repo := NewClassificationScoreAlertRepository(f.db)
		ctx := t.Context()
		firstLease := time.Date(2026, 11, 12, 12, 5, 0, 0, time.UTC)
		secondLease := time.Date(2026, 11, 12, 12, 11, 0, 0, time.UTC)

		stale, ok, err := repo.ClaimDueAlert(ctx, jobID, classificationT0, firstLease, 8)
		require.NoError(t, err)
		require.True(t, ok)
		other, ok, err := repo.ClaimDueAlert(ctx, jobID, classificationT0, firstLease, 8)
		require.NoError(t, err)
		require.True(t, ok)
		require.NotEqual(t, stale.ID, other.ID)
		require.NoError(t, repo.MarkAlertDelivered(ctx, other.ID, firstLease, classificationT0),
			"an outcome under a held lease is recorded")

		// Past the first lease, another claim takes the stale claim's alert.
		reclaimed, ok, err := repo.ClaimDueAlert(ctx, jobID, time.Date(2026, 11, 12, 12, 6, 0, 0, time.UTC), secondLease, 8)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, stale.ID, reclaimed.ID)

		assert.ErrorIs(t, repo.MarkAlertDelivered(ctx, stale.ID, firstLease, time.Date(2026, 11, 12, 12, 7, 0, 0, time.UTC)),
			classification.ErrScoreAlertLeaseLost, "delivery under the expired lease is refused")
		assert.ErrorIs(t, repo.MarkAlertFailed(ctx, stale.ID, firstLease, "send_failed", time.Date(2026, 11, 12, 12, 20, 0, 0, time.UTC)),
			classification.ErrScoreAlertLeaseLost, "failure under the expired lease is refused")
		assert.ErrorIs(t, repo.MarkAlertDelivered(ctx, other.ID, firstLease, time.Date(2026, 11, 12, 12, 7, 0, 0, time.UTC)),
			classification.ErrScoreAlertLeaseLost, "a delivered alert's lease is no longer held")

		for _, alert := range f.scoreAlerts(t) {
			if alert.DeliveredAt.Valid {
				assert.Equal(t, scoreAlertTime(classificationT0), alert.DeliveredAt, "the delivered alert keeps its first delivery time")
				continue
			}
			assert.Equal(t, 0, alert.Attempts, "the refused failure counts no attempt")
			assert.False(t, alert.LastErrorCode.Valid, "the refused failure records no error code")
			assert.Equal(t, scoreAlertTime(secondLease), alert.NextAttemptAt, "the newer claim's lease stands")
		}
	})
}

// TestClassificationScoreAlertClaimCarriesTheSubject: a claimed alert carries
// its result's subject URI and community DID and, for a comment, the URI of
// the comment's root post (not its parent); a comment whose row is gone
// still claims, with no root post URI.
func TestClassificationScoreAlertClaimCarriesTheSubject(t *testing.T) {
	type subject struct{ SubjectURI, CommunityDID, RootURI string }
	// thread seeds a root post and a nested reply (a reply to a reply to the
	// root), enqueues the nested reply and returns its URI.
	thread := func(t *testing.T, f *classificationFixture) string {
		root := f.visiblePost(t, f.community, f.author(t, "clsalertlnkr"), "3lclsalertlr01", "Link root heron")
		parent := seedClassificationComment(t, f.db, f.author(t, "clsalertlnkm"), "3lclsalertlm01", root, root, "Link parent heron")
		reply := seedClassificationComment(t, f.db, f.author(t, "clsalertlnkc"), "3lclsalertlc01", root, parent, "Link nested heron")
		f.enqueueComment(t, reply, classificationT0)
		return reply
	}
	for _, row := range []struct {
		name string
		// seed seeds and enqueues the subject; the returned func, when not
		// nil, runs after the worker stores the alert.
		seed func(t *testing.T, f *classificationFixture) func()
		want subject
	}{
		{
			name: "post",
			seed: func(t *testing.T, f *classificationFixture) func() {
				post := f.visiblePost(t, f.community, f.author(t, "clsalertlnkp"), "3lclsalertlp01", "Link post heron")
				f.enqueue(t, post, classificationT0)
				return nil
			},
			want: subject{
				SubjectURI:   "at://did:plc:clsalertlnkp/social.coves.community.postv2/3lclsalertlp01",
				CommunityDID: "did:plc:visclscommunity",
			},
		},
		{
			name: "nested reply",
			seed: func(t *testing.T, f *classificationFixture) func() { thread(t, f); return nil },
			want: subject{
				SubjectURI:   "at://did:plc:clsalertlnkc/social.coves.community.comment/3lclsalertlc01",
				CommunityDID: "did:plc:visclscommunity",
				RootURI:      "at://did:plc:clsalertlnkr/social.coves.community.postv2/3lclsalertlr01",
			},
		},
		{
			name: "comment whose row is gone",
			seed: func(t *testing.T, f *classificationFixture) func() {
				reply := thread(t, f)
				return func() {
					_, err := f.db.ExecContext(t.Context(), `DELETE FROM comments WHERE uri = $1`, reply)
					require.NoError(t, err)
				}
			},
			want: subject{
				SubjectURI:   "at://did:plc:clsalertlnkc/social.coves.community.comment/3lclsalertlc01",
				CommunityDID: "did:plc:visclscommunity",
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newClassificationFixture(t, cloudflaretest.Canned(scoreAlertProbabilities(0.1, 0.9), classificationCannedInputTokens))
			worker := f.imageWorker(t, &classificationImagePDS{}, nil, classification.WithScoreAlerts(scoreAlertMinorsAndSpam, nil))
			afterRun := row.seed(t, f)
			f.run(t, worker, classificationT0)
			require.Len(t, f.scoreAlerts(t), 1, "the text-only subject meets spam_scam only")
			if afterRun != nil {
				afterRun()
			}

			alert, ok, err := NewClassificationScoreAlertRepository(f.db).ClaimDueAlert(t.Context(), 0, classificationT0,
				time.Date(2026, 11, 12, 12, 5, 0, 0, time.UTC), 8)

			require.NoError(t, err)
			require.True(t, ok, "the stored alert is due")
			assert.Equal(t, "fraud_scam", alert.QuestionKey)
			assert.Equal(t, row.want, subject{SubjectURI: alert.SubjectURI, CommunityDID: alert.CommunityDID, RootURI: alert.RootURI})
		})
	}
}

// TestClassificationSexualMinorsIsAskedOnlyWithAnImage: with a provider
// that answers 0.9 to every question and a sexual_minors alert at 0.3, a
// text-only post is not asked sexual_minors, so its result has no
// sexual_minors score and raises no alert; a post with a fetched image is
// asked it, stores its score and raises its alert.
func TestClassificationSexualMinorsIsAskedOnlyWithAnImage(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(map[string]float64{
		"sexual_explicit":   0.9,
		"sexual_suggestive": 0.9,
		"sexual_minors":     0.9,
		"graphic_violence":  0.9,
		"hate_harassment":   0.9,
		"fraud_scam":        0.9,
		"commercial_spam":   0.07,
	}, classificationCannedInputTokens))
	sender := &signalSender{}
	pds := &classificationImagePDS{}
	worker, _ := f.scoreAlertWorker(t, pds, []classification.ScoreAlertThreshold{{QuestionKey: "sexual_minors", Threshold: 0.3}},
		sender, classification.ScoreAlertDeliveryConfig{AttemptLimit: 8, RetryBaseDelay: time.Minute})

	textPost := f.visiblePost(t, f.community, f.author(t, "clsminorstext"), "3lclsminorstx1", "Court report on an abuse trial")
	imagePost := f.imagePost(t, pds, f.author(t, "clsminorsimage"), "3lclsminorsim1", "Beach day photos")
	f.enqueue(t, textPost, classificationT0)
	f.enqueue(t, imagePost, classificationT0)

	f.run(t, worker, classificationT0)

	assert.Equal(t, "classified", f.job(t, textPost).Status)
	assert.Equal(t, "classified", f.job(t, imagePost).Status)
	assert.Equal(t, map[string]float64{
		"sexual_explicit":   0.9,
		"sexual_suggestive": 0.9,
		"graphic_violence":  0.9,
		"hate_harassment":   0.9,
		"fraud_scam":        0.9,
		"commercial_spam":   0.07,
	}, f.result(t, textPost).Probabilities, "the text-only post is not asked sexual_minors")
	assert.Equal(t, map[string]float64{
		"sexual_explicit":   0.9,
		"sexual_suggestive": 0.9,
		"sexual_minors":     0.9,
		"graphic_violence":  0.9,
		"hate_harassment":   0.9,
		"fraud_scam":        0.9,
		"commercial_spam":   0.07,
	}, f.result(t, imagePost).Probabilities, "the image post is asked every question")
	alerts := f.scoreAlerts(t)
	require.Len(t, alerts, 1, "only the image post raises a sexual_minors alert")
	assert.Equal(t, f.resultID(t, imagePost), alerts[0].ResultID)
	assert.Equal(t, "sexual_minors", alerts[0].QuestionKey)
}

// The general worker fixture seeds only users. Scope reads the account owner.
func (f *classificationFixture) verifyAlertAuthor(t *testing.T, did, handle, endpoint string) {
	t.Helper()
	_, err := NewUserRepository(f.db).UpdateVerifiedIdentity(t.Context(), did, handle, endpoint)
	require.NoError(t, err)
}

func TestScoreAlertScope(t *testing.T) {
	f := newClassificationFixture(t, nil)
	ctx := t.Context()
	author := f.author(t, "custom")
	bridge := f.author(t, "bridge")
	aggregator := f.author(t, "aggregator")
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	f.verifyAlertAuthor(t, author, "custom.test", testkit.Endpoints().PDS.BaseURL)
	f.verifyAlertAuthor(t, aggregator, "aggregator.test", testkit.Endpoints().PDS.BaseURL)
	f.verifyAlertAuthor(t, bridge, "bridge.test", "https://pds.bridge.test")
	exec("INSERT INTO aggregators (did,display_name,record_uri,record_cid) VALUES ($1,'Test','at://aggregate','cid')", aggregator)
	trustsActor := func(handle, pds string) bool { return handle == "bridge.test" && pds == "https://pds.bridge.test" }
	f.repo.WithScoreAlertBridgeTrust(trustsActor)
	root := f.visiblePost(t, f.community, bridge, "3lscoperoot01", "Root")
	post := f.visiblePost(t, f.community, aggregator, "3lscopepost01", "Aggregator")
	comment := seedClassificationComment(t, f.db, author, "3lscopereply1", root, root, "Reply")
	bridgeComment := seedClassificationComment(t, f.db, bridge, "3lscopereply2", root, root, "Reply")
	checkPost := func(uri string, want classification.ScoreAlertScope) {
		t.Helper()
		got, err := f.repo.LoadPostSubject(ctx, uri)
		require.NoError(t, err)
		assert.Equal(t, want, got.ScoreAlertScope)
	}
	checkComment := func(uri string, want classification.ScoreAlertScope) {
		t.Helper()
		got, err := f.repo.LoadCommentSubject(ctx, uri)
		require.NoError(t, err)
		assert.Equal(t, want, got.ScoreAlertScope)
	}
	exec("UPDATE communities SET hosted_by_did='did:web:external.test' WHERE did=$1", f.community)
	checkComment(comment, classification.ScoreAlertNativeAuthor)
	checkComment(bridgeComment, classification.ScoreAlertGlobal)
	checkPost(root, classification.ScoreAlertGlobal)
	checkPost(post, classification.ScoreAlertNativeAuthor)

	exec("UPDATE communities SET hosted_by_did=$1 WHERE did=$2", classificationInstanceDID, f.community)
	checkPost(post, classification.ScoreAlertGlobal)
	exec("INSERT INTO community_hosting_records (host_did,community_did,record_uri) VALUES ($1,$2,$3)", classificationInstanceDID, f.community, "at://"+classificationInstanceDID+"/social.coves.community.hosting/"+f.community)
	checkPost(post, classification.ScoreAlertHosted)
	checkPost(root, classification.ScoreAlertHosted)
	checkComment(bridgeComment, classification.ScoreAlertHosted)
	exec("UPDATE communities SET unhosted_at=now() WHERE did=$1", f.community)
	checkPost(post, classification.ScoreAlertGlobal)
	checkComment(comment, classification.ScoreAlertGlobal)
}

func TestScopedScoreAlertPersistence(t *testing.T) {
	policy, err := classification.LoadPolicy("")
	require.NoError(t, err)
	thresholds, err := classification.ParseScoreAlerts("sexual_minors:0.3,fraud_scam:0.6:participant,hate_harassment:0.6:hosted", policy)
	require.NoError(t, err)
	for _, tc := range []struct {
		host string
		want []string
	}{
		{"did:web:external.test", []string{"sexual_minors"}},
		{classificationInstanceDID, []string{"fraud_scam", "hate_harassment", "sexual_minors"}},
	} {
		t.Run(tc.host, func(t *testing.T) {
			scores := scoreAlertProbabilities(0.4, 0.9)
			scores["hate_harassment"] = 0.8
			f := newClassificationFixture(t, cloudflaretest.Canned(scores, classificationCannedInputTokens))
			pds := &classificationImagePDS{}
			bridge := f.author(t, "bridge")
			f.verifyAlertAuthor(t, bridge, "bridge.test", "https://pds.bridge.test")
			post := f.imagePost(t, pds, bridge, "3lclsalert0001", "Alert lighthouse gulls")
			_, err := f.db.ExecContext(t.Context(), "UPDATE communities SET hosted_by_did=$1 WHERE did=$2", tc.host, f.community)
			require.NoError(t, err)
			_, err = f.db.ExecContext(t.Context(), "INSERT INTO community_hosting_records (host_did,community_did,record_uri) VALUES ($1,$2,$3)", tc.host, f.community, "at://"+tc.host+"/social.coves.community.hosting/"+f.community)
			require.NoError(t, err)
			f.enqueue(t, post, classificationT0)
			f.repo.WithScoreAlertBridgeTrust(func(handle, _ string) bool { return handle == "bridge.test" })
			worker := f.imageWorker(t, pds, nil, classification.WithScoreAlerts(thresholds, nil))
			f.run(t, worker, classificationT0)
			assert.Equal(t, "classified", f.job(t, post).Status)
			var got []string
			for _, alert := range f.scoreAlerts(t) {
				got = append(got, alert.QuestionKey)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestScopedScoreAlertPartialResult(t *testing.T) {
	policy, err := classification.LoadPolicy("")
	require.NoError(t, err)
	thresholds, err := classification.ParseScoreAlerts("sexual_minors:0.3,fraud_scam:0.6:participant,hate_harassment:0.6:hosted", policy)
	require.NoError(t, err)
	scores := scoreAlertProbabilities(0.4, 0.9)
	scores["hate_harassment"] = 0.8
	f := newClassificationFixture(t, answersInTurn([]map[string]float64{scores, nil, nil}, []int{101, 0, 0}))
	f.repo.WithScoreAlertBridgeTrust(func(handle, _ string) bool { return handle == "bridge.test" })
	pds := &classificationImagePDS{}
	post := f.seedEightImagePost(t, pds, "custompartial", 421)
	f.verifyAlertAuthor(t, "did:plc:custompartial", "custompartial.test", testkit.Endpoints().PDS.BaseURL)
	_, err = f.db.ExecContext(t.Context(), "UPDATE communities SET hosted_by_did='did:web:external.test' WHERE did=$1", f.community)
	require.NoError(t, err)
	f.enqueue(t, post, classificationT0)
	worker := f.imageWorker(t, pds, func(cfg *classification.WorkerConfig) { cfg.AttemptLimit = 2 }, classification.WithScoreAlerts(thresholds, nil))
	f.run(t, worker, classificationT0)
	require.Equal(t, "retrying", f.job(t, post).Status)
	f.run(t, worker, classificationT0.Add(time.Minute))
	require.Len(t, f.sent(t), 3)
	job := f.job(t, post)
	assert.Equal(t, "failed", job.Status)
	assert.Equal(t, 2, job.AttemptCount)
	assert.True(t, f.partialResult(t, post).Partial)
	var got []string
	for _, alert := range f.scoreAlerts(t) {
		got = append(got, alert.QuestionKey)
	}
	assert.Equal(t, []string{"fraud_scam", "sexual_minors"}, got)
}
