//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

func TestServerBanManagementRepeatedRequests(t *testing.T) {
	db := testkit.DB(t)
	router := serverManagementRouter(t, db)
	mutate := func(method, body, outcome string) {
		t.Helper()
		result := requestServerManagement(router, viewerModerationAdminDID, method, body)
		require.Equal(t, http.StatusOK, result.Code, result.Body.String())
		var mutation struct{ Outcome string }
		require.NoError(t, json.Unmarshal(result.Body.Bytes(), &mutation))
		require.Equal(t, outcome, mutation.Outcome)
	}

	mutate("banServer", serverBanInput, "applied")
	mutate("banServer", `{"hostname":"lemmy.ml","reason":"social.coves.moderation.defs#reasonHarassment"}`, "unchanged")
	var reason string
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT reason FROM instance_server_bans
		WHERE authority_did=$1 AND hostname='lemmy.ml'`,
		viewerModerationInstanceDID).Scan(&reason))
	require.Equal(t, serverBanReason, reason)
	mutate("unbanServer", serverLiftInput, "applied")
	mutate("unbanServer", serverLiftInput, "unchanged")
	var subjects int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM moderation_actions
		WHERE authority_did=$1 AND subject_kind='server' AND subject_uri='server:lemmy.ml'`, viewerModerationInstanceDID).Scan(&subjects))
	require.Equal(t, 2, subjects)

	// A second authority logged a ban for the same server in this database.
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO moderation_actions (id, actor_did, authority_did, scope_kind,
			subject_uri, subject_kind, action, reason, origin, created_at)
		VALUES ('elsewhere', 'did:plc:elsewhere', 'did:web:other.test', 'instance',
			'server:lemmy.ml', 'server', 'ban-server', $1, 'local', NOW())`, serverBanReason)
	require.NoError(t, err)

	result := requestServerManagement(router, viewerModerationAdminDID, "listAdminActions", "")
	require.Equal(t, http.StatusOK, result.Code, result.Body.String())
	var history struct {
		Actions []struct {
			PrivateSubject json.RawMessage
			Action         struct {
				Subject      json.RawMessage
				Server       managedServer
				AuthorityDID string
				Action       string
			}
		}
	}
	require.NoError(t, json.Unmarshal(result.Body.Bytes(), &history))
	require.Len(t, history.Actions, 2)
	for i, action := range []string{"unban-server", "ban-server"} {
		entry := history.Actions[i]
		require.Equal(t, action, entry.Action.Action)
		require.Equal(t, viewerModerationInstanceDID, entry.Action.AuthorityDID)
		require.Equal(t, managedServer{"lemmy.ml"}, entry.Action.Server)
		require.Nil(t, entry.Action.Subject)
		require.Nil(t, entry.PrivateSubject)
	}
}
