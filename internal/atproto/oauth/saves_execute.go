package oauth

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/lib/pq"

	"Coves/internal/core/saves"
)

// SavesKeyHistory returns keys rejected at first sight for clock drift.
// Never accept any CID for those keys. Other retirements and replacements
// are conflicts; unknown keys can simply be ahead of the stream.
func (h *OAuthHandler) SavesKeyHistory(ctx context.Context, w SavesGrantWork, ids []saves.Identity) (map[string]bool, error) {
	s := h.streamStore()
	if s == nil || w.Origin != h.instanceOrigin() {
		return nil, ErrSavesNotAuthorized
	}
	keys, cids := make([]string, len(ids)), make([]string, len(ids))
	for i, id := range ids {
		keys[i], cids[i] = id.Key, id.CID
	}
	rows, err := s.db.QueryContext(ctx, `SELECT rkey, k.retired AND k.accepted_seq IS NULL AND (
		(k.import_rejection IS NOT DISTINCT FROM 'future_time' AND k.import_rejected_cid IS NOT DISTINCT FROM observed.cid) OR EXISTS (
		SELECT FROM saves_stream_rejections r WHERE r.owner_did=k.owner_did AND r.origin=k.origin
		AND r.incarnation=k.incarnation AND r.generation=k.generation AND r.seq=k.retired_seq AND r.code='future_time'))
		FROM saves_record_keys k JOIN unnest($6::text[], $7::text[]) AS observed(rkey,cid) USING (rkey)
		WHERE owner_did=$1 AND origin=$2 AND incarnation=$3 AND generation=$4
		AND space_uri=$5 AND writer_did=$1 AND collection='social.coves.feed.bookmark'
		AND (k.retired OR k.cid IS DISTINCT FROM observed.cid)`, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation, saves.SpaceURI(w.OwnerDID), pq.Array(keys), pq.Array(cids))
	if err != nil {
		return nil, fmt.Errorf("check saved key history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	rejected := make(map[string]bool)
	for rows.Next() {
		var key string
		var future bool
		if err := rows.Scan(&key, &future); err != nil {
			return nil, fmt.Errorf("read saved key history: %w", err)
		}
		if !future {
			return nil, saves.ErrBookmarkConflict
		}
		rejected[key] = true
	}
	return rejected, rows.Err()
}

func (h *OAuthHandler) WithSavesBookmark(ctx context.Context, w SavesGrantWork, session string, operation func(context.Context, string, SavesResourceRequest) error) error {
	var acknowledged bool
	err := h.withSavesResource(ctx, w, "bookmark", session, func(ctx context.Context, host string, send SavesResourceRequest) error {
		err := operation(ctx, host, func(req *http.Request) (*http.Response, error) {
			resp, err := send(req)
			acknowledged = req.Method == http.MethodPost && err == nil && resp.StatusCode == http.StatusOK
			return resp, err
		})
		return err
	})
	if acknowledged && err != nil {
		return saves.ErrOutcomeUnknown
	}
	return err
}

type BookmarkCreate struct {
	Space      string         `json:"space"`
	Repo       string         `json:"repo"`
	Collection string         `json:"collection"`
	Key        string         `json:"rkey"`
	Record     map[string]any `json:"record"`
}

type BookmarkDelete struct {
	Space      string `json:"space"`
	Repo       string `json:"repo"`
	Collection string `json:"collection"`
	Key        string `json:"rkey"`
}

func validBookmarkWrite(method string, owner syntax.DID, body []byte) bool {
	if method == "com.atproto.space.deleteRecord" {
		var b BookmarkDelete
		if json.Unmarshal(body, &b, json.RejectUnknownMembers(true)) != nil {
			return false
		}
		_, err := syntax.ParseTID(b.Key)
		return err == nil && b.Space == saves.SpaceURI(owner) && b.Repo == owner.String() && b.Collection == saves.BookmarkCollection
	}
	var b BookmarkCreate
	if json.Unmarshal(body, &b, json.RejectUnknownMembers(true)) != nil || b.Space != saves.SpaceURI(owner) || b.Repo != owner.String() || b.Collection != saves.BookmarkCollection {
		return false
	}
	_, ok := saves.BookmarkDate(b.Key, b.Record)
	return ok && !strings.Contains(b.Record["subject"].(string), "/social.coves.community.post/")
}

// Rebuild from the allowlist, including GetBody for challenged requests.
func bookmarkRequest(ctx context.Context, host, method string, owner syntax.DID, req *http.Request) (*http.Request, error) {
	endpoint := host + "/xrpc/" + method
	if method == "com.atproto.space.createRecord" || method == "com.atproto.space.deleteRecord" {
		if req.Method != http.MethodPost || req.Body == nil || req.URL.String() != endpoint || req.Header.Get("Content-Type") != "application/json" {
			return nil, ErrSavesNotAuthorized
		}
		body, err := io.ReadAll(io.LimitReader(req.Body, 8193))
		_ = req.Body.Close()
		if err != nil || len(body) > 8192 || !validBookmarkWrite(method, owner, body) {
			return nil, ErrSavesNotAuthorized
		}
		post, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, ErrSavesNotAuthorized
		}
		post.Header.Set("Content-Type", "application/json")
		return post, nil
	}
	q, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil || req.Method != http.MethodGet {
		return nil, ErrSavesNotAuthorized
	}
	want := url.Values{"space": {saves.SpaceURI(owner)}, "repo": {owner.String()}, "collection": {saves.BookmarkCollection}}
	switch method {
	case "com.atproto.space.listRecords":
		want.Set("limit", strconv.Itoa(BookmarkPageLimit))
		if cursor := q.Get("cursor"); cursor != "" && len(cursor) <= 4096 {
			want.Set("cursor", cursor)
		}
	case "com.atproto.space.getRecord":
		if _, err := syntax.ParseTID(q.Get("rkey")); err != nil {
			return nil, ErrSavesNotAuthorized
		}
		want.Set("rkey", q.Get("rkey"))
	default:
		return nil, ErrSavesNotAuthorized
	}
	if q.Encode() != want.Encode() {
		return nil, ErrSavesNotAuthorized
	}
	return http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+want.Encode(), nil)
}

const BookmarkPageLimit = 1000
