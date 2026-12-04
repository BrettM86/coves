package testkit

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// mailboxTimeout bounds how long AwaitCode waits for the PDS' email to reach
// the catcher.
const mailboxTimeout = 30 * time.Second

// mailCodePattern is the @atproto/pds email token format (two groups of five
// base32 characters), used for both email confirmation and password reset.
var mailCodePattern = regexp.MustCompile(`[A-Z2-7]{5}-[A-Z2-7]{5}`)

// signupCodePattern is the AppView's signup verification code: six digits
// standing alone.
var signupCodePattern = regexp.MustCompile(`\b[0-9]{6}\b`)

// Mailbox reads messages delivered to the test stack's mail catcher (Mailpit).
//
// It remembers the messages it has returned a code from, so a test that asks
// for a confirmation code and then a reset code for the same address gets the
// second email, not the first one again (or any email older than the first).
type Mailbox struct {
	client *XRPCClient

	mu       sync.Mutex
	consumed map[string]bool
}

// NewMailbox returns a Mailbox reading the mail catcher API at baseURL.
func NewMailbox(baseURL string) *Mailbox {
	return &Mailbox{
		client:   NewXRPCClient(trimURL(baseURL)),
		consumed: map[string]bool{},
	}
}

type mailpitRecipient struct {
	Address string `json:"Address"`
}

// mailpitSearchPageSize is how many messages AwaitCode asks Mailpit for per
// search page; Mailpit's own default is 50.
const mailpitSearchPageSize = 50

type mailpitList struct {
	MessagesCount int `json:"messages_count"`
	Messages      []struct {
		ID string             `json:"ID"`
		To []mailpitRecipient `json:"To"`
	} `json:"messages"`
}

type mailpitMessageBody struct {
	From mailpitRecipient `json:"From"`
	Text string           `json:"Text"`
	HTML string           `json:"HTML"`
}

// AwaitCode waits for a new message to address and returns the code it carries.
//
// It searches Mailpit for to:"address", following pages, so mail to other
// recipients cannot push the target out of view, and takes the newest message
// addressed exactly to address (case-insensitive; Mailpit's to: search also
// matches addresses that merely contain it). That message is "new" if this
// Mailbox has not returned it before; while the newest is one already returned,
// AwaitCode keeps waiting, so an older message never comes back as a stale
// code. The test fails if no new message arrives within the timeout, or if
// that message carries no code.
func (m *Mailbox) AwaitCode(t TestingT, address string) string {
	t.Helper()
	code, _ := m.awaitMessage(t, address, mailCodePattern)
	return code
}

// AwaitSignupCode waits for a new message to address, as AwaitCode does, and
// returns the six-digit signup verification code it carries and the message's
// From address.
func (m *Mailbox) AwaitSignupCode(t TestingT, address string) (code, from string) {
	t.Helper()
	return m.awaitMessage(t, address, signupCodePattern)
}

// awaitMessage waits for a new message to address whose text matches pattern
// and returns the match and the message's From address.
func (m *Mailbox) awaitMessage(t TestingT, address string, pattern *regexp.Regexp) (code, from string) {
	t.Helper()
	var lastSeen int
	WaitFor(t, mailboxTimeout, func() (bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), defaultXRPCTimeout)
		defer cancel()

		newestID, matched, err := m.newestMessageTo(ctx, address)
		if err != nil {
			return false, err
		}
		lastSeen = matched
		if newestID == "" {
			return false, nil
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		if m.consumed[newestID] {
			return false, nil
		}
		var body mailpitMessageBody
		if err := m.client.Get(ctx, "/api/v1/message/"+url.PathEscape(newestID), &body); err != nil {
			return false, err
		}
		found := pattern.FindString(body.Text)
		if found == "" {
			found = pattern.FindString(body.HTML)
		}
		if found == "" {
			return false, fmt.Errorf("newest new message %s to %s carries no code", newestID, address)
		}
		m.consumed[newestID] = true
		code = found
		from = body.From.Address
		return true, nil
	}, WithDescription("a new email to %s in the mail catcher", address),
		WithDiagnostics(func() string {
			return fmt.Sprintf("last search for to:%q matched %d messages", address, lastSeen)
		}))
	return code, from
}

// newestMessageTo returns the ID of the newest message addressed exactly to
// address ("" if there is none) and how many messages Mailpit's to:"address"
// search matched.
func (m *Mailbox) newestMessageTo(ctx context.Context, address string) (string, int, error) {
	for start := 0; ; {
		query := url.Values{
			"query": {`to:"` + address + `"`},
			"limit": {strconv.Itoa(mailpitSearchPageSize)},
			"start": {strconv.Itoa(start)},
		}
		var page mailpitList
		if err := m.client.Get(ctx, "/api/v1/search?"+query.Encode(), &page); err != nil {
			return "", 0, fmt.Errorf("searching mail catcher for %s: %w", address, err)
		}
		for _, msg := range page.Messages { // Mailpit lists newest first
			if addressedTo(msg.To, address) {
				return msg.ID, page.MessagesCount, nil
			}
		}
		start += len(page.Messages)
		if len(page.Messages) == 0 || start >= page.MessagesCount {
			return "", page.MessagesCount, nil
		}
	}
}

func addressedTo(recipients []mailpitRecipient, address string) bool {
	for _, r := range recipients {
		if strings.EqualFold(r.Address, address) {
			return true
		}
	}
	return false
}
