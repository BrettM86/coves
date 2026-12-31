package pds

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"
)

func TestSavesInventoryPilotCutoff(t *testing.T) {
	listings := 0
	send := func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/xrpc/com.atproto.space.listRecords" {
			listings++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"records":[]}`))}, nil
		}
		require.Equal(t, "/xrpc/com.atproto.space.getSpace", r.URL.Path)
		require.Equal(t, 2, listings)
		return nil, fmt.Errorf("private transport details: %w", oauth.ErrSavesPilotOff)
	}
	_, err := SavesInventory(t.Context(), "https://provider.test", "did:web:owner.example", send, nil, &saves.InventoryProgress{})
	require.ErrorIs(t, err, saves.ErrScopeRetry)
	require.ErrorIs(t, err, oauth.ErrSavesPilotOff)
	require.NotContains(t, err.Error(), "private transport details")
}

func TestSavesRecoveryDefersFinalProbes(t *testing.T) {
	const owner = "did:web:owner.example"
	const cid = "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"
	expected := map[string]string{"one": cid}
	var calls []string
	send := func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.URL.Path)
		var body string
		switch r.URL.Path {
		case "/xrpc/com.atproto.space.listRecords":
			body = `{"records":[{"rkey":"one","collection":"social.coves.feed.bookmark","cid":"` + cid + `"}]}`
		case "/xrpc/com.atproto.space.getSpace":
			body = `{"space":"` + saves.SpaceURI(owner) + `","policy":{"$type":"com.atproto.personalspace.policy"}}`
		case "/xrpc/com.atproto.server.getSession":
			body = `{"did":"` + owner + `","active":true}`
		default:
			t.Fatalf("unexpected request: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	var progress saves.InventoryProgress
	// Enough time for another page but not both authenticated probes.
	ctx, cancel := context.WithTimeout(t.Context(), 18*time.Second)
	defer cancel()
	got, err := SavesInventory(ctx, "https://provider.test", owner, send, expected, &progress)
	require.ErrorIs(t, err, saves.ErrWaiting)
	require.Nil(t, got)
	require.Equal(t, []string{"/xrpc/com.atproto.space.listRecords", "/xrpc/com.atproto.space.listRecords"}, calls)
	calls = nil
	got, err = SavesInventory(t.Context(), "https://provider.test", owner, send, expected, &progress)
	require.NoError(t, err)
	require.Equal(t, []string{"/xrpc/com.atproto.space.getSpace", "/xrpc/com.atproto.server.getSession"}, calls)
	require.Equal(t, expected, got)
	require.Zero(t, progress)
}

func TestSavesRecoveryLargeInventory(t *testing.T) {
	const owner = "did:web:owner.example"
	const cid = "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"
	expected := make(map[string]string)
	for i := range 10001 {
		expected[strconv.Itoa(i)] = cid
	}
	calls := 0
	send := func(r *http.Request) (*http.Response, error) {
		body := `{"space":"` + saves.SpaceURI(owner) + `","policy":{"$type":"com.atproto.personalspace.policy"}}`
		switch r.URL.Path {
		case "/xrpc/com.atproto.server.getSession":
			body = `{"did":"` + owner + `","active":true}`
		case "/xrpc/com.atproto.space.listRecords":
			calls++
			start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
			var records []string
			for i := start; i < min(start+100, 10001); i++ {
				records = append(records, fmt.Sprintf(`{"rkey":"%d","collection":"social.coves.feed.bookmark","cid":"%s"}`, i, cid))
			}
			body = `{"records":[` + strings.Join(records, ",") + "]"
			if start < 10000 {
				body += fmt.Sprintf(`,"cursor":"%d"`, start+100)
			}
			body += "}"
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	var progress saves.InventoryProgress
	for range 10 {
		got, err := SavesInventory(t.Context(), "https://provider.test", owner, send, expected, &progress)
		if err == nil {
			require.Equal(t, expected, got)
			require.Equal(t, 202, calls)
			require.Zero(t, progress)
			return
		}
		require.ErrorIs(t, err, saves.ErrWaiting)
		require.NotZero(t, progress)
	}
	t.Fatal("inventory could not finish from its prior pages")
}
