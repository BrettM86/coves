package oauth_test

import (
	"errors"
	"testing"

	"Coves/internal/atproto/oauth"
)

func TestWithdrawalReconnectClassification(t *testing.T) {
	paused := errors.Join(oauth.ErrSavesReconnect, errors.New("lookup failed"))
	if !errors.Is(paused, oauth.ErrSavesReconnect) || !errors.Is(paused, oauth.ErrSavesNotAuthorized) {
		t.Fatal("a paused viewer must be distinguishable but still unauthorized")
	}
	if errors.Is(oauth.ErrSavesNotAuthorized, oauth.ErrSavesReconnect) {
		t.Fatal("disconnected viewers must not be classified as paused")
	}
}
