package classificationadmin_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"Coves/internal/api/handlers/classificationadmin"
	"Coves/internal/core/classification"
	"Coves/internal/validation"

	"github.com/bluesky-social/indigo/atproto/atdata"
	"github.com/bluesky-social/indigo/atproto/lexicon"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const metricsNSID = "social.coves.moderation.getClassificationMetrics"

// metricsServiceFake answers with the configured metrics or error.
type metricsServiceFake struct {
	metrics classification.Metrics
	err     error
}

func (service *metricsServiceFake) Metrics(context.Context) (classification.Metrics, error) {
	return service.metrics, service.err
}

func metricsRequest() *http.Request {
	return adminRequest(http.MethodGet, "/xrpc/"+metricsNSID, nil)
}

type wireJobCounts struct {
	Queued           int64 `json:"queued"`
	Deferred         int64 `json:"deferred"`
	Retrying         int64 `json:"retrying"`
	Sent             int64 `json:"sent"`
	Failed           int64 `json:"failed"`
	ClosedSuperseded int64 `json:"closedSuperseded"`
	ClosedNotVisible int64 `json:"closedNotVisible"`
	ClosedTooOld     int64 `json:"closedTooOld"`
	// WaitingStaleEvaluation and ClosedStaleEvaluation are the stale-evaluation
	// work: jobs waiting under an earlier evaluation, and jobs the sweep closed.
	WaitingStaleEvaluation int64 `json:"waitingStaleEvaluation"`
	ClosedStaleEvaluation  int64 `json:"closedStaleEvaluation"`
}

type wireUsageDay struct {
	ModelID     string `json:"modelId"`
	Day         string `json:"day"`
	Requests    int64  `json:"requests"`
	InputTokens int64  `json:"inputTokens"`
}

type wireMetrics struct {
	Jobs                   wireJobCounts  `json:"jobs"`
	Usage                  []wireUsageDay `json:"usage"`
	WorkerLagSeconds       int64          `json:"workerLagSeconds"`
	UndeliveredFlagEvents  int64          `json:"undeliveredFlagEvents"`
	UndeliveredScoreAlerts int64          `json:"undeliveredScoreAlerts"`
	AuthPausedUntil        *string        `json:"authPausedUntil"`
}

// TestMetricsHandlerOutput answers the service's metrics field for field,
// the worker lag in whole seconds, and a body that validates against the
// lexicon output (B13).
func TestMetricsHandlerOutput(t *testing.T) {
	service := &metricsServiceFake{metrics: classification.Metrics{
		Jobs: classification.JobCounts{
			Queued: 1, Deferred: 2, Retrying: 3, Sent: 4, Failed: 5, ClosedSuperseded: 6, ClosedNotVisible: 7,
			ClosedTooOld: 8, WaitingStaleEvaluation: 9, ClosedStaleEvaluation: 12,
		},
		Usage: []classification.UsageDay{
			{ModelID: "@cf/cloudflare/clef-flash", Day: "2026-11-12", Requests: 10, InputTokens: 1000},
			{ModelID: "@cf/cloudflare/clef", Day: "2026-11-11", Requests: 3, InputTokens: 300},
		},
		WorkerLag:              95 * time.Second,
		UndeliveredFlagEvents:  11,
		UndeliveredScoreAlerts: 13,
	}}

	response := serve(classificationadmin.NewMetricsHandler(service), metricsRequest())

	require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
	var output wireMetrics
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &output), "body: %q", response.Body.String())
	assert.Equal(t, wireMetrics{
		Jobs: wireJobCounts{
			Queued: 1, Deferred: 2, Retrying: 3, Sent: 4, Failed: 5, ClosedSuperseded: 6, ClosedNotVisible: 7, ClosedTooOld: 8,
			WaitingStaleEvaluation: 9, ClosedStaleEvaluation: 12,
		},
		Usage: []wireUsageDay{
			{ModelID: "@cf/cloudflare/clef-flash", Day: "2026-11-12", Requests: 10, InputTokens: 1000},
			{ModelID: "@cf/cloudflare/clef", Day: "2026-11-11", Requests: 3, InputTokens: 300},
		},
		WorkerLagSeconds:       95,
		UndeliveredFlagEvents:  11,
		UndeliveredScoreAlerts: 13,
	}, output)

	requireLexiconOutput(t, response, metricsNSID)
}

