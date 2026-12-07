//go:build integration

package adminreport

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"Coves/internal/core/adminreports"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B7: an ordinary report through the real handler, service and store keeps
// no CID. The caller's CID differs from the indexed one, the report is
// accepted, and the stored row's subject_cid is NULL.
func TestCreateReportOrdinaryStoresNoCID(t *testing.T) {
	db := testkit.DB(t)
	label := testkit.UniqueIDWithPrefix(t, "orcid")
	communityDID, err := fixtures.Community(t.Context(), db, label, "owner"+label)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`UPDATE communities SET pds_refresh_token_encrypted = $2 WHERE did = $1`, communityDID, []byte("a stored refresh token"))
	require.NoError(t, err, "the community is hosted here")
	postURI := fixtures.Post(t, db, communityDID, "did:plc:orcidauthor", "a reported post", 1, time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC))
	var indexedCID string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT cid FROM posts WHERE uri = $1`, postURI).Scan(&indexedCID))
	require.NotEqual(t, ordinaryCallerCID, indexedCID, "the caller's CID differs from the indexed one")

	repo := postgres.NewAdminReportRepository(db, fixtures.ModerationOutcomeGates(t))
	reader, ok := repo.(adminreports.ReportableSubjectReader)
	require.True(t, ok, "the admin report repository is the reportable subject reader")
	handler := NewCreateReportHandler(adminreports.NewService(repo, adminreports.WithReportableSubjectReader(reader)))

	encoded, err := json.Marshal(map[string]any{
		"reasonType": "com.atproto.moderation.defs#reasonSpam",
		"subject":    map[string]any{"$type": strongRefType, "uri": postURI, "cid": ordinaryCallerCID},
	})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, createReportPath, bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	request = setTestUserDID(request, ordinaryReporterDID)
	response := httptest.NewRecorder()
	handler.HandleCreateReport(response, request)

	require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
	var storedCIDs []sql.NullString
	rows, err := db.QueryContext(t.Context(), `SELECT subject_cid FROM admin_reports WHERE target_uri = $1`, postURI)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var cid sql.NullString
		require.NoError(t, rows.Scan(&cid))
		storedCIDs = append(storedCIDs, cid)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []sql.NullString{{}}, storedCIDs, "one report stored, with no subject CID")
}
