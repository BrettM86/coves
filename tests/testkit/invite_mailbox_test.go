package testkit

// CreateAccount's invite handling and the Mailbox are tested against httptest
// fakes: the behaviour under test is how the kit reacts to what the PDS and the
// mail catcher say, and neither real service can be made to say "invites are
// off" or "here is exactly this inbox" on demand. The real-infrastructure proof
// is tests/e2e's email confirmation and password reset acceptance test.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeInvitePDS answers describeServer, createInviteCode and createAccount,
// recording what the kit sent.
type fakeInvitePDS struct {
	inviteCodeRequired bool

	mu                  sync.Mutex
	inviteAuthorization []string
	inviteBodies        []map[string]any
	accountBodies       []map[string]any
}

func (f *fakeInvitePDS) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/xrpc/com.atproto.server.describeServer":
			writeJSON(w, http.StatusOK, map[string]any{
				"did":                  "did:web:pds.test",
				"availableUserDomains": []string{".pds.test"},
				"inviteCodeRequired":   f.inviteCodeRequired,
			})
		case "/xrpc/com.atproto.server.createInviteCode":
			body := decodeBody(t, r)
			f.mu.Lock()
			f.inviteAuthorization = append(f.inviteAuthorization, r.Header.Get("Authorization"))
			f.inviteBodies = append(f.inviteBodies, body)
			f.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"code": "pds-test-minted-invite"})
		case "/xrpc/com.atproto.server.createAccount":
			body := decodeBody(t, r)
			f.mu.Lock()
			f.accountBodies = append(f.accountBodies, body)
			f.mu.Unlock()
			handle, _ := body["handle"].(string)
			writeJSON(w, http.StatusOK, map[string]any{
				"did":        "did:plc:invitetestaccount",
				"handle":     handle,
				"accessJwt":  "fake-access-jwt",
				"refreshJwt": "fake-refresh-jwt",
			})
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "MethodNotImplemented"})
		}
	}
}

func decodeBody(t *testing.T, r *http.Request) map[string]any {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("fake: reading %s body: %v", r.URL.Path, err)
		return nil
	}
	var body map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("fake: decoding %s body %q: %v", r.URL.Path, raw, err)
		}
	}
	return body
}

func TestCreateAccount_MintsAnInviteOnlyWhenThePDSRequiresOne(t *testing.T) {
	tests := []struct {
		name               string
		inviteCodeRequired bool
		opts               []AccountOption
		wantMints          int
		wantInvite         string // "" means createAccount carries no inviteCode field
	}{
		{"invite required and none given", true, nil, 1, "pds-test-minted-invite"},
		{"invites off", false, nil, 0, ""},
		{"invite given explicitly", true, []AccountOption{WithInviteCode("x")}, 0, "x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PDS_ADMIN_PASSWORD", "fake-admin-secret")
			fake := &fakeInvitePDS{inviteCodeRequired: tc.inviteCodeRequired}
			srv := httptest.NewServer(fake.handler(t))
			t.Cleanup(srv.Close)

			pds := NewPDS(t, WithPDSURL(srv.URL), WithPDSHandleDomain("pds.test"))
			account := pds.CreateAccount(t, tc.opts...)
			if account == nil || account.DID != "did:plc:invitetestaccount" {
				t.Fatalf("CreateAccount returned %v, want the fake's account did:plc:invitetestaccount", account)
			}

			fake.mu.Lock()
			defer fake.mu.Unlock()

			if len(fake.inviteBodies) != tc.wantMints {
				t.Fatalf("createInviteCode requests = %d, want %d", len(fake.inviteBodies), tc.wantMints)
			}
			if tc.wantMints == 1 {
				// base64("admin:fake-admin-secret")
				if got := fake.inviteAuthorization[0]; got != "Basic YWRtaW46ZmFrZS1hZG1pbi1zZWNyZXQ=" {
					t.Errorf("createInviteCode Authorization is not the PDS admin basic credential (got %d chars)", len(got))
				}
				if got := fake.inviteBodies[0]["useCount"]; got != float64(1) {
					t.Errorf("createInviteCode useCount = %v, want 1", got)
				}
			}

			if len(fake.accountBodies) != 1 {
				t.Fatalf("createAccount requests = %d, want 1", len(fake.accountBodies))
			}
			got, present := fake.accountBodies[0]["inviteCode"]
			switch {
			case tc.wantInvite == "" && present:
				t.Errorf("createAccount carried inviteCode %v, want no inviteCode field", got)
			case tc.wantInvite != "" && got != tc.wantInvite:
				t.Errorf("createAccount inviteCode = %v (present %v), want %q", got, present, tc.wantInvite)
			}
		})
	}
}

// mailpitMessage is one message as the fake mail catcher lists and serves it.
type mailpitMessage struct {
	id      string
	to      string
	created string
	text    string
}

