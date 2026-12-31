package pds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/oauth"
	"Coves/internal/core/saves"
)

const (
	executeHost     = "https://provider.test"
	executeOwner    = "did:web:owner.example"
	executeSpace    = "at:space/did:web:owner.example/social.coves.feed.saves/self"
	executeSubject  = "at://did:web:posts.example/social.coves.community.postv2/one"
	executeKey      = "3l2rf77f6ww22"
	executeURI      = executeSpace + "/did:web:owner.example/social.coves.feed.bookmark/" + executeKey
	executeCID      = "bafyreieyjz4n3ljou6rniwgqkqrkm6x3zx3tdpzf5z5bassegjp7ivnfxi"
	executeLaterCID = "bafyreie3h43qrpf6n5ji3gqq7d4woio757k2ognt2b2jhnn73eairkdota"
	executeValue    = `{"$type":"social.coves.feed.bookmark","subject":"` + executeSubject + `","createdAt":"2025-01-01T00:00:00Z"}`
	executeRecord   = `{"collection":"social.coves.feed.bookmark","rkey":"` + executeKey + `","cid":"` + executeCID + `","value":` + executeValue + `}`
)

func executeReply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func executeRead(t *testing.T, r *http.Request, method string) {
	t.Helper()
	require.Equal(t, http.MethodGet, r.Method)
	require.Equal(t, executeHost+"/xrpc/com.atproto.space."+method, strings.Split(r.URL.String(), "?")[0])
	q := r.URL.Query()
	require.Equal(t, []string{executeSpace}, q["space"])
	require.Equal(t, []string{executeOwner}, q["repo"])
	require.Equal(t, []string{"social.coves.feed.bookmark"}, q["collection"])
	require.NotContains(t, r.URL.RawQuery, "posts.example")
}

func TestExecutePrefixedProvider(t *testing.T) {
	const host = executeHost + "/pds"
	t.Run("large page", func(t *testing.T) {
		group, err := ObserveBookmarks(t.Context(), host, executeOwner, func(*http.Request) (*http.Response, error) {
			return executeReply(200, `{"records":[`+strings.Repeat(" ", 1<<20)+executeRecord+`]}`), nil
		}, executeSubject)
		require.NoError(t, err)
		require.Equal(t, []saves.Identity{{Key: executeKey, CID: executeCID}}, group.Identities)
	})
	t.Run("missing service", func(t *testing.T) {
		_, err := ObserveBookmarks(t.Context(), host, executeOwner, func(*http.Request) (*http.Response, error) {
			return executeReply(400, `{"error":"InvalidRequest","message":"No service configured for com.atproto.space.listRecords"}`), nil
		}, executeSubject)
		require.ErrorIs(t, err, saves.ErrSpacesUnsupported)
	})
}

