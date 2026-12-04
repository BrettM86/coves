// Package mailer sends plain-text email through an SMTP relay.
//
// Nothing here logs, and no returned error carries the SMTP URL, the
// credentials, the recipient or the body: a relay's reply text can echo the
// recipient, so errors report the SMTP step and reply code only.
package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"net/url"
	"strings"
	"time"
)

// Message is one plain-text email.
type Message struct {
	To, Subject, Body string
}

// Mailer sends one message.
type Mailer interface {
	Send(ctx context.Context, msg Message) error
}

var (
	// ErrQuotaRefused means the relay answered 451.
	ErrQuotaRefused = errors.New("mailer: relay refused the message for quota")
	// ErrRelayUnreachable means the relay could not be reached.
	ErrRelayUnreachable = errors.New("mailer: relay unreachable")
	// ErrRecipientRejected means the relay rejected the recipient with a 5xx.
	ErrRecipientRejected = errors.New("mailer: recipient rejected")
)

// defaultSendTimeout bounds one Send, connection included, when the caller's
// context has no deadline. A variable so tests can shorten it.
var defaultSendTimeout = 30 * time.Second

// dialContext opens the connection to the relay. A variable so tests can
// simulate a relay whose connection attempt never completes.
var dialContext = (&net.Dialer{}).DialContext

// SMTPMailer sends messages through one SMTP relay.
type SMTPMailer struct {
	address    string // host:port
	host       string
	username   string
	password   string
	hasAuth    bool
	requireTLS bool
	from       string
	tlsConfig  *tls.Config
}

// Option customises an SMTPMailer.
type Option func(*SMTPMailer)

// WithTLSConfig sets the TLS configuration used for STARTTLS.
func WithTLSConfig(cfg *tls.Config) Option {
	return func(m *SMTPMailer) { m.tlsConfig = cfg }
}

// NewSMTPMailer builds a mailer for smtpURL sending from fromAddress. The URL
// is smtp://host:port, or smtp://USER:PASSWORD@host:port?requireTLS=true to
// require STARTTLS and authenticate. Errors never repeat the URL, because it
// can hold the password.
func NewSMTPMailer(smtpURL, fromAddress string, opts ...Option) (*SMTPMailer, error) {
	u, err := url.Parse(smtpURL)
	if err != nil {
		return nil, errors.New("mailer: SMTP URL is not a valid URL")
	}
	if u.Scheme != "smtp" {
		return nil, errors.New("mailer: SMTP URL scheme must be smtp")
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("mailer: SMTP URL has no host")
	}
	if strings.ContainsAny(fromAddress, "\r\n<>") || !strings.Contains(fromAddress, "@") {
		return nil, errors.New("mailer: from address is not a plain email address")
	}

	m := &SMTPMailer{host: host, from: fromAddress}
	switch v := u.Query().Get("requireTLS"); v {
	case "", "false":
	case "true":
		m.requireTLS = true
	default:
		return nil, errors.New("mailer: SMTP URL requireTLS must be true or false")
	}
	port := u.Port()
	if port == "" {
		port = "25"
		if m.requireTLS {
			port = "587"
		}
	}
	m.address = net.JoinHostPort(host, port)
	if u.User != nil {
		m.hasAuth = true
		m.username = u.User.Username()
		m.password, _ = u.User.Password()
	}
	for _, opt := range opts {
		opt(m)
	}
	return m, nil
}

