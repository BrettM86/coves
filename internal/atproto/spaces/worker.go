package spaces

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/url"
)

// readWorkerStatus uses the caller's pinned transport. A successful read
// establishes an archive identity, never proof of source freshness.
func readWorkerStatus(ctx context.Context, client *http.Client, root string, query url.Values, status any) error {
	const path = "/xrpc/network.bsky.jetstream.spaces.getStatus"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+path+"?"+query.Encode(), nil)
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ErrUnavailable
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil || len(data) >= limit || json.Unmarshal(data, status) != nil {
		return ErrUnavailable
	}
	return nil
}
