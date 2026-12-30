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
	serverBanInput  = `{"hostname":"LEMMY.ML.","reason":"` + serverBanReason + `"}`
	serverLiftInput = `{"hostname":"lemmy.ml"}`
)

type managedServer struct {
	Hostname string
}

func TestServerBanManagementUpgrade(t *testing.T) {
	db := testkit.DB(t)
	testkit.MigrateDownTo(t, db, 133)
	const originReason = "social.coves.moderation.defs#reasonHarassment"
	const otherAuthority = "did:web:other.test"
	_, err := db.ExecContext(t.Context(), `
		WITH legacy AS (
			INSERT INTO instance_server_bans (authority_did, kind, hostname, reason) VALUES
				($1, 'pds', 'lemmy.ml', $2), ($1, 'activitypub', 'lemmy.ml', $3),
				($1, 'activitypub', 'lemmy.world', $3), ($5, 'activitypub', 'lemmy.ml', $3)
			RETURNING authority_did, kind || ':' || hostname AS subject, reason
		)
		INSERT INTO moderation_actions (id, actor_did, authority_did, scope_kind,
			subject_uri, subject_kind, action, reason, origin, created_at)
		SELECT authority_did || ':' || subject, $4, authority_did, 'instance', subject, 'server', 'ban-server', reason, 'local', NOW()
		FROM legacy`, viewerModerationInstanceDID, serverBanReason, originReason, viewerModerationAdminDID, otherAuthority)
	require.NoError(t, err)
	testkit.MigrateUpTo(t, db, 134)

	var count int
	var merged, originOnly string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*),
		max(reason) FILTER (WHERE hostname='lemmy.ml'), max(reason) FILTER (WHERE hostname='lemmy.world')
		FROM instance_server_bans WHERE authority_did=$1`, viewerModerationInstanceDID).Scan(&count, &merged, &originOnly))
	require.Equal(t, 2, count)
	require.Equal(t, serverBanReason, merged)
	require.Equal(t, originReason, originOnly)
	var otherReason string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT reason FROM instance_server_bans
		WHERE authority_did=$1 AND hostname='lemmy.ml'`, otherAuthority).Scan(&otherReason))
	require.Equal(t, originReason, otherReason)

	result := requestServerManagement(serverManagementRouter(t, db), viewerModerationAdminDID, "listAdminActions", "")
	require.Equal(t, http.StatusOK, result.Code, result.Body.String())
	type decision struct {
		Server managedServer
		Reason string
	}
	var history struct{ Actions []struct{ Action decision } }
	require.NoError(t, json.Unmarshal(result.Body.Bytes(), &history))
	var got []decision
	for _, entry := range history.Actions {
		got = append(got, entry.Action)
	}
	require.ElementsMatch(t, []decision{
		{managedServer{"lemmy.ml"}, serverBanReason},
		{managedServer{"lemmy.ml"}, originReason},
		{managedServer{"lemmy.world"}, originReason},
	}, got)
}

func TestServerBanManagementHistory(t *testing.T) {
	db := testkit.DB(t)
	router := serverManagementRouter(t, db)
	const otherAuthority = "did:web:other.test"
	fixtures.ServerBan(t, db, otherAuthority, "lemmy.ml")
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
	call("banServer", `{"hostname":"lemmy.world","reason":"`+serverBanReason+`"}`, nil)
	call("banServer", serverBanInput, nil)
	first, second := managedServer{"lemmy.world"}, managedServer{"lemmy.ml"}
	require.Equal(t, []managedServer{second, first}, active())
	call("unbanServer", serverLiftInput, nil)
	require.Equal(t, []managedServer{first}, active())
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM instance_server_bans WHERE authority_did=$1 AND hostname='lemmy.ml'", otherAuthority).Scan(&count))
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
	for i, target := range []managedServer{second, second, first} {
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