// TestMetricsLexiconRequiresJobCounts: the lexicon's job counts require
// closedTooOld (A5), waitingStaleEvaluation and closedStaleEvaluation, so an
// output missing any one of them does not validate.
func TestMetricsLexiconRequiresJobCounts(t *testing.T) {
	catalog := lexicon.NewBaseCatalog()
	require.NoError(t, catalog.LoadDirectory("../../../atproto/lexicon"))
	body := func(jobs string) map[string]any {
		decoded, err := atdata.UnmarshalJSON([]byte(`{"jobs":` + jobs + `,"usage":[],"workerLagSeconds":0,` +
			`"undeliveredFlagEvents":0,"undeliveredScoreAlerts":0}`))
		require.NoError(t, err)
		return decoded
	}

	assert.NoError(t, validation.ValidateData(catalog, body(`{"queued":0,"deferred":0,"retrying":0,"sent":0,`+
		`"failed":0,"closedSuperseded":0,"closedNotVisible":0,"closedTooOld":3,`+
		`"waitingStaleEvaluation":4,"closedStaleEvaluation":5}`), metricsNSID+"#output", 0),
		"an output with every job count validates")

	for _, missing := range []struct {
		field string
		jobs  string
	}{
		{"closedTooOld", `{"queued":0,"deferred":0,"retrying":0,"sent":0,"failed":0,"closedSuperseded":0,` +
			`"closedNotVisible":0,"waitingStaleEvaluation":4,"closedStaleEvaluation":5}`},
		{"waitingStaleEvaluation", `{"queued":0,"deferred":0,"retrying":0,"sent":0,"failed":0,"closedSuperseded":0,` +
			`"closedNotVisible":0,"closedTooOld":3,"closedStaleEvaluation":5}`},
		{"closedStaleEvaluation", `{"queued":0,"deferred":0,"retrying":0,"sent":0,"failed":0,"closedSuperseded":0,` +
			`"closedNotVisible":0,"closedTooOld":3,"waitingStaleEvaluation":4}`},
	} {
		t.Run("without "+missing.field, func(t *testing.T) {
			assert.Error(t, validation.ValidateData(catalog, body(missing.jobs), metricsNSID+"#output", 0),
				"an output without %s must not validate", missing.field)
		})
	}
}

// TestMetricsHandlerReportsTheProviderAuthPause answers authPausedUntil as a
// datetime while the worker is paused on a provider auth failure, and leaves
// it out otherwise.
func TestMetricsHandlerReportsTheProviderAuthPause(t *testing.T) {
	pausedUntil := time.Date(2026, 11, 14, 12, 5, 0, 0, time.UTC)
	service := &metricsServiceFake{metrics: classification.Metrics{AuthPausedUntil: &pausedUntil}}

	response := serve(classificationadmin.NewMetricsHandler(service), metricsRequest())

	require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
	var output wireMetrics
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &output))
	if assert.NotNil(t, output.AuthPausedUntil) {
		parsed, err := time.Parse(time.RFC3339Nano, *output.AuthPausedUntil)
		require.NoError(t, err)
		assert.True(t, pausedUntil.Equal(parsed), "authPausedUntil %s", *output.AuthPausedUntil)
	}
	requireLexiconOutput(t, response, metricsNSID)

	unpaused := serve(classificationadmin.NewMetricsHandler(&metricsServiceFake{}), metricsRequest())
	assert.NotContains(t, unpaused.Body.String(), "authPausedUntil", "no pause, no field")
}

// TestMetricsHandlerAnswersServiceErrorWith500 answers a service error with
// 500 InternalServerError and none of the error's text (B13).
func TestMetricsHandlerAnswersServiceErrorWith500(t *testing.T) {
	service := &metricsServiceFake{err: errors.New("metrics store unavailable")}

	response := serve(classificationadmin.NewMetricsHandler(service), metricsRequest())

	assert.Equal(t, http.StatusInternalServerError, response.Code)
	var body map[string]any
	if assert.NoError(t, json.Unmarshal(response.Body.Bytes(), &body), "XRPC error must be a JSON body: %q", response.Body.String()) {
		assert.Equal(t, "InternalServerError", body["error"])
		assert.NotContains(t, body["message"], "metrics store unavailable", "an internal error's detail stays out of the response")
	}
}

// TestMetricsHandlerReportsAutoLabels answers the automatic labels applied
// and failed from the service's metrics as autoLabels.
func TestMetricsHandlerReportsAutoLabels(t *testing.T) {
	service := &metricsServiceFake{metrics: classification.Metrics{AutoLabelsApplied: 5, AutoLabelsFailed: 2}}

	response := serve(classificationadmin.NewMetricsHandler(service), metricsRequest())

	require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
	var output struct {
		AutoLabels *struct {
			Applied int64 `json:"applied"`
			Failed  int64 `json:"failed"`
		} `json:"autoLabels"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &output), "body: %q", response.Body.String())
	require.NotNil(t, output.AutoLabels, "body has no autoLabels: %s", response.Body.String())
	assert.EqualValues(t, 5, output.AutoLabels.Applied)
	assert.EqualValues(t, 2, output.AutoLabels.Failed)
}
