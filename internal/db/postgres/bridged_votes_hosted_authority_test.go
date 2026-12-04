package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestBridgedVotesRepository_SelectHostedCandidatesRequiresInstanceAuthority
// pins the fail-closed guard: without an instance DID, instance community
// removals and instance account restrictions match nothing, so hosted
// candidate selection must refuse to run rather than poll hidden content. The
// guard returns before the database is touched, so a nil *sql.DB suffices.
func TestBridgedVotesRepository_SelectHostedCandidatesRequiresInstanceAuthority(t *testing.T) {
	repo := NewBridgedVotesRepository(nil)

	var uris []string
	var err error
	require.NotPanics(t, func() {
		uris, err = repo.SelectHostedCandidates(context.Background(), 24*time.Hour, 50)
	})
	require.Error(t, err)
	require.Empty(t, uris)
}