// Send delivers msg. A 451 reply at any step is ErrQuotaRefused, a failed
// connection is ErrRelayUnreachable, and a refusal of the address itself at
// RCPT TO (550, 551, 552 or 553 with no enhanced status or a 5.1.x or 5.2.x
// one) is ErrRecipientRejected. Other RCPT TO refusals, such as 530, 503 or
// any 5.7.x, concern the relay's view of Coves and get no sentinel.
func (m *SMTPMailer) Send(ctx context.Context, msg Message) error {
	if strings.ContainsAny(msg.To, "\r\n<>") || strings.ContainsAny(msg.Subject, "\r\n") {
		return errors.New("mailer: recipient or subject contains a forbidden character")
	}

	// The timeout covers the connection attempt as well as the conversation,
	// so a blackholed relay cannot hold Send for the kernel's connect timeout.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultSendTimeout)
		defer cancel()
	}
	deadline, _ := ctx.Deadline()

	conn, err := dialContext(ctx, "tcp", m.address)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRelayUnreachable, err)
	}
	_ = conn.SetDeadline(deadline)
	// A cancelled context ends the conversation instead of waiting for the
	// deadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	client, err := smtp.NewClient(conn, m.host)
	if err != nil {
		_ = conn.Close()
		return classify("greeting", err)
	}
	defer func() { _ = client.Close() }()

	if m.requireTLS {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return errors.New("mailer: relay does not offer STARTTLS and TLS is required")
		}
		if err := client.StartTLS(m.clientTLSConfig()); err != nil {
			return classify("STARTTLS", err)
		}
	}
	if m.hasAuth {
		if err := client.Auth(smtp.PlainAuth("", m.username, m.password, m.host)); err != nil {
			return classify("AUTH", err)
		}
	}
	if err := client.Mail(m.from); err != nil {
		return classify("MAIL FROM", err)
	}
	if err := client.Rcpt(msg.To); err != nil {
		var reply *textproto.Error
		if errors.As(err, &reply) && isRecipientRefusal(reply) {
			return fmt.Errorf("%w: RCPT TO answered %d", ErrRecipientRejected, reply.Code)
		}
		return classify("RCPT TO", err)
	}
	w, err := client.Data()
	if err != nil {
		return classify("DATA", err)
	}
	if _, err := w.Write(m.render(msg)); err != nil {
		_ = w.Close()
		return classify("DATA", err)
	}
	if err := w.Close(); err != nil {
		return classify("end of DATA", err)
	}
	// The message is accepted; a failed QUIT does not undo that.
	_ = client.Quit()
	return nil
}

func (m *SMTPMailer) clientTLSConfig() *tls.Config {
	var cfg *tls.Config
	if m.tlsConfig != nil {
		cfg = m.tlsConfig.Clone()
	} else {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if cfg.ServerName == "" {
		cfg.ServerName = m.host
	}
	return cfg
}

// render builds the plain-text message with CRLF line endings.
func (m *SMTPMailer) render(msg Message) []byte {
	var b strings.Builder
	b.WriteString("From: " + m.from + "\r\n")
	b.WriteString("To: " + msg.To + "\r\n")
	b.WriteString("Subject: " + msg.Subject + "\r\n")
	b.WriteString("Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	b.WriteString("\r\n")
	body := strings.ReplaceAll(msg.Body, "\r\n", "\n")
	b.WriteString(strings.ReplaceAll(body, "\n", "\r\n"))
	if !strings.HasSuffix(body, "\n") {
		b.WriteString("\r\n")
	}
	return []byte(b.String())
}

// isRecipientRefusal reports whether a reply to RCPT TO refuses the recipient
// address itself, as opposed to the sender's authentication, authorisation or
// command sequence.
func isRecipientRefusal(reply *textproto.Error) bool {
	switch reply.Code {
	case 550, 551, 552, 553:
	default:
		return false
	}
	fields := strings.Fields(reply.Msg)
	if len(fields) == 0 {
		return true
	}
	parts := strings.Split(fields[0], ".")
	if len(parts) != 3 || !isDigits(parts[0]) || !isDigits(parts[1]) || !isDigits(parts[2]) {
		// No enhanced status code: trust the basic reply code.
		return true
	}
	return parts[0] == "5" && (parts[1] == "1" || parts[1] == "2")
}

func isDigits(s string) bool {
	if s == "" || len(s) > 3 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// classify maps a failure at one SMTP step to an error that names the step and
// reply code but never the relay's reply text, which can echo the recipient.
func classify(step string, err error) error {
	var reply *textproto.Error
	if errors.As(err, &reply) {
		if reply.Code == 451 {
			return fmt.Errorf("%w: %s answered 451", ErrQuotaRefused, step)
		}
		return fmt.Errorf("mailer: %s answered %d", step, reply.Code)
	}
	// Transport, TLS and client-side auth errors carry no relay reply text.
	return fmt.Errorf("mailer: %s failed: %w", step, err)
}
