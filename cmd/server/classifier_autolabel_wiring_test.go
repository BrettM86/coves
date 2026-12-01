package main

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
	"unsafe"

	"Coves/internal/config"
	"Coves/internal/core/classification"
	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// autoLabelModerationFake is a moderation service that records every
// automatic label request and applies it.
type autoLabelModerationFake struct {
	moderation.Service
	mu       sync.Mutex
	requests []moderation.AutoLabelRequest
}

func (m *autoLabelModerationFake) AutoLabelContent(_ context.Context, request moderation.AutoLabelRequest) (*moderation.MutationResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, request)
	return &moderation.MutationResult{Outcome: moderation.OutcomeApplied}, nil
}

// storedResultReaderFake answers every job with one persisted result.
type storedResultReaderFake struct {
	ref classification.StoredResultRef
}

func (r storedResultReaderFake) StoredResultForJob(context.Context, int64) (classification.StoredResultRef, error) {
	return r.ref, nil
}

// unexportedField reads value's field of type fieldType, the zero Value when
// it has none. Worker and MetricsService keep their dependencies unexported,
// so the test finds them by type.
func unexportedField(value reflect.Value, fieldType reflect.Type) reflect.Value {
	for index := range value.NumField() {
		field := value.Field(index)
		if field.Type() == fieldType {
			return reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
		}
	}
	return reflect.Value{}
}

// TestBuildClassifierWorkerInstallsAutoLabeler: with
// CLASSIFIER_AUTO_LABEL_ENABLED the worker the application builds has the
// automatic labeler switched on, labelling through the moderation service at
// the persisted result's CID, and counts its failures in the counter the
// metrics service reports. With the switch off nothing reaches moderation.
func TestBuildClassifierWorkerInstallsAutoLabeler(t *testing.T) {
	for _, key := range []string{"TELEGRAM_ALERTS_ENABLED", "TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID", "TELEGRAM_TIMEOUT_SECONDS", "TELEGRAM_ALERT_REASONS"} {
		t.Setenv(key, "")
	}
	for _, test := range []struct {
		name    string
		enabled bool
	}{
		{name: "switch on", enabled: true},
		{name: "switch off", enabled: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := &application{cfg: &config.Config{Classifier: config.ClassifierConfig{
				Enabled:                  true,
				AccountID:                "acct-123",
				APIToken:                 "cf-workers-ai-token-wiring",
				TextModelID:              "@cf/cloudflare/clef-flash",
				ImageModelID:             "@cf/cloudflare/clef",
				DailyRequestCap:          5000,
				WorkerInterval:           30 * time.Second,
				Concurrency:              2,
				TextCharLimit:            8000,
				AttemptLimit:             5,
				RetryBaseDelay:           time.Minute,
				PendingDeferral:          10 * time.Minute,
				ScoreAlerts:              "sexual_minors:0.3",
				ScoreAlertAttemptLimit:   8,
				ScoreAlertRetryBaseDelay: time.Minute,
				ScoreAlertSweepInterval:  5 * time.Minute,
				AutoLabelEnabled:         test.enabled,
			}, OAuth: config.OAuthConfig{PublicURL: "https://appview.wiring.test"}}}
			require.NoError(t, a.buildClassifier())
			a.classificationAutoLabelResults = storedResultReaderFake{ref: classification.StoredResultRef{ID: 77, SubjectCID: "bafystored"}}
			moderationService := &autoLabelModerationFake{}
			a.moderationService = moderationService
			require.NoError(t, a.buildClassificationOperations())
			a.buildClassificationWorker()
			require.NotNil(t, a.classificationWorker)

			worker := reflect.ValueOf(a.classificationWorker).Elem()
			workerConfig := worker.FieldByName("cfg")
			require.True(t, workerConfig.IsValid(), "Worker has no cfg field")
			switchedOn := workerConfig.FieldByName("AutoLabelEnabled").Bool()
			labelerField := unexportedField(worker, reflect.TypeFor[classification.AutoLabeler]())
			var labeler classification.AutoLabeler
			if labelerField.IsValid() && !labelerField.IsNil() {
				labeler = labelerField.Interface().(classification.AutoLabeler)
			}

			if !test.enabled {
				assert.False(t, switchedOn && labeler != nil, "with the switch off the worker must not auto-label")
				assert.Empty(t, moderationService.requests)
				return
			}

			assert.True(t, switchedOn, "the worker's AutoLabelEnabled must follow CLASSIFIER_AUTO_LABEL_ENABLED")
			require.NotNil(t, labeler, "the worker has no automatic labeler installed")
			outcome, err := labeler.AutoLabel(context.Background(), classification.AutoLabelCandidate{
				JobID:         31,
				SubjectURI:    "at://did:plc:author/social.coves.community.post/31",
				SubjectCID:    "bafyclaimed",
				SubjectKind:   classification.SubjectKindPost,
				ModelID:       "@cf/cloudflare/clef",
				PolicyVersion: "v3",
			})
			require.NoError(t, err)
			assert.Equal(t, classification.AutoLabelApplied, outcome)
			assert.Equal(t, []moderation.AutoLabelRequest{{
				Subject:       moderation.StrongRef{URI: "at://did:plc:author/social.coves.community.post/31", CID: "bafystored"},
				ResultID:      77,
				ModelID:       "@cf/cloudflare/clef",
				PolicyVersion: "v3",
			}}, moderationService.requests, "the qualifying result must reach the application's moderation service")

			counterType := reflect.TypeFor[*classification.AutoLabelFailureCounter]()
			workerFailures := unexportedField(worker, counterType)
			require.True(t, workerFailures.IsValid() && !workerFailures.IsNil(), "the worker has no auto-label failure counter")
			metricsFailures := unexportedField(reflect.ValueOf(a.classificationMetrics).Elem(), counterType)
			require.True(t, metricsFailures.IsValid() && !metricsFailures.IsNil(), "the metrics service has no auto-label failure counter")
			assert.Equal(t, workerFailures.Pointer(), metricsFailures.Pointer(),
				"the metrics must report the failures the worker counts")
		})
	}
}
