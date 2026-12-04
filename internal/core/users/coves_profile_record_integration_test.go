//go:build integration

package users_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// profileRecordPDSAnswer is one canned XRPC answer.
type profileRecordPDSAnswer struct {
	status int
	body   string
}

// startProfileRecordPDS answers createRecord and getRecord with the given
// canned answers and fails the test on any other request.
func startProfileRecordPDS(t *testing.T, create, get profileRecordPDSAnswer) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var answer profileRecordPDSAnswer
		switch r.URL.Path {
		case "/xrpc/com.atproto.repo.createRecord":
			answer = create
		case "/xrpc/com.atproto.repo.getRecord":
			answer = get
		default:
			t.Errorf("unexpected PDS request %s", r.URL.Path)
			answer = profileRecordPDSAnswer{status: http.StatusNotFound, body: `{"error":"MethodNotImplemented"}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(answer.status)
		_, _ = w.Write([]byte(answer.body))
	}))
	t.Cleanup(server.Close)
	return server
}

func profileRecordXRPCError(status int, name, message string) profileRecordPDSAnswer {
	return profileRecordPDSAnswer{status: status, body: fmt.Sprintf(`{"error":%q,"message":%q}`, name, message)}
}

// TestEnsureAtSignIn_MarksSeenWithRealRepository drives the real
// CovesProfileRecords over the real postgres repository and a real pds client
// against a fake PDS, and reads users.coves_profile_record_seen_at back.
func TestEnsureAtSignIn_MarksSeenWithRealRepository(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		create     profileRecordPDSAnswer
		get        profileRecordPDSAnswer
		wantMarked bool
	}{
		{
			name:       "create answers 409 Conflict and the read fails",
			create:     profileRecordXRPCError(http.StatusConflict, "Conflict", "Record already exists"),
			get:        profileRecordXRPCError(http.StatusInternalServerError, "InternalServerError", "read unavailable"),
			wantMarked: false,
		},
		{
			name:   "create answers 409 Conflict and the record is there",
			create: profileRecordXRPCError(http.StatusConflict, "Conflict", "Record already exists"),
			get: profileRecordPDSAnswer{status: http.StatusOK, body: `{"uri":"at://did:plc:x/social.coves.actor.profile/self","cid":"bafyreiexistingprofile",` +
				`"value":{"$type":"social.coves.actor.profile","createdAt":"2025-02-03T04:05:06Z"}}`},
			wantMarked: true,
		},
		{
			name:       "create answers 400 InvalidSwap and the read fails",
			create:     profileRecordXRPCError(http.StatusBadRequest, "InvalidSwap", "Record already exists"),
			get:        profileRecordXRPCError(http.StatusInternalServerError, "InternalServerError", "read unavailable"),
			wantMarked: true,
		},
		{
			name:       "create answers 500 and the record is absent",
			create:     profileRecordXRPCError(http.StatusInternalServerError, "InternalServerError", "create unavailable"),
			get:        profileRecordXRPCError(http.StatusNotFound, "RecordNotFound", "Could not locate record"),
			wantMarked: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			ctx := context.Background()

			label := testkit.UniqueIDWithPrefix(t, "cpr")
			did := "did:plc:" + label
			_, err := db.ExecContext(ctx, `INSERT INTO users (did, handle, pds_url, created_at, index_source)
				VALUES ($1, $2, 'https://pds.profile-record.test', $3, 'account')`,
				did, label+".profile-record.test", time.Date(2025, time.February, 3, 4, 5, 6, 0, time.UTC))
			require.NoError(t, err, "seeding the users row")

			fakePDS := startProfileRecordPDS(t, tc.create, tc.get)
			repo, ok := postgres.NewUserRepository(db).(users.CovesProfileRecordRepository)
			require.True(t, ok, "the postgres user repository implements users.CovesProfileRecordRepository")
			factory := func(_ context.Context, factoryDID, sessionID string) (users.CovesProfileRecordSessionClient, error) {
				assert.Equal(t, did, factoryDID, "factory DID")
				assert.Equal(t, "sess-integration", sessionID, "factory session ID")
				client, err := pds.NewFromAccessToken(fakePDS.URL, factoryDID, "integration-access", pds.WithPrivateHostsAllowed())
				if err != nil {
					return nil, err
				}
				sessionClient, ok := client.(users.CovesProfileRecordSessionClient)
				if !ok {
					return nil, fmt.Errorf("pds client does not provide the guarded delete")
				}
				return sessionClient, nil
			}

			users.NewCovesProfileRecords(repo, factory).EnsureAtSignIn(ctx, did, "sess-integration")

			var seen sql.NullTime
			require.NoError(t, db.QueryRowContext(ctx, `SELECT coves_profile_record_seen_at FROM users WHERE did = $1`, did).Scan(&seen))
			assert.Equal(t, tc.wantMarked, seen.Valid, "coves_profile_record_seen_at set (got %v)", seen)
		})
	}
}