func TestExecuteObserveBookmarks(t *testing.T) {
	later := strings.NewReplacer(executeCID, executeLaterCID, executeKey, "3l2rf77f6ww23", "2025-01", "2025-02").Replace(executeRecord)
	other := strings.NewReplacer(executeCID, "bafyreieg5vhy4ps2vxv6gzbkq7fmbm5rfb76qug5gqgzhiryh2yxuzp5wu", executeKey, "3l2rf77f6ww24", "/one", "/two").Replace(executeRecord)
	invalid := strings.NewReplacer(executeCID, "bafyreidntnetpm5bil5sio43oeuadfzgvuxss47q3huudjirzo2jokwy2u", executeKey, "3l2rf77f6ww25", "00Z", "00+01:00").Replace(executeRecord)
	for _, scenario := range []string{"all survivors", "complete absence", "contradictory absence", "failed continuation", "missing records", "missing value", "changing cursors", "finite traversal", "mixed", "invalid only", "bad CID", "duplicate", "wrong collection", "numeric date"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pages := 0
			send := func(r *http.Request) (*http.Response, error) {
				executeRead(t, r, "listRecords")
				q := r.URL.Query()
				require.Equal(t, "1000", q.Get("limit"))
				_, bounded := r.Context().Deadline()
				require.True(t, bounded)
				require.NotEqual(t, "true", q.Get("excludeValues"))
				pages++
				require.LessOrEqual(t, pages, 4096, "observation must stop before unbounded pagination")
				switch scenario {
				case "numeric date":
					row := strings.NewReplacer(executeCID, "bafyreiaufno7jn5x73vjmotupwyx33gs3gcyv5h3mhkn7mxn2hqslsyr34", `"2025-01-01T00:00:00Z"`, "1").Replace(executeRecord)
					return executeReply(200, `{"records":[`+row+`]}`), nil
				case "bad CID":
					return executeReply(200, `{"records":[`+strings.Replace(executeRecord, executeCID, executeLaterCID, 1)+`]}`), nil
				case "duplicate":
					return executeReply(200, `{"records":[`+invalid+`,`+invalid+`]}`), nil
				case "wrong collection":
					return executeReply(200, `{"records":[`+strings.Replace(executeRecord, "feed.bookmark", "feed.vote", 1)+`]}`), nil
				case "mixed":
					return executeReply(200, `{"records":[`+invalid+`,`+executeRecord+`]}`), nil
				case "invalid only":
					return executeReply(200, `{"records":[`+invalid+`]}`), nil
				case "changing cursors", "finite traversal":
					if pages == 258 {
						if scenario == "finite traversal" {
							return executeReply(200, `{"records":[]}`), nil
						}
						cancel()
					}
					if pages == 1 {
						return executeReply(200, `{"records":[`+executeRecord+`],"cursor":"1"}`), nil
					}
					row := strings.Replace(other, "3l2rf77f6ww24", syntax.NewTID(int64(pages), 1).String(), 1)
					return executeReply(200, fmt.Sprintf(`{"records":[%s],"cursor":"%s"}`, row, strconv.Itoa(pages))), nil
				case "missing records":
					return executeReply(200, `{}`), nil
				case "contradictory absence":
					return executeReply(200, `{"error":"InvalidRequest","records":[]}`), nil
				case "missing value":
					return executeReply(200, `{"records":[`+strings.Replace(executeRecord, `,"value":`+executeValue, "", 1)+`]}`), nil
				case "complete absence":
					return executeReply(200, `{"records":[`+other+`]}`), nil
				}
				if q.Get("cursor") == "" {
					return executeReply(200, `{"records":[`+other+`,`+later+`],"cursor":"next/+"}`), nil
				}
				require.Equal(t, "next/+", q.Get("cursor"))
				if scenario == "failed continuation" {
					return nil, errors.New(executeSubject)
				}
				return executeReply(200, `{"records":[`+executeRecord+`]}`), nil
			}
			subject := executeSubject
			if scenario == "invalid only" {
				subject += "2"
			}
			got, err := ObserveBookmarks(ctx, executeHost, executeOwner, send, subject)
			if scenario == "mixed" || scenario == "invalid only" || scenario == "numeric date" {
				require.Equal(t, 1, got.RejectedRecords)
			}
			switch scenario {
			case "contradictory absence":
				require.ErrorIs(t, err, saves.ErrScopeRetry)
				require.Empty(t, got.Identities)
			case "mixed", "finite traversal":
				require.NoError(t, err)
				if scenario == "finite traversal" {
					require.Equal(t, 258, pages)
				}
				require.Equal(t, []saves.Identity{{Key: executeKey, CID: executeCID}}, got.Identities)
			case "all survivors":
				require.NoError(t, err)
				require.Equal(t, executeSubject, got.Subject)
				require.Equal(t, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), got.SavedAt)
				require.ElementsMatch(t, []saves.Identity{{Key: executeKey, CID: executeCID}, {Key: "3l2rf77f6ww23", CID: executeLaterCID}}, got.Identities)
				require.Equal(t, time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC), got.ObservedDates["3l2rf77f6ww23"])
			case "complete absence", "invalid only", "numeric date":
				require.NoError(t, err)
				require.Positive(t, pages)
				require.Empty(t, got.Identities)
			default:
				require.Error(t, err)
				require.NotContains(t, err.Error(), executeSubject)
				require.Empty(t, got.Identities)
			}
		})
	}
}