func (m mailpitMessage) summary() map[string]any {
	return map[string]any{
		"ID":      m.id,
		"To":      []map[string]string{{"Name": "", "Address": m.to}},
		"Subject": "Confirm your email",
		"Created": m.created,
		"Snippet": "",
	}
}

// fakeMailpit serves Mailpit's list, search and message endpoints. list is
// called on every list or search request and decides which messages are in the
// inbox, newest first.
//
// Like Mailpit, list and search return one page: limit (default 50) messages
// from offset start. Search understands only the to:"address" query, matched as
// a case-insensitive substring of the recipient the way Mailpit's LIKE does, so
// to:"alice@test.com" also matches malice@test.com. The response carries
// Mailpit's counts: total (inbox size), messages_count (matching messages),
// count (messages on this page) and start.
type fakeMailpit struct {
	mu       sync.Mutex
	messages map[string]mailpitMessage
	list     func() []string
}

func newFakeMailpit(t *testing.T, messages []mailpitMessage, list func() []string) *httptest.Server {
	t.Helper()
	fake := &fakeMailpit{messages: map[string]mailpitMessage{}, list: list}
	for _, m := range messages {
		fake.messages[m.id] = m
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if r.URL.Path == "/api/v1/messages" || r.URL.Path == "/api/v1/search" {
			inbox := fake.list()
			matching := inbox
			if r.URL.Path == "/api/v1/search" {
				query := r.URL.Query().Get("query")
				recipient, ok := strings.CutPrefix(query, `to:"`)
				if !ok || !strings.HasSuffix(recipient, `"`) || len(recipient) < 2 {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("fake mailpit understands only to:\"address\", got %q", query)})
					return
				}
				recipient = strings.ToLower(strings.TrimSuffix(recipient, `"`))
				matching = nil
				for _, id := range inbox {
					if strings.Contains(strings.ToLower(fake.messages[id].to), recipient) {
						matching = append(matching, id)
					}
				}
			}
			start, limit := 0, 50
			if v := r.URL.Query().Get("start"); v != "" {
				n, err := strconv.Atoi(v)
				if err != nil || n < 0 {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad start"})
					return
				}
				start = n
			}
			if v := r.URL.Query().Get("limit"); v != "" {
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad limit"})
					return
				}
				limit = n
			}
			page := matching[min(start, len(matching)):min(start+limit, len(matching))]
			summaries := make([]map[string]any, 0, len(page))
			for _, id := range page {
				summaries = append(summaries, fake.messages[id].summary())
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"total":          len(inbox),
				"messages_count": len(matching),
				"count":          len(summaries),
				"start":          start,
				"messages":       summaries,
			})
			return
		}
		const prefix = "/api/v1/message/"
		if len(r.URL.Path) > len(prefix) && r.URL.Path[:len(prefix)] == prefix {
			m, ok := fake.messages[r.URL.Path[len(prefix):]]
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "message not found"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ID":   m.id,
				"Text": m.text,
				"HTML": "<p>" + m.text + "</p>",
			})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func always(ids ...string) func() []string {
	return func() []string { return ids }
}

// crowdedInbox is n messages to recipient, all newer than target, followed by
// target: an inbox where target is beyond Mailpit's first page of 50.
func crowdedInbox(recipient string, n int, target mailpitMessage) ([]mailpitMessage, []string) {
	messages := make([]mailpitMessage, 0, n+1)
	inbox := make([]string, 0, n+1)
	for i := range n {
		id := fmt.Sprintf("msg-crowd-%02d", i)
		messages = append(messages, mailpitMessage{id, recipient, "2026-11-14T10:01:00Z", "Your code is ZZZZZ-77777"})
		inbox = append(inbox, id)
	}
	return append(messages, target), append(inbox, target.id)
}

