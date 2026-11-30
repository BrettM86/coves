//go:build integration

package main

import (
	"database/sql"
	"testing"
	"time"

	"Coves/internal/config"
	"Coves/internal/core/classification"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuildClassifierAppliesTheConfiguredAgeLimit: the classification
// repository buildClassifier wires from config.Load applies the text-only age
// limit, 7 days by default, so a bridged author's old text post's create is
// recorded closed too_old; with CLASSIFIER_TEXT_MAX_AGE_DAYS=0 the same create is queued
// (A2/A5 fold 5). It applies CLASSIFIER_IMAGE_MAX_AGE_DAYS to a post with
// images (T4).
func TestBuildClassifierAppliesTheConfiguredAgeLimit(t *testing.T) {
	cases := []struct {
		name        string
		textMaxAge  string
		imageMaxAge string
		hasImages   bool
		wantStatus  string
		wantReason  sql.NullString
		subjectRkey string
	}{
		{
			"default limit", "", "", false, classification.StatusClosed,
			sql.NullString{String: classification.CloseReasonTooOld, Valid: true},
			"agewiringdefault",
		},
		{"limit disabled", "0", "", false, classification.StatusQueued, sql.NullString{}, "agewiringdisabled"},
		{"default image limit", "", "", true, classification.StatusQueued, sql.NullString{}, "agewiringimagedefault"},
		{
			"image limit set", "", "7", true, classification.StatusClosed,
			sql.NullString{String: classification.CloseReasonTooOld, Valid: true},
			"agewiringimagelimit",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config.ClearEnvForTest(t)
			t.Setenv("IS_DEV_ENV", "true")
			t.Setenv("DATABASE_URL", "postgres://unused.invalid/unused")
			t.Setenv("CLASSIFIER_ENABLED", "true")
			t.Setenv("CLOUDFLARE_ACCOUNT_ID", "acct-age-wiring")
			t.Setenv("CLOUDFLARE_WORKERS_AI_API_TOKEN", "cf-workers-ai-token-age-wiring")
			t.Setenv("CLASSIFIER_TEXT_MAX_AGE_DAYS", tc.textMaxAge)
			t.Setenv("CLASSIFIER_IMAGE_MAX_AGE_DAYS", tc.imageMaxAge)
			for _, key := range []string{"TELEGRAM_ALERTS_ENABLED", "TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID", "TELEGRAM_TIMEOUT_SECONDS", "TELEGRAM_ALERT_REASONS"} {
				t.Setenv(key, "")
			}
			cfg, err := config.Load()
			require.NoError(t, err)

			db := testkit.DB(t)
			a := &application{cfg: cfg, db: db}
			require.NoError(t, a.buildClassifier())
			require.NotNil(t, a.classificationRepo)

			uri := "at://did:plc:agewiringauthor/social.coves.community.post/" + tc.subjectRkey
			tx, err := db.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			require.NoError(t, a.classificationRepo.EnqueueInTx(t.Context(), tx, classification.NewJob{
				SubjectURI:   uri,
				SubjectKind:  classification.SubjectKindPost,
				RecordCID:    "bafyagewiring",
				AuthorDID:    "did:plc:agewiringauthor",
				CommunityDID: "did:plc:agewiringcommunity",
				Evaluation:   a.classificationEvaluation,
				CreatedAt:    time.Date(2020, 6, 1, 0, 0, 0, 0, time.UTC),
				HasImages:    tc.hasImages,
				Bridged:      true,
			}, true))
			require.NoError(t, tx.Commit())

			var status string
			var reason sql.NullString
			require.NoError(t, db.QueryRowContext(t.Context(),
				`SELECT status, close_reason FROM classification_jobs WHERE subject_uri = $1`, uri).Scan(&status, &reason))
			assert.Equal(t, tc.wantStatus, status)
			assert.Equal(t, tc.wantReason, reason)
		})
	}
}
