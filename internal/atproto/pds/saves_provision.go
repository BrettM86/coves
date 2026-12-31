package pds

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/bluesky-social/indigo/atproto/syntax"

	"Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"
)

// CreateSavesSpace attempts one create. A nil error still requires an exact
// getSpace before use, including when another client won the race.
func CreateSavesSpace(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest) error {
	if _, err := syntax.ParseDID(owner.String()); err != nil {
		return ErrSavesDiscoveryRejected
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/xrpc/com.atproto.space.createSpace", strings.NewReader(oauth.SavesProvisionBody))
	if err != nil {
		return ErrSavesDiscoveryRejected
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := send(req)
	if err != nil {
		for _, known := range []error{oauth.ErrRefreshRejected, oauth.ErrSavesResourceDenied, oauth.ErrSavesNotAuthorized, saves.ErrScopeRetry} {
			if errors.Is(err, known) {
				return known
			}
		}
		return saves.ErrOutcomeUnknown
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return oauth.ErrSavesResourceDenied
	case http.StatusTooManyRequests:
		return saves.ErrScopeRetry
	case http.StatusNotImplemented:
		return saves.ErrSpacesUnsupported
	case http.StatusOK, http.StatusBadRequest, http.StatusNotFound:
	default:
		return saves.ErrOutcomeUnknown
	}
	const limit = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit {
		return saves.ErrOutcomeUnknown
	}
	strict := json.RejectUnknownMembers(true)
	if resp.StatusCode == http.StatusOK {
		var result struct {
			Space string `json:"space"`
		}
		if json.Unmarshal(body, &result, strict) != nil || result.Space == "" {
			return saves.ErrOutcomeUnknown
		}
		if result.Space != saves.SpaceURI(owner) {
			return ErrSavesDiscoveryRejected
		}
		return nil
	}
	var failure struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &failure, strict) != nil {
		return saves.ErrOutcomeUnknown
	}
	switch {
	case failure.Error == "MethodNotImplemented", failure.Error == "UnsupportedPolicy",
		failure.Error == "InvalidRequest" && failure.Message == "No service configured for com.atproto.space.createSpace":
		return saves.ErrSpacesUnsupported
	case resp.StatusCode == http.StatusBadRequest && failure.Error == "SpaceAlreadyExists":
		return nil
	default:
		return ErrSavesDiscoveryRejected
	}
}