func TestMailbox_AwaitCodeReturnsTheNewestCodeSentToTheAddress(t *testing.T) {
	aliceTarget := mailpitMessage{"msg-alice", "alice@test.com", "2026-11-14T10:00:01Z", "Your code is AAAAA-22222"}
	behindBob, behindBobInbox := crowdedInbox("bob@test.com", 60, aliceTarget)
	// Mailpit's to: search is a substring match, so malice@test.com mail
	// matches to:"alice@test.com" and fills the first search page.
	behindMalice, behindMaliceInbox := crowdedInbox("malice@test.com", 60, aliceTarget)

	tests := []struct {
		name     string
		messages []mailpitMessage
		inbox    []string // newest first
		address  string
		want     string
	}{
		{
			name: "ignores newer mail to another address",
			messages: []mailpitMessage{
				{"msg-bob", "bob@test.com", "2026-11-14T10:00:02Z", "Your code is BBBBB-33333"},
				{"msg-alice", "Alice@Test.com", "2026-11-14T10:00:01Z", "Your code is AAAAA-22222"},
			},
			inbox:   []string{"msg-bob", "msg-alice"},
			address: "alice@test.com",
			want:    "AAAAA-22222",
		},
		{
			name: "newest of two messages to the address",
			messages: []mailpitMessage{
				{"msg-new", "alice@test.com", "2026-11-14T10:00:02Z", "Your code is DDDDD-55555"},
				{"msg-old", "alice@test.com", "2026-11-14T10:00:01Z", "Your code is CCCCC-44444"},
			},
			inbox:   []string{"msg-new", "msg-old"},
			address: "alice@test.com",
			want:    "DDDDD-55555",
		},
		{
			name:     "target beyond the first page behind other recipients' mail",
			messages: behindBob,
			inbox:    behindBobInbox,
			address:  "alice@test.com",
			want:     "AAAAA-22222",
		},
		{
			name:     "target beyond the first search page behind substring-matching recipients",
			messages: behindMalice,
			inbox:    behindMaliceInbox,
			address:  "alice@test.com",
			want:     "AAAAA-22222",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeMailpit(t, tc.messages, always(tc.inbox...))
			mailbox := NewMailbox(srv.URL)
			if mailbox == nil {
				t.Fatalf("NewMailbox returned nil")
			}
			if got := mailbox.AwaitCode(t, tc.address); got != tc.want {
				t.Errorf("AwaitCode(%q) = %q, want %q", tc.address, got, tc.want)
			}
		})
	}
}

func TestMailbox_AwaitCodeDoesNotReturnAConsumedMessageAgain(t *testing.T) {
	messages := []mailpitMessage{
		{"msg-first", "alice@test.com", "2026-11-14T10:00:01Z", "Your code is EEEEE-66666"},
		{"msg-second", "alice@test.com", "2026-11-14T10:00:02Z", "Your code is FFFFF-77777"},
	}

	// Deterministic sequencing, no wall clock: until the first code has been
	// returned only msg-first exists. After that, the next list request still
	// serves ONLY msg-first — so a mailbox that returns "the newest message"
	// without remembering what it consumed hands back the old code — and
	// msg-second is published from the request after.
	var (
		mu            sync.Mutex
		firstReturned bool
		afterFirst    int
	)
	list := func() []string {
		mu.Lock()
		defer mu.Unlock()
		if !firstReturned {
			return []string{"msg-first"}
		}
		afterFirst++
		if afterFirst == 1 {
			return []string{"msg-first"}
		}
		return []string{"msg-second", "msg-first"}
	}
	srv := newFakeMailpit(t, messages, list)

	mailbox := NewMailbox(srv.URL)
	if mailbox == nil {
		t.Fatalf("NewMailbox returned nil")
	}
	if got := mailbox.AwaitCode(t, "alice@test.com"); got != "EEEEE-66666" {
		t.Fatalf("first AwaitCode = %q, want EEEEE-66666", got)
	}

	mu.Lock()
	firstReturned = true
	mu.Unlock()

	if got := mailbox.AwaitCode(t, "alice@test.com"); got != "FFFFF-77777" {
		t.Errorf("second AwaitCode = %q, want FFFFF-77777 (the message sent after the first code was consumed)", got)
	}
}

func TestMailbox_AwaitCodeDoesNotReturnAMessageOlderThanAReturnedOne(t *testing.T) {
	messages := []mailpitMessage{
		{"msg-old", "alice@test.com", "2026-11-14T10:00:01Z", "Your code is CCCCC-44444"},
		{"msg-new", "alice@test.com", "2026-11-14T10:00:02Z", "Your code is DDDDD-55555"},
		{"msg-newest", "alice@test.com", "2026-11-14T10:00:03Z", "Your code is GGGGG-22222"},
	}

	// Both msg-old and msg-new are in the inbox before the first AwaitCode,
	// which returns msg-new. msg-old is stale from then on: the first list
	// request after it serves only those two, so a mailbox that would hand back
	// msg-old returns CCCCC-44444; msg-newest is published from the request after.
	var (
		mu            sync.Mutex
		firstReturned bool
		afterFirst    int
	)
	list := func() []string {
		mu.Lock()
		defer mu.Unlock()
		if !firstReturned {
			return []string{"msg-new", "msg-old"}
		}
		afterFirst++
		if afterFirst == 1 {
			return []string{"msg-new", "msg-old"}
		}
		return []string{"msg-newest", "msg-new", "msg-old"}
	}
	srv := newFakeMailpit(t, messages, list)

	mailbox := NewMailbox(srv.URL)
	if got := mailbox.AwaitCode(t, "alice@test.com"); got != "DDDDD-55555" {
		t.Fatalf("first AwaitCode = %q, want DDDDD-55555", got)
	}

	mu.Lock()
	firstReturned = true
	mu.Unlock()

	if got := mailbox.AwaitCode(t, "alice@test.com"); got != "GGGGG-22222" {
		t.Errorf("second AwaitCode = %q, want GGGGG-22222 (msg-old predates the returned msg-new)", got)
	}
}
