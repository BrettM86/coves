package pds

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"time"

	"github.com/bluesky-social/indigo/atproto/atdata"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"

	"Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"
)

func bookmarkCID(record map[string]any) string {
	encoded, err := atdata.MarshalCBOR(record)
	if err != nil {
		return ""
	}
	sum, err := cid.NewPrefixV1(cid.DagCBOR, multihash.SHA2_256).Sum(encoded)
	if err != nil {
		return ""
	}
	return sum.String()
}

func bookmarkQuery(owner syntax.DID) url.Values {
	return url.Values{"space": {saves.SpaceURI(owner)}, "repo": {owner.String()}, "collection": {saves.BookmarkCollection}}
}

func bookmarkRequest(req *http.Request, send oauth.SavesResourceRequest, dst any) (bool, error) {
	failure := saves.ErrScopeRetry
	if req.Method == http.MethodPost {
		failure = saves.ErrOutcomeUnknown
	}
	resp, err := send(req)
	if err != nil {
		for _, known := range []error{oauth.ErrRefreshRejected, oauth.ErrSavesResourceDenied, oauth.ErrSavesNotAuthorized, saves.ErrGrantReplaced, saves.ErrScopeRetry} {
			if errors.Is(err, known) {
				return false, known
			}
		}
		return false, failure
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return false, oauth.ErrSavesResourceDenied
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return false, saves.ErrScopeRetry
	}
	if resp.StatusCode == http.StatusNotImplemented {
		return false, saves.ErrSpacesUnsupported
	}
	method := path.Base(req.URL.Path)
	limit := int64(1 << 20)
	if method == "com.atproto.space.listRecords" {
		limit = oauth.BookmarkPageLimit * (10 << 10)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return false, failure
	}
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound {
		var problem struct {
			Error   string         `json:"error"`
			Message string         `json:"message"`
			URI     jsontext.Value `json:"uri"`
			CID     jsontext.Value `json:"cid"`
			Value   jsontext.Value `json:"value"`
		}
		if json.Unmarshal(body, &problem) == nil {
			if problem.Error == "MethodNotImplemented" || problem.Error == "UnsupportedPolicy" || (problem.Error == "InvalidRequest" && problem.Message == "No service configured for "+method) {
				return false, saves.ErrSpacesUnsupported
			}
			if resp.StatusCode != http.StatusBadRequest {
				return false, failure
			}
			switch problem.Error {
			case "RecordNotFound":
				if method == "com.atproto.space.getRecord" && problem.URI == nil && problem.CID == nil && problem.Value == nil {
					return false, nil
				}
			case "InvalidRequest", "RecordAlreadyExists", "SpaceNotFound":
				return false, saves.ErrScopeRetry
			}
		}
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, dst) != nil {
		return false, failure
	}
	return true, nil
}

