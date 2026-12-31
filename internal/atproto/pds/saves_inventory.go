package pds

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"net/url"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/atdata"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/ipfs/go-cid"
)

// SavesInventory returns evidence only, never values or projection changes.
// listRecords has no snapshot token: require two complete, matching passes.
func SavesInventory(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest, expected map[string]string, progress *saves.InventoryProgress) (map[string]string, error) {
	return savesInventory(ctx, host, owner, send, expected, progress, nil)
}

// FreshSavesInventory has no trusted archive baseline. Verify values on both
// passes and retain only the second pass for publication after equality.
func FreshSavesInventory(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest, progress *saves.InventoryProgress) ([]saves.Frame, error) {
	if progress.Provider != host {
		*progress = saves.InventoryProgress{Provider: host}
	}
	records := progress.Records
	_, err := savesInventory(ctx, host, owner, send, progress.First, progress, &records)
	if err != nil {
		return nil, err
	}
	return records, nil
}

func savesInventory(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest, expected map[string]string, progress *saves.InventoryProgress, records *[]saves.Frame) (map[string]string, error) {
	get := func(path string, dst any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/xrpc/"+path, nil)
		if err != nil {
			return ErrSavesDiscoveryRejected
		}
		resp, err := send(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil || resp.StatusCode != 200 || len(body) >= 1<<20 || json.Unmarshal(body, dst) != nil {
			return ErrSavesDiscoveryRejected
		}
		return nil
	}
	requestBudget := 10 * time.Second
	if records != nil {
		requestBudget = oauth.RequestTimeout
	}
	current := progress.Matched
	pages := 0
	for !progress.Finalizing {
		const collection = "social.coves.feed.bookmark"
		q := url.Values{"space": {saves.SpaceURI(owner)}, "repo": {owner.String()}, "collection": {collection}, "excludeValues": {"true"}, "limit": {"100"}}
		if records != nil {
			q.Del("excludeValues")
		}
		current = progress.Matched
		if current == nil {
			current = make(map[string]string)
		}
		if progress.Cursor != "" {
			q.Set("cursor", progress.Cursor)
		}
		for {
			if deadline, ok := ctx.Deadline(); pages >= 64 || (pages > 0 && ok && time.Until(deadline) < requestBudget) {
				if records != nil {
					progress.Records = *records
				}
				progress.Matched, progress.Cursor = current, q.Get("cursor")
				return nil, saves.ErrWaiting
			}
			pages++
			var page struct {
				Cursor  *string `json:"cursor"`
				Records []struct {
					Key        string         `json:"rkey"`
					Collection string         `json:"collection"`
					CID        string         `json:"cid"`
					Value      jsontext.Value `json:"value"`
				} `json:"records"`
			}
			if err := get("com.atproto.space.listRecords?"+q.Encode(), &page); err != nil {
				return nil, err
			}
			if page.Records == nil || len(page.Records) > 100 {
				return nil, ErrSavesDiscoveryRejected
			}
			for _, r := range page.Records {
				if _, err := cid.Decode(r.CID); err != nil || r.Key == "" || r.Collection != collection || current[r.Key] != "" || (records == nil || progress.Second) && expected[r.Key] != r.CID {
					return nil, ErrSavesDiscoveryRejected
				}
				if records != nil {
					value, err := atdata.UnmarshalJSON(r.Value)
					if err != nil || bookmarkCID(value) != r.CID {
						return nil, ErrSavesDiscoveryRejected
					}
					if progress.Second {
						*records = append(*records, saves.Frame{Space: saves.SpaceURI(owner), Writer: owner.String(), Operation: "create", Collection: collection, Key: r.Key, CID: r.CID, Record: value, TimeUS: time.Now().UnixMicro()})
					}
				}
				current[r.Key] = r.CID
			}
			if page.Cursor == nil {
				break
			}
			if *page.Cursor == "" || len(*page.Cursor) > 4096 || len(page.Records) == 0 || q.Get("cursor") == *page.Cursor {
				return nil, ErrSavesDiscoveryRejected
			}
			q.Set("cursor", *page.Cursor)
		}
		if records != nil && !progress.Second {
			expected = current
			progress.First = current
		} else if !maps.Equal(expected, current) {
			return nil, ErrSavesDiscoveryRejected
		}
		if progress.Second {
			// Keep the matching snapshot, not a successful check: both
			// authenticated probes must run together before publication.
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 2*requestBudget+2*time.Second {
				progress.Finalizing, progress.Matched, progress.Cursor = true, current, ""
				if records != nil {
					progress.Records = *records
				}
				return nil, saves.ErrWaiting
			}
			break
		}
		progress.Second, progress.Matched, progress.Cursor = true, nil, ""
	}
	*progress = saves.InventoryProgress{}
	discovery, err := DiscoverSavesSpace(ctx, host, owner, send)
	if err != nil {
		return nil, err
	}
	if discovery.Outcome != SavesSpaceFound {
		return nil, ErrSavesDiscoveryRejected
	}
	var session struct {
		DID    string `json:"did"`
		Active *bool  `json:"active"`
		Status string `json:"status"`
	}
	if err := get("com.atproto.server.getSession", &session); err != nil {
		return nil, err
	}
	if session.DID == owner.String() && session.Active != nil && !*session.Active {
		return nil, saves.ErrInactive
	}
	if session.DID != owner.String() || session.Active == nil || session.Status != "" {
		return nil, ErrSavesDiscoveryRejected
	}
	return current, nil
}
