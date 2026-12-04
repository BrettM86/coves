package users

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"Coves/internal/atproto/pds"
)

// maxProfileRecordAnswerBytes bounds how much of a createRecord or getRecord
// answer from the instance's PDS is read.
const maxProfileRecordAnswerBytes = 64 << 10

// accountProfileRecordClient writes a new hosted account's profile record
// through the service's PDS admin HTTP client, authorised with the account's
// accessJwt.
type accountProfileRecordClient struct {
	httpClient *http.Client
	host       string
	did        string
	accessJwt  string
}

var _ CovesProfileRecordClient = (*accountProfileRecordClient)(nil)

// CreateRecord calls com.atproto.repo.createRecord. A refusal named
// InvalidSwap wraps pds.ErrSwapConflict and a 409 wraps pds.ErrConflict, as
// the pds client does. The PDS's error message is not carried in the error.
func (c *accountProfileRecordClient) CreateRecord(ctx context.Context, collection, rkey string, record any) (string, string, error) {
	payload, err := json.Marshal(map[string]any{
		"repo":       c.did,
		"collection": collection,
		"rkey":       rkey,
		"record":     record,
	})
	if err != nil {
		return "", "", fmt.Errorf("createRecord: marshal request: %w", err)
	}
	var created struct {
		URI string `json:"uri"`
		CID string `json:"cid"`
	}
	if err := c.call(ctx, http.MethodPost, "com.atproto.repo.createRecord", nil, payload, &created); err != nil {
		return "", "", err
	}
	if created.URI == "" || created.CID == "" {
		return "", "", fmt.Errorf("createRecord: PDS returned success without uri/cid (collection %s)", collection)
	}
	return created.URI, created.CID, nil
}

// GetRecord calls com.atproto.repo.getRecord for the account's repo.
func (c *accountProfileRecordClient) GetRecord(ctx context.Context, collection, rkey string) (*pds.RecordResponse, error) {
	query := url.Values{"repo": {c.did}, "collection": {collection}, "rkey": {rkey}}
	var result struct {
		URI   string         `json:"uri"`
		CID   string         `json:"cid"`
		Value map[string]any `json:"value"`
	}
	if err := c.call(ctx, http.MethodGet, "com.atproto.repo.getRecord", query, nil, &result); err != nil {
		return nil, err
	}
	return &pds.RecordResponse{URI: result.URI, CID: result.CID, Value: result.Value}, nil
}

// call sends one XRPC request and decodes a 200 answer into out.
func (c *accountProfileRecordClient) call(ctx context.Context, method, nsid string, query url.Values, body []byte, out any) error {
	endpoint := strings.TrimSuffix(c.host, "/") + "/xrpc/" + nsid
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return fmt.Errorf("%s: build request: %w", nsid, err)
	}
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.accessJwt)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("%s: call PDS: %w", nsid, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxProfileRecordAnswerBytes))
	if err != nil {
		return fmt.Errorf("%s: read PDS answer: %w", nsid, err)
	}
	if resp.StatusCode != http.StatusOK {
		var refusal pdsErrorBody
		_ = json.Unmarshal(answer, &refusal)
		return profileRecordRefusalError(nsid, resp.StatusCode, refusal.Error)
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return fmt.Errorf("%s: parse PDS answer: %w", nsid, err)
	}
	return nil
}

// profileRecordRefusalError classifies a non-200 XRPC answer onto the pds
// sentinels by error name first, then status.
func profileRecordRefusalError(nsid string, status int, name string) error {
	name = truncateForLog(name)
	switch {
	case name == "InvalidSwap" && status == http.StatusConflict:
		return fmt.Errorf("%s: %w: %w (status %d)", nsid, pds.ErrConflict, pds.ErrSwapConflict, status)
	case name == "InvalidSwap":
		return fmt.Errorf("%s: %w (status %d)", nsid, pds.ErrSwapConflict, status)
	case name == "RecordNotFound" || status == http.StatusNotFound:
		return fmt.Errorf("%s: %w (status %d, error %q)", nsid, pds.ErrNotFound, status, name)
	case status == http.StatusConflict:
		return fmt.Errorf("%s: %w (status %d, error %q)", nsid, pds.ErrConflict, status, name)
	case status >= http.StatusInternalServerError:
		return fmt.Errorf("%s: %w (status %d, error %q)", nsid, pds.ErrServerError, status, name)
	default:
		return fmt.Errorf("%s: PDS refused (status %d, error %q)", nsid, status, name)
	}
}