func ObserveBookmarks(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest, subject string) (saves.Group, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	q := bookmarkQuery(owner)
	q.Set("limit", strconv.Itoa(oauth.BookmarkPageLimit))
	var group saves.Group
	group.ObservedDates = make(map[string]time.Time)
	group.ObservedCIDs = make(map[string]string)
	cursors := map[string]bool{}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/xrpc/com.atproto.space.listRecords?"+q.Encode(), nil)
		if err != nil || ctx.Err() != nil {
			return saves.Group{}, saves.ErrScopeRetry
		}
		var page struct {
			Error   jsontext.Value `json:"error"`
			Cursor  *string        `json:"cursor"`
			Records []struct {
				Key        string         `json:"rkey"`
				Collection string         `json:"collection"`
				CID        string         `json:"cid"`
				Value      jsontext.Value `json:"value"`
			} `json:"records"`
		}
		if _, err := bookmarkRequest(req, send, &page); err != nil {
			return saves.Group{}, err
		}
		if page.Error != nil || page.Records == nil || len(page.Records) > oauth.BookmarkPageLimit || ctx.Err() != nil {
			return saves.Group{}, saves.ErrScopeRetry
		}
		for _, r := range page.Records {
			if _, err := syntax.ParseRecordKey(r.Key); err != nil || r.Value.Kind() != '{' || group.ObservedCIDs[r.Key] != "" || r.Collection != saves.BookmarkCollection {
				return saves.Group{}, saves.ErrScopeRetry
			}
			// Decode AT integers and links before checking the DAG-CBOR digest,
			// even for records which won't pass the bookmark schema.
			value, err := atdata.UnmarshalJSON(r.Value)
			if err != nil || r.CID == "" || r.CID != bookmarkCID(value) {
				return saves.Group{}, saves.ErrScopeRetry
			}
			group.ObservedCIDs[r.Key] = r.CID
			date, valid := saves.BookmarkDate(r.Key, value)
			if !valid {
				group.RejectedRecords++
				continue
			}
			if value["subject"] != subject {
				continue
			}
			if len(group.Identities) == 0 || date.Before(group.SavedAt) {
				group.SavedAt = date
			}
			group.Subject = subject
			group.ObservedDates[r.Key] = date
			group.Identities = append(group.Identities, saves.Identity{Key: r.Key, CID: r.CID})
		}
		if page.Cursor == nil {
			return group, nil
		}
		if len(page.Records) == 0 || *page.Cursor == "" || len(*page.Cursor) > 4096 || cursors[*page.Cursor] {
			break
		}
		cursors[*page.Cursor] = true
		q.Set("cursor", *page.Cursor)
	}
	return saves.Group{}, saves.ErrScopeRetry
}

func bookmarkValue(b saves.Bookmark) map[string]any {
	return map[string]any{"$type": saves.BookmarkCollection, "subject": b.Subject, "createdAt": b.CreatedAt}
}

func bookmarkURI(owner syntax.DID, key string) string {
	return saves.SpaceURI(owner) + "/" + owner.String() + "/" + saves.BookmarkCollection + "/" + key
}

func CreateBookmark(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest, attempt saves.Bookmark) (string, error) {
	value := bookmarkValue(attempt)
	body, err := json.Marshal(oauth.BookmarkCreate{Space: saves.SpaceURI(owner), Repo: owner.String(), Collection: saves.BookmarkCollection, Key: attempt.Key, Record: value})
	if err != nil {
		return "", saves.ErrScopeRetry
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/xrpc/com.atproto.space.createRecord", bytes.NewReader(body))
	if err != nil {
		return "", saves.ErrScopeRetry
	}
	req.Header.Set("Content-Type", "application/json")
	var ack struct {
		URI string `json:"uri"`
		CID string `json:"cid"`
	}
	if _, err := bookmarkRequest(req, send, &ack); err != nil {
		return "", err
	}
	if ack.URI != bookmarkURI(owner, attempt.Key) || ack.CID == "" || ack.CID != bookmarkCID(value) {
		return "", saves.ErrOutcomeUnknown
	}
	return ack.CID, nil
}

func VerifyBookmark(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest, attempt saves.Bookmark) (string, error) {
	return readBookmark(ctx, host, owner, send, saves.Identity{Key: attempt.Key, CID: bookmarkCID(bookmarkValue(attempt))})
}

func readBookmark(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest, id saves.Identity) (string, error) {
	q := bookmarkQuery(owner)
	q.Set("rkey", id.Key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/xrpc/com.atproto.space.getRecord?"+q.Encode(), nil)
	if err != nil {
		return "", saves.ErrScopeRetry
	}
	var found struct {
		Error jsontext.Value `json:"error"`
		URI   string         `json:"uri"`
		CID   string         `json:"cid"`
		Value jsontext.Value `json:"value"`
	}
	if present, err := bookmarkRequest(req, send, &found); !present || err != nil {
		return "", err
	}
	if found.Error != nil {
		return "", saves.ErrScopeRetry
	}
	value, err := atdata.UnmarshalJSON(found.Value)
	if err != nil || found.Value.Kind() != '{' || found.URI != bookmarkURI(owner, id.Key) || found.CID == "" || found.CID != bookmarkCID(value) {
		return "", saves.ErrScopeRetry
	}
	if found.CID != id.CID {
		return "", saves.ErrBookmarkConflict
	}
	return found.CID, nil
}
