//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

const (
	serverBanInput  = `{"kind":"pds","hostname":"LEMMY.ML.","reason":"` + serverBanReason + `"}`
	serverLiftInput = `{"kind":"pds","hostname":"lemmy.ml"}`
)

type managedServer struct {
	Kind     string
	Hostname string
}

func TestServerBanManagementHistory(t *testing.T) {
	db := testkit.DB(t)
	router := serverManagementRouter(t, db)
	const otherAuthority = "did:web:other.test"
	fixtures.ServerBan(t, db, otherAuthority, "pds", "lemmy.ml")
	call := func(method, body string, output any) {
		t.Helper()
		result := requestServerManagement(router, viewerModerationAdminDID, method, body)
		require.Equal(t, http.StatusOK, result.Code, result.Body.String())
		if output != nil {
			require.NoError(t, json.Unmarshal(result.Body.Bytes(), output))
		}
	}
	active := func() []managedServer {
		t.Helper()
		var result struct{ Bans []managedServer }
		call("listServerBans", "", &result)
		return result.Bans
	}
	require.Empty(t, active())
	call("banServer", serverBanInput, nil)
	call("banServer", `{"kind":"activitypub","hostname":"lemmy.ml","reason":"`+serverBanReason+`"}`, nil)
	pds, origin := managedServer{"pds", "lemmy.ml"}, managedServer{"activitypub", "lemmy.ml"}
	require.ElementsMatch(t, []managedServer{origin, pds}, active())
	call("unbanServer", serverLiftInput, nil)
	require.Equal(t, []managedServer{origin}, active())
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM instance_server_bans WHERE authority_did=$1 AND kind='pds' AND hostname='lemmy.ml'", otherAuthority).Scan(&count))
	require.Equal(t, 1, count)

	var history struct {
		Actions []struct {
			ActorDID string
			Action   struct {
				AuthorityDID string
				Scope        struct{ Kind string }
				Action       string
				Server       managedServer
				Reason       string
			}
		}
	}
	call("listAdminActions", "", &history)
	require.Len(t, history.Actions, 3)
	for i, target := range []managedServer{pds, origin, pds} {
		entry := history.Actions[i]
		require.Equal(t, viewerModerationAdminDID, entry.ActorDID)
		require.Equal(t, viewerModerationInstanceDID, entry.Action.AuthorityDID)
		require.Equal(t, "instance", entry.Action.Scope.Kind)
		require.Equal(t, target, entry.Action.Server)
		if i == 0 {
			require.Equal(t, "unban-server", entry.Action.Action)
		} else {
			require.Equal(t, "ban-server", entry.Action.Action)
			require.Equal(t, serverBanReason, entry.Action.Reason)
		}
	}
	public := requestServerManagement(router, "", "listActions", "")
	require.Equal(t, http.StatusOK, public.Code, public.Body.String())
	var published struct{ Actions []json.RawMessage }
	require.NoError(t, json.Unmarshal(public.Body.Bytes(), &published))
	require.Empty(t, published.Actions)
}

func TestServerBanManagementAuditFailure(t *testing.T) {
	for _, tc := range []struct {
		method, body string
		expected     int
	}{
		{"banServer", serverBanInput, 0},
		{"unbanServer", serverLiftInput, 1},
	} {
		t.Run(tc.method, func(t *testing.T) {
			db := testkit.DB(t)
			router := serverManagementRouter(t, db)
			if tc.method == "unbanServer" {
				applied := requestServerManagement(router, viewerModerationAdminDID, "banServer", serverBanInput)
				require.Equal(t, http.StatusOK, applied.Code, applied.Body.String())
			}
			_, err := db.ExecContext(t.Context(), `ALTER TABLE moderation_actions ADD CONSTRAINT refuse_audit CHECK (false) NOT VALID`)
			require.NoError(t, err)

			result := requestServerManagement(router, viewerModerationAdminDID, tc.method, tc.body)
			require.GreaterOrEqual(t, result.Code, http.StatusInternalServerError, result.Body.String())
			var count int
			require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM instance_server_bans").Scan(&count))
			require.Equal(t, tc.expected, count, "no change can outlive a failed audit entry")
		})
	}
}
