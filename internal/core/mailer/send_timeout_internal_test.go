package mailer

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

// A relay whose connection attempt never completes (firewalled port, wrong
// host) must not hold Send past defaultSendTimeout when the caller's context
// has no deadline. The dial hook blocks until its context ends, as a
// blackholed TCP connect does, so Send returns only if the dial context
// carries the timeout.
func TestSMTPMailer_Send_DialHonoursDefaultTimeout(t *testing.T) {
	previousTimeout, previousDial := defaultSendTimeout, dialContext
	t.Cleanup(func() { defaultSendTimeout, dialContext = previousTimeout, previousDial })
	defaultSendTimeout = 100 * time.Millisecond

	release := make(chan struct{})
	defer close(release)
	dialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return nil, errors.New("test released the hanging dial")
		}
	}

	m, err := NewSMTPMailer("smtp://relay.invalid:25", "no-reply@coves.test")
	if err != nil {
		t.Fatalf("NewSMTPMailer: %v", err)
	}

	result := make(chan error, 1)
	go func() {
		result <- m.Send(context.Background(), Message{To: "someone@example.net", Subject: "s", Body: "b"})
	}()
	select {
	case sendErr := <-result:
		if !errors.Is(sendErr, ErrRelayUnreachable) {
			t.Errorf("Send error = %v, want ErrRelayUnreachable", sendErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Send still dialling 2s after a %v default timeout; the dial is not bounded", defaultSendTimeout)
	}
}
