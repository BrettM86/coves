package pds

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/saves"
)

type unsaveAccess struct {
	saves.PageAccess
	saves.Catalogue
	work saves.GrantWork
}

func (a unsaveAccess) SavesReadGrant(context.Context, syntax.DID, string) (saves.GrantWork, error) {
	return a.work, nil
}

func (a unsaveAccess) RecordSavesSpace(context.Context, saves.GrantWork, string) error { return nil }

func TestUnsaveFilteredReplacement(t *testing.T) {
	access := unsaveAccess{work: saves.GrantWork{OwnerDID: executeOwner}}
	const second = "3l2rf77f6ww23"
	ids := []saves.Identity{{Key: executeKey, CID: executeCID}, {Key: second, CID: executeCID}}
	b := strings.Replace(executeRecord, executeKey, second, 1)
	for name, a := range map[string]string{
		"other subject": strings.NewReplacer(executeCID, "bafyreieg5vhy4ps2vxv6gzbkq7fmbm5rfb76qug5gqgzhiryh2yxuzp5wu", "/one", "/two").Replace(executeRecord),
		"invalid date":  strings.NewReplacer(executeCID, "bafyreidntnetpm5bil5sio43oeuadfzgvuxss47q3huudjirzo2jokwy2u", "00Z", "00+01:00").Replace(executeRecord),
	} {
		t.Run(name, func(t *testing.T) {
			var issue, deleted bool
			s := saves.SaveService{
				Tokens: saves.PageTokens{1},
				Provisioner: saves.Provisioner{Access: access, Discovery: func(string) *saves.Discovery {
					return &saves.Discovery{Catalogue: access, Lookup: func(context.Context, saves.GrantWork) (string, error) { return executeSpace, nil }}
				}},
				Observe: func(ctx context.Context, _ saves.GrantWork, _, subject string) (saves.Group, error) {
					return ObserveBookmarks(ctx, executeHost, executeOwner, func(*http.Request) (*http.Response, error) {
						return executeReply(200, `{"records":[`+a+`,`+b+`]}`), nil
					}, subject)
				},
				Indexed: func(context.Context, saves.GrantWork, []string) (map[string][]saves.Identity, error) {
					return map[string][]saves.Identity{executeSubject: ids}, nil
				},
				KeyHistory: func(context.Context, saves.GrantWork, []saves.Identity) (map[string]bool, error) { return nil, nil },
				SyncIssue:  func(context.Context, saves.GrantWork) { issue = true },
				Delete:     func(context.Context, saves.GrantWork, string, string) error { deleted = true; return nil },
			}
			got, err := s.Unsave(t.Context(), executeOwner, "web", executeSubject, s.Tokens.Version(access.work, executeSubject, ids))
			require.False(t, deleted)
			require.ErrorIs(t, err, saves.ErrStaleVersion)
			require.Zero(t, got)
			require.True(t, issue)
		})
	}
}

func TestUnsaveDeleteBookmark(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"confirmed", 200, `{}`, nil},
		{"contradictory", 200, `{"error":"InvalidRequest"}`, saves.ErrOutcomeUnknown},
		{"throttled", 429, `{}`, saves.ErrScopeRetry},
		{"lost response", 0, "", saves.ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := false
			err := DeleteBookmark(t.Context(), executeHost, executeOwner, func(r *http.Request) (*http.Response, error) {
				require.False(t, sent, "replayed delete")
				sent = true
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, executeHost+"/xrpc/com.atproto.space.deleteRecord", r.URL.String())
				require.Equal(t, "application/json", r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.JSONEq(t, `{"space":"`+executeSpace+`","repo":"did:web:owner.example","collection":"social.coves.feed.bookmark","rkey":"3l2rf77f6ww22"}`, string(body))
				if tc.status == 0 {
					return nil, context.DeadlineExceeded
				}
				return executeReply(tc.status, tc.body), nil
			}, executeKey)
			require.True(t, sent, "missing exact-key delete")
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestUnsaveCheckBookmarkAbsent(t *testing.T) {
	const found = `{"uri":"` + executeURI + `","cid":"` + executeCID + `","value":` + executeValue + `}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		absent bool
		want   error
	}{
		{"absent", 400, `{"error":"RecordNotFound"}`, true, nil},
		{"contradictory absence", 400, `{"error":"RecordNotFound",` + found[1:], false, saves.ErrScopeRetry},
		{"contradictory success", 200, `{"error":"InvalidRequest",` + found[1:], false, saves.ErrScopeRetry},
		{"not authoritative", 404, `{"error":"RecordNotFound"}`, false, saves.ErrScopeRetry},
		{"present", 200, found, false, nil},
		{"replacement", 200, strings.NewReplacer(executeCID, executeLaterCID, "2025-01", "2025-02").Replace(found), false, saves.ErrBookmarkConflict},
		{"wrong key", 200, strings.Replace(found, executeKey, "3l2rf77f6ww23", 1), false, saves.ErrScopeRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := false
			absent, err := CheckBookmarkAbsent(t.Context(), executeHost, executeOwner, func(r *http.Request) (*http.Response, error) {
				executeRead(t, r, "getRecord")
				require.Equal(t, []string{executeKey}, r.URL.Query()["rkey"])
				read = true
				return executeReply(tc.status, tc.body), nil
			}, saves.Identity{Key: executeKey, CID: executeCID})
			require.True(t, read, "missing exact-key verification")
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, tc.absent, absent)
		})
	}
}
