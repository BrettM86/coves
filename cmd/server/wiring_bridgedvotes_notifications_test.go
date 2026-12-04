package main

import (
	"testing"
	"time"

	"Coves/internal/config"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"

	"github.com/stretchr/testify/require"
)

func TestBuildBridgedVotePoller_WiresNotificationsAndBridgeTrust(t *testing.T) {
	a := &application{
		cfg: &config.Config{Instance: config.InstanceConfig{
			TrustedBridgePDSHosts: []string{"https://bridge.test"},
		}},
		credentialCipher: credentialciphertest.Fixed(),
	}
	a.buildRepositories()
	a.buildJetstreamInfrastructure()
	require.NoError(t, a.buildBridgedVotePoller())
	require.NotNil(t, a.notificationRepo)
	require.NotNil(t, a.bridgeTrust)
	require.NotNil(t, a.bridgedVotePoller)
	store := a.bridgedVotePoller.Store()
	require.IsType(t, (*postgres.BridgedVotesRepository)(nil), store)
	repo := store.(*postgres.BridgedVotesRepository)
	notificationRepo, bridgeTrust := repo.NotificationWiring()
	require.NotNil(t, notificationRepo)
	require.NotNil(t, bridgeTrust)
	require.Same(t, a.notificationRepo, notificationRepo)
	require.Same(t, a.bridgeTrust, bridgeTrust)
}

// The hosted-community bridge host is a poll destination only. It must never
// become a provenance root for record-stamped bridgedStats or for the
// notification bridge-host check, or every community this instance hosts on
// that host would be treated as a bridge community.
func TestBuildBridgedVotePoller_HostedHostIsNotBridgeTrust(t *testing.T) {
	const hostedHost = "https://bridge.test"
	a := &application{
		cfg: &config.Config{Instance: config.InstanceConfig{
			HostedCommunityVoteBridgeHost: hostedHost,
			BridgedVotePollInterval:       5 * time.Minute,
		}},
		credentialCipher: credentialciphertest.Fixed(),
	}
	a.buildRepositories()
	a.buildJetstreamInfrastructure()
	require.NoError(t, a.buildBridgedVotePoller())

	require.NotNil(t, a.bridgeTrust)
	require.False(t, a.bridgeTrust.TrustsPDS(hostedHost))
	require.False(t, a.bridgeTrust.TrustsCommunity("news.bridge.test", hostedHost))
	require.NotNil(t, a.bridgedVotePoller)
	repo, ok := a.bridgedVotePoller.Store().(*postgres.BridgedVotesRepository)
	require.True(t, ok)
	_, bridgeHosts := repo.NotificationWiring()
	require.NotNil(t, bridgeHosts)
	require.False(t, bridgeHosts.TrustsPDS(hostedHost))
}
