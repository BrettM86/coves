package pds

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"Coves/internal/atproto/oauth"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

func FetchSavesDelegation(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest) (string, error) {
	d, err := DiscoverSavesSpace(ctx, host, owner, send)
	if err != nil {
		return "", err
	}
	if d.Outcome != SavesSpaceFound {
		return "", ErrSavesDiscoveryRejected
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/xrpc/com.atproto.space.getDelegationToken?space="+url.QueryEscape(d.Space.URI), nil)
	if err != nil {
		return "", ErrSavesDiscoveryRejected
	}
	resp, err := send(req)
	if err != nil {
		if errors.Is(err, oauth.ErrRefreshRejected) {
			return "", oauth.ErrRefreshRejected
		}
		if errors.Is(err, oauth.ErrSavesResourceDenied) {
			return "", oauth.ErrSavesResourceDenied
		}
		return "", ErrSavesDiscoveryRetry
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", ErrSavesDiscoveryRetry
	}
	var result struct {
		Token string `json:"token"`
	}
	const limit = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit || json.Unmarshal(body, &result, json.RejectUnknownMembers(true)) != nil || strings.TrimSpace(result.Token) == "" || len(result.Token) > 8192 {
		return "", ErrSavesDiscoveryRejected
	}
	// Minting can challenge the grant and retry after a refresh. Verify the
	// exact personal Space again with that session before releasing the token.
	current, err := DiscoverSavesSpace(ctx, host, owner, send)
	if err != nil {
		return "", err
	}
	if current.Outcome != SavesSpaceFound || current.Space.URI != d.Space.URI {
		return "", ErrSavesDiscoveryRejected
	}
	return result.Token, nil
}
