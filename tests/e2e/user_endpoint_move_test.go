//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/identity"
	"Coves/internal/atproto/jetstream"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"
)

// Replay a real frame after a PLC change. A private clone lets us hold the
// delivery until the move and inspect the route, which getProfile omits.
func TestUserEndpointMoveThroughPLC(t *testing.T) {
	endpoints := testkit.Endpoints()
	pds := testkit.NewPDS(t)
	account := pds.CreateAccount(t, testkit.WithHandlePrefix("move"))
	ctx, cancel := context.WithTimeout(t.Context(), contractBudget)
	defer cancel()
	host, err := url.Parse(pds.URL())
	require.NoError(t, err)
	config := identity.DefaultConfig(identity.WithPrivateHostsAllowed(), identity.WithWellKnownHosts(map[string]string{"." + pds.Endpoint.HandleDomain: host.Host}))
	config.PLCURL = endpoints.PLC.BaseURL
	fresh := identity.NewUncachedResolver(config)
	db := testkit.DB(t)
	cache := identity.NewResolver(db, config)
	service := users.NewUserService(postgres.NewUserRepository(db), cache, pds.URL(), nil, "", users.WithUncachedIdentityResolver(fresh))
	require.NoError(t, service.IndexUser(ctx, account.DID, "", ""))
	before, err := service.GetUserByDID(ctx, account.DID)
	require.NoError(t, err)
	feed := testkit.NewFirehose(t)
	client := account.XRPC()
	newHandle := pds.Endpoint.Handle(testkit.UniqueIDWithPrefix(t, "moving"))
	require.NoError(t, client.Procedure(ctx, "com.atproto.identity.updateHandle", map[string]string{"handle": newHandle}, nil))
	frame := feed.Await(t, contractBudget, func(event *testkit.Event) bool {
		return event.DID == account.DID && event.Identity != nil && event.Identity.Handle == newHandle
	})
	var event jetstream.JetstreamEvent
	require.NoError(t, frame.Into(&event))

	// Sign through the account's own PDS. Publish directly to the configured
	// PLC: the old PDS is not the destination of this operation. The old
	// handle no longer resolves, so this cannot pass via a verified rename.
	mail := testkit.NewMailbox(endpoints.MailCatcher.BaseURL)
	require.NoError(t, client.Procedure(ctx, "com.atproto.identity.requestPlcOperationSignature", nil, nil))
	destination := testkit.NewFederatedPDS(t).URL()
	require.NotEqual(t, before.PDSURL, destination)
	var signed struct {
		Operation json.RawMessage `json:"operation"`
	}
	require.NoError(t, client.Procedure(ctx, "com.atproto.identity.signPlcOperation", map[string]any{
		"token":       mail.AwaitCode(t, account.Email),
		"alsoKnownAs": []string{"at://" + account.Handle},
		"services":    map[string]any{"atproto_pds": map[string]string{"type": "AtprotoPersonalDataServer", "endpoint": destination}},
	}, &signed))
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.PLC.BaseURL+"/"+url.PathEscape(account.DID), bytes.NewReader(signed.Operation))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, 2, response.StatusCode/100, "PLC status %d", response.StatusCode)
	doc, err := fresh.ResolveDeclaredIdentity(ctx, account.DID)
	require.NoError(t, err)
	require.Equal(t, destination, doc.PDSURL)
	consumer := jetstream.NewUserEventConsumer(service, cache, jetstream.WithUserUncachedIdentityResolver(fresh), jetstream.WithUserIdentityRefreshLock(jetstream.NewPostgresIdentityRefreshLock(db, jetstream.IdentityRefreshLockWaitTimeout)))
	require.ErrorIs(t, consumer.HandleEvent(ctx, &event), jetstream.ErrUnresolvedReference)
	after, err := service.GetUserByDID(ctx, account.DID)
	require.NoError(t, err)
	require.Equal(t, account.DID, after.DID)
	require.Equal(t, destination, after.PDSURL)
	require.Equal(t, before.Handle, after.Handle)
}