func TestExecuteCreateBookmark(t *testing.T) {
	const ack = `{"uri":"` + executeURI + `","cid":"` + executeCID + `","validationStatus":"unknown"}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"confirmed", 200, ack, nil},
		{"bad CID", 200, strings.Replace(ack, executeCID, executeLaterCID, 1), saves.ErrOutcomeUnknown},
		{"send denied", 0, "", oauth.ErrSavesNotAuthorized},
		{"space removed", 400, `{"error":"SpaceNotFound"}`, saves.ErrScopeRetry},
		{"unsupported", 404, `{"error":"MethodNotImplemented"}`, saves.ErrSpacesUnsupported},
		{"not implemented", 501, "", saves.ErrSpacesUnsupported},
		{"missing service", 400, `{"error":"InvalidRequest","message":"No service configured for com.atproto.space.createRecord"}`, saves.ErrSpacesUnsupported},
		{"wrong key", 200, strings.Replace(ack, executeKey, "3l2rf77f6ww23", 1), saves.ErrOutcomeUnknown},
		{"lost reply", 0, "", saves.ErrOutcomeUnknown},
		{"server fault", 503, executeSubject, saves.ErrOutcomeUnknown},
		{"definite rejection", 400, `{"error":"InvalidRequest","message":"` + executeSubject + `"}`, saves.ErrScopeRetry},
		{"collision", 400, `{"error":"RecordAlreadyExists"}`, saves.ErrScopeRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := false
			send := func(r *http.Request) (*http.Response, error) {
				require.False(t, sent)
				sent = true
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, executeHost+"/xrpc/com.atproto.space.createRecord", r.URL.String())
				require.Equal(t, "application/json", r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.JSONEq(t, `{"space":"`+executeSpace+`","repo":"`+executeOwner+`","collection":"social.coves.feed.bookmark","rkey":"`+executeKey+`","record":`+executeValue+`}`, string(body))
				if tc.name == "send denied" {
					return nil, oauth.ErrSavesNotAuthorized
				}
				if tc.status == 0 {
					return nil, errors.New(executeSubject)
				}
				return executeReply(tc.status, tc.body), nil
			}
			got, err := CreateBookmark(t.Context(), executeHost, executeOwner, send, saves.Bookmark{Key: executeKey, Subject: executeSubject, CreatedAt: "2025-01-01T00:00:00Z"})
			require.ErrorIs(t, err, tc.want)
			if err != nil {
				require.Empty(t, got)
				require.NotContains(t, err.Error(), executeSubject)
				return
			}
			require.True(t, sent)
			require.Equal(t, executeCID, got)
		})
	}
}

func TestExecuteVerifyBookmark(t *testing.T) {
	const exact = `{"uri":"` + executeURI + `","cid":"` + executeCID + `","value":` + executeValue + `}`
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"match", exact, 200},
		{"other key", strings.Replace(exact, executeKey, "3l2rf77f6ww23", 1), 200},
		{"different save", strings.NewReplacer("2025-01", "2025-02", executeCID, executeLaterCID).Replace(exact), 200},
		{"different subject", strings.Replace(exact, "/one", "/two", 1), 200},
		{"missing repo", `{"error":"RepoNotFound","message":"` + executeSubject + `"}`, 400},
		{"absent", `{"error":"RecordNotFound"}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := false
			send := func(r *http.Request) (*http.Response, error) {
				executeRead(t, r, "getRecord")
				require.Equal(t, []string{executeKey}, r.URL.Query()["rkey"])
				read = true
				return executeReply(tc.status, tc.body), nil
			}
			got, err := VerifyBookmark(t.Context(), executeHost, executeOwner, send, saves.Bookmark{Key: executeKey, Subject: executeSubject, CreatedAt: "2025-01-01T00:00:00Z"})
			switch tc.name {
			case "match":
				require.NoError(t, err)
				require.Equal(t, executeCID, got)
			case "absent":
				require.NoError(t, err)
				require.True(t, read)
				require.Empty(t, got)
			case "different save":
				require.ErrorIs(t, err, saves.ErrBookmarkConflict)
				require.Empty(t, got)
			default:
				require.NotErrorIs(t, err, saves.ErrBookmarkConflict)
				require.Error(t, err)
				require.NotContains(t, err.Error(), executeSubject)
				require.Empty(t, got)
			}
		})
	}
}
