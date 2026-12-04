package emailverification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxAccountInfoBytes bounds the getAccountInfo response read from the PDS.
const maxAccountInfoBytes = 1 << 20

type pdsAccountEmailReader struct {
	pdsURL        string
	adminPassword string
	httpClient    *http.Client
}

// NewPDSAccountEmailReader reads account addresses through the PDS admin API
// (com.atproto.admin.getAccountInfo) with the PDS admin credential. Returned
// errors never carry the address, the password or the PDS's response body.
func NewPDSAccountEmailReader(pdsURL, adminPassword string, httpClient *http.Client) AccountEmailReader {
	return pdsAccountEmailReader{
		pdsURL:        strings.TrimSuffix(pdsURL, "/"),
		adminPassword: adminPassword,
		httpClient:    httpClient,
	}
}

func (r pdsAccountEmailReader) AccountEmail(ctx context.Context, did string) (string, error) {
	endpoint := r.pdsURL + "/xrpc/com.atproto.admin.getAccountInfo?did=" + url.QueryEscape(did)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", errors.New("getAccountInfo: building the request failed")
	}
	req.SetBasicAuth("admin", r.adminPassword)
	req.Header.Set("Accept", "application/json")

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("getAccountInfo: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAccountInfoBytes))
		return "", fmt.Errorf("getAccountInfo: PDS answered status %d", resp.StatusCode)
	}
	var info struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAccountInfoBytes)).Decode(&info); err != nil {
		return "", errors.New("getAccountInfo: PDS returned an undecodable body")
	}
	if info.Email == "" {
		return "", errors.New("getAccountInfo: the account has no email")
	}
	return info.Email, nil
}
