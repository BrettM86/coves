package pds

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/bluesky-social/indigo/atproto/syntax"

	covesoauth "Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"
)

// SavesDiscoveryOutcome is what one authenticated getSpace established.
type SavesDiscoveryOutcome string

const (
	SavesSpaceFound        SavesDiscoveryOutcome = "found"
	SavesSpaceAbsent       SavesDiscoveryOutcome = "absent"
	SavesSpacesUnsupported SavesDiscoveryOutcome = "unsupported"
)

var (
	// ErrSavesDiscoveryRetry is a temporary provider failure.
	ErrSavesDiscoveryRetry = errors.New("saves Space discovery temporarily unavailable")
	// ErrSavesDiscoveryRejected is any answer that verifies neither the
	// owner's Space nor its absence.
	ErrSavesDiscoveryRejected = errors.New("saves Space discovery rejected")
)

// SavesSpace is the owner's verified personal saves Space.
type SavesSpace struct {
	URI         string
	Authority   syntax.DID
	Writers     []syntax.DID
	Collections []string
}

// SavesDiscovery is the result of one discovery.
type SavesDiscovery struct {
	Outcome SavesDiscoveryOutcome
	Space   SavesSpace
}

// DiscoverSavesSpace reads the owner's personal saves Space from host
// through send, the owner's private grant.
func DiscoverSavesSpace(ctx context.Context, host string, owner syntax.DID, send covesoauth.SavesResourceRequest) (SavesDiscovery, error) {
	if _, err := syntax.ParseDID(owner.String()); err != nil {
		return SavesDiscovery{}, ErrSavesDiscoveryRejected
	}
	uri := saves.SpaceURI(owner)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/xrpc/com.atproto.space.getSpace?space="+url.QueryEscape(uri), nil)
	if err != nil {
		return SavesDiscovery{}, ErrSavesDiscoveryRejected
	}
	resp, err := send(req)
	if err != nil {
		if errors.Is(err, covesoauth.ErrRefreshRejected) {
			return SavesDiscovery{}, errors.Join(ErrSavesDiscoveryRejected, covesoauth.ErrRefreshRejected)
		}
		if errors.Is(err, covesoauth.ErrSavesResourceDenied) {
			return SavesDiscovery{}, errors.Join(ErrSavesDiscoveryRejected, covesoauth.ErrSavesResourceDenied)
		}
		if errors.Is(err, covesoauth.ErrSavesPilotOff) {
			return SavesDiscovery{}, covesoauth.ErrSavesPilotOff
		}
		if errors.Is(err, saves.ErrScopeRetry) {
			return SavesDiscovery{}, saves.ErrScopeRetry
		}
		if errors.Is(err, covesoauth.ErrSavesNotAuthorized) {
			return SavesDiscovery{}, ErrSavesDiscoveryRejected
		}
		return SavesDiscovery{}, ErrSavesDiscoveryRetry
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusBadRequest, http.StatusNotFound:
	case http.StatusNotImplemented:
		return SavesDiscovery{Outcome: SavesSpacesUnsupported}, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return SavesDiscovery{}, errors.Join(ErrSavesDiscoveryRejected, covesoauth.ErrSavesResourceDenied)
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return SavesDiscovery{}, ErrSavesDiscoveryRetry
	default:
		if resp.StatusCode >= 500 {
			return SavesDiscovery{}, ErrSavesDiscoveryRetry
		}
		return SavesDiscovery{}, ErrSavesDiscoveryRejected
	}
	const limit = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return SavesDiscovery{}, ErrSavesDiscoveryRetry
	}
	if len(body) > limit {
		return SavesDiscovery{}, ErrSavesDiscoveryRejected
	}
	// Reject duplicate names, case aliases and mixed success/error evidence.
	strict := json.RejectUnknownMembers(true)
	if resp.StatusCode != http.StatusOK {
		var result struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &result, strict) != nil {
			return SavesDiscovery{}, ErrSavesDiscoveryRejected
		}
		switch {
		case result.Error == "MethodNotImplemented":
			return SavesDiscovery{Outcome: SavesSpacesUnsupported}, nil
		case resp.StatusCode != http.StatusBadRequest:
			return SavesDiscovery{}, ErrSavesDiscoveryRejected
		case result.Error == "SpaceNotFound":
			return SavesDiscovery{Outcome: SavesSpaceAbsent}, nil
		case result.Error == "InvalidRequest" && result.Message == "No service configured for com.atproto.space.getSpace":
			return SavesDiscovery{Outcome: SavesSpacesUnsupported}, nil
		default:
			return SavesDiscovery{}, ErrSavesDiscoveryRejected
		}
	}
	var result struct {
		Space  string `json:"space"`
		Policy struct {
			Type string `json:"$type"`
		} `json:"policy"`
	}
	if json.Unmarshal(body, &result, strict) != nil || result.Space != uri || result.Policy.Type != "com.atproto.personalspace.policy" {
		return SavesDiscovery{}, ErrSavesDiscoveryRejected
	}
	// Personal policy permits only the authority's repo. The verified Space
	// type fixes the sole collection; getSpace itself returns no writer list.
	return SavesDiscovery{Outcome: SavesSpaceFound, Space: SavesSpace{URI: uri, Authority: owner, Writers: []syntax.DID{owner}, Collections: []string{"social.coves.feed.bookmark"}}}, nil
}
