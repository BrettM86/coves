package pds

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"

	"github.com/bluesky-social/indigo/atproto/syntax"

	"Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"
)

func DeleteBookmark(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest, key string) error {
	body, err := json.Marshal(oauth.BookmarkDelete{Space: saves.SpaceURI(owner), Repo: owner.String(), Collection: saves.BookmarkCollection, Key: key})
	if err != nil {
		return saves.ErrScopeRetry
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/xrpc/com.atproto.space.deleteRecord", bytes.NewReader(body))
	if err != nil {
		return saves.ErrScopeRetry
	}
	req.Header.Set("Content-Type", "application/json")
	var ack *struct {
		Error string `json:"error"`
	}
	if _, err := bookmarkRequest(req, send, &ack); err != nil {
		return err
	}
	if ack == nil || ack.Error != "" {
		return saves.ErrOutcomeUnknown
	}
	return nil
}

func CheckBookmarkAbsent(ctx context.Context, host string, owner syntax.DID, send oauth.SavesResourceRequest, id saves.Identity) (bool, error) {
	cid, err := readBookmark(ctx, host, owner, send, id)
	return cid == "" && err == nil, err
}
