// Package handleavailability answers whether a handle can be registered on
// this instance's PDS. It is advisory: the create call stays authoritative.
package handleavailability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"Coves/internal/core/users"
)

// Reason says why a handle is unavailable.
type Reason string

const (
	ReasonInvalid Reason = "invalid"
	ReasonTaken   Reason = "taken"
)

// Result is the answer for one handle. Reason and Message are set only when
// Available is false; Message is set only for ReasonInvalid.
type Result struct {
	Available bool
	Reason    Reason
	Message   string
}

// maxResponseBytes bounds the resolveHandle answer read from the PDS. A real
// answer is a DID or a short error object.
const maxResponseBytes = 16 << 10

// Checker validates a handle, refuses the name of a community on this instance
// (when configured with WithCommunityNameCheck), and asks the PDS whether the
// handle already exists.
//
// It talks to the PDS over plain HTTP and deliberately holds no identity
// directory: going through the OAuth client's cache or the AppView resolver
// could leave a negative handle entry behind for a handle registered a moment
// later.
type Checker struct {
	pdsURL             string
	serviceDomain      string
	httpClient         *http.Client
	communityNameTaken users.CommunityNameChecker
}

// Option configures a Checker.
type Option func(*Checker)

// WithCommunityNameCheck reports a handle as taken when a community on this
// instance holds its name, the same refusal the create call makes (see
// users.WithCommunityNameCheck).
func WithCommunityNameCheck(check users.CommunityNameChecker) Option {
	return func(c *Checker) {
		c.communityNameTaken = check
	}
}

// NewChecker constructs a Checker for the PDS at pdsURL hosting handles under
// serviceDomain.
func NewChecker(pdsURL, serviceDomain string, httpClient *http.Client, opts ...Option) *Checker {
	c := &Checker{
		pdsURL:        strings.TrimRight(pdsURL, "/"),
		serviceDomain: serviceDomain,
		httpClient:    httpClient,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Check validates handle with the create call's rules, reports it taken when a
// community here holds its name, then asks the PDS to resolve it. Any PDS answer other than a DID or HandleNotFound is an error,
// never "available".
func (c *Checker) Check(ctx context.Context, handle string) (Result, error) {
	if err := users.ValidateHostedHandle(handle, c.serviceDomain); err != nil {
		var invalid *users.InvalidHandleError
		if errors.As(err, &invalid) {
			return Result{Available: false, Reason: ReasonInvalid, Message: invalid.Reason}, nil
		}
		return Result{}, fmt.Errorf("validate handle: %w", err)
	}
	// The same normalization ValidateHostedHandle applies.
	normalized := strings.ToLower(strings.TrimSpace(handle))

	if c.communityNameTaken != nil {
		domain := strings.ToLower(strings.Trim(strings.TrimSpace(c.serviceDomain), "."))
		held, err := c.communityNameTaken(ctx, strings.TrimSuffix(normalized, "."+domain))
		if err != nil {
			return Result{}, fmt.Errorf("check community names: %w", err)
		}
		if held {
			return Result{Available: false, Reason: ReasonTaken}, nil
		}
	}

	taken, err := c.resolveOnPDS(ctx, normalized)
	if err != nil {
		return Result{}, err
	}
	if taken {
		return Result{Available: false, Reason: ReasonTaken}, nil
	}
	return Result{Available: true}, nil
}

// resolveOnPDS reports whether the PDS resolves handle to a DID.
func (c *Checker) resolveOnPDS(ctx context.Context, handle string) (bool, error) {
	endpoint := c.pdsURL + "/xrpc/com.atproto.identity.resolveHandle?handle=" + url.QueryEscape(handle)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, fmt.Errorf("build PDS resolveHandle request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("PDS resolveHandle request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return false, fmt.Errorf("read PDS resolveHandle response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return false, fmt.Errorf("PDS resolveHandle response exceeds %d bytes", maxResponseBytes)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		var answer struct {
			DID string `json:"did"`
		}
		if err := json.Unmarshal(body, &answer); err != nil {
			return false, fmt.Errorf("decode PDS resolveHandle response: %w", err)
		}
		if answer.DID == "" {
			return false, errors.New("PDS resolveHandle answered 200 without a did")
		}
		return true, nil
	case http.StatusBadRequest:
		var answer struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &answer); err != nil {
			return false, fmt.Errorf("decode PDS resolveHandle error (status 400): %w", err)
		}
		if answer.Error == "HandleNotFound" {
			return false, nil
		}
		return false, fmt.Errorf("PDS resolveHandle answered 400 with error %q", answer.Error)
	default:
		return false, fmt.Errorf("PDS resolveHandle answered status %d", resp.StatusCode)
	}
}
