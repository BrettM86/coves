//go:build e2e

package e2e

import (
	"sort"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// covesProfileRecordClockSkew allows for the host and the stack's containers
// disagreeing about the time; createdAt is stamped by the AppView.
const covesProfileRecordClockSkew = 5 * time.Second

// TestCovesProfileRecordWrittenAtSignIn proves that signing in to the AppView
// gives an account created directly on the PDS its
// social.coves.actor.profile/self record, holding only $type and createdAt,
// and that a later sign-in leaves that record as it is.
//
// The record is read through the PDS, never the AppView's database, and read
// once after each sign-in rather than polled: the write happens inside the
// OAuth callback, before the login completes.
func TestCovesProfileRecordWrittenAtSignIn(t *testing.T) {
	p := newPipeline(t)
	account := p.PDS.CreateAccount(t, testkit.WithHandlePrefix("cprsign"))

	p.AppView.SignIn(t, account)
	signedIn := time.Now()

	first := account.GetRecord(t, profileCollection, "self")
	keys := make([]string, 0, len(first.Value))
	for key := range first.Value {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	require.Equal(t, []string{"$type", "createdAt"}, keys, "the sign-in profile record holds only $type and createdAt: %#v", first.Value)
	require.Equal(t, "social.coves.actor.profile", first.Value["$type"])

	createdAtText, ok := first.Value["createdAt"].(string)
	require.True(t, ok, "createdAt is a string, got %#v", first.Value["createdAt"])
	createdAt, err := time.Parse(time.RFC3339, createdAtText)
	require.NoError(t, err, "createdAt %q parses as RFC 3339", createdAtText)
	require.False(t, createdAt.After(signedIn.Add(covesProfileRecordClockSkew)),
		"createdAt %s is after the sign-in returned at %s", createdAt, signedIn)
	require.NotEmpty(t, first.CID, "the profile record has a CID")

	p.AppView.SignIn(t, account)
	second := account.GetRecord(t, profileCollection, "self")
	require.Equal(t, first.CID, second.CID, "a second sign-in must not rewrite the profile record")
}
