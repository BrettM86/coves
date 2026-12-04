package mailer_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/mailer"
)

// The SMTP mailer against a fake relay on loopback that speaks just enough
// SMTP to script each answer: what the relay receives, when STARTTLS happens
// relative to AUTH, how each refusal is classified, and that nothing logged
// carries the password, the recipient or the body.

const (
	smtpFrom      = "no-reply@coves.test"
	smtpRecipient = "rcpt-sentinel-m2@example.net"
	smtpBody      = "body-sentinel-Kp4 your code is 042917"
	smtpUser      = "smtp-user-q4"
	smtpPassword  = "smtp-pass-sentinel-Z8r"
)

// smtpScript configures the fake relay. Each reply override, when set, is the
// full reply line (e.g. "451 4.3.0 try later") for that step.
type smtpScript struct {
	startTLS bool // advertise and accept STARTTLS
	auth     bool // advertise AUTH PLAIN LOGIN

	authReply    string
	mailReply    string
	rcptReply    string
	dataEndReply string
}

// smtpSeen is what the fake relay received. Every field is recorded before
// the relay replies, so once the client has its reply the record is complete.
type smtpSeen struct {
	startTLS      bool
	authSeen      bool
	authUnderTLS  bool
	authUser      string
	authPassword  string
	mailFrom      string
	rcptTo        []string
	data          string
	dataCommanded bool
}

type smtpFakeRelay struct {
	script   smtpScript
	tlsConf  *tls.Config
	listener net.Listener

	mu   sync.Mutex
	seen smtpSeen
}

// snapshot returns a copy of what the relay has received so far.
func (r *smtpFakeRelay) snapshot() smtpSeen {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := r.seen
	seen.rcptTo = append([]string(nil), r.seen.rcptTo...)
	return seen
}

// smtpTestCerts returns a server TLS config with a self-signed certificate for
// 127.0.0.1 and a client TLS config that trusts only that certificate.
func smtpTestCerts(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fake relay"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	server = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	client = &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"}
	return server, client
}

func startSMTPFakeRelay(t *testing.T, script smtpScript, serverTLS *tls.Config) *smtpFakeRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	r := &smtpFakeRelay{script: script, tlsConf: serverTLS, listener: ln}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				r.serve(conn)
			}()
		}
	}()
	return r
}

func (r *smtpFakeRelay) port() int {
	return r.listener.Addr().(*net.TCPAddr).Port
}

func (r *smtpFakeRelay) serve(conn net.Conn) {
	tp := textproto.NewConn(conn)
	underTLS := false
	reply := func(line string) bool {
		return tp.PrintfLine("%s", line) == nil
	}
	orDefault := func(override, def string) string {
		if override != "" {
			return override
		}
		return def
	}
	if !reply("220 fake.relay ESMTP") {
		return
	}
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO", "HELO":
			lines := []string{"250-fake.relay"}
			if r.script.startTLS && !underTLS {
				lines = append(lines, "250-STARTTLS")
			}
			if r.script.auth {
				lines = append(lines, "250-AUTH PLAIN LOGIN")
			}
			lines = append(lines, "250-8BITMIME", "250 HELP")
			for _, l := range lines {
				if !reply(l) {
					return
				}
			}
		case "STARTTLS":
			if !r.script.startTLS || underTLS {
				reply("502 5.5.1 not supported")
				continue
			}
			r.mu.Lock()
			r.seen.startTLS = true
			r.mu.Unlock()
			if !reply("220 2.0.0 ready to start TLS") {
				return
			}
			tlsConn := tls.Server(conn, r.tlsConf)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			tp = textproto.NewConn(tlsConn)
			underTLS = true
		case "AUTH":
			user, pass, ok := r.readAuth(tp, arg)
			if !ok {
				return
			}
			r.mu.Lock()
			r.seen.authSeen = true
			r.seen.authUnderTLS = underTLS
			r.seen.authUser = user
			r.seen.authPassword = pass
			r.mu.Unlock()
			if !reply(orDefault(r.script.authReply, "235 2.7.0 authenticated")) {
				return
			}
		case "MAIL":
			r.mu.Lock()
			r.seen.mailFrom = smtpAngle(arg)
			r.mu.Unlock()
			if !reply(orDefault(r.script.mailReply, "250 2.1.0 ok")) {
				return
			}
		case "RCPT":
			r.mu.Lock()
			r.seen.rcptTo = append(r.seen.rcptTo, smtpAngle(arg))
			r.mu.Unlock()
			if !reply(orDefault(r.script.rcptReply, "250 2.1.5 ok")) {
				return
			}
		case "DATA":
			r.mu.Lock()
			r.seen.dataCommanded = true
			r.mu.Unlock()
			if !reply("354 end data with <CR><LF>.<CR><LF>") {
				return
			}
			raw, err := tp.ReadDotBytes()
			if err != nil {
				return
			}
			r.mu.Lock()
			r.seen.data = string(raw)
			r.mu.Unlock()
			if !reply(orDefault(r.script.dataEndReply, "250 2.0.0 queued")) {
				return
			}
		case "RSET", "NOOP":
			if !reply("250 2.0.0 ok") {
				return
			}
		case "QUIT":
			reply("221 2.0.0 bye")
			return
		default:
			if !reply("502 5.5.2 unknown command") {
				return
			}
		}
	}
}

// readAuth reads an AUTH PLAIN or AUTH LOGIN exchange and returns the
// credentials the client sent.
func (r *smtpFakeRelay) readAuth(tp *textproto.Conn, arg string) (user, pass string, ok bool) {
	mech, initial, _ := strings.Cut(arg, " ")
	decode := func(s string) string {
		b, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
		return string(b)
	}
	next := func(prompt string) (string, bool) {
		if tp.PrintfLine("334 %s", prompt) != nil {
			return "", false
		}
		line, err := tp.ReadLine()
		return line, err == nil
	}
	switch strings.ToUpper(mech) {
	case "PLAIN":
		if initial == "" {
			line, ok := next("")
			if !ok {
				return "", "", false
			}
			initial = line
		}
		parts := strings.SplitN(decode(initial), "\x00", 3)
		if len(parts) == 3 {
			return parts[1], parts[2], true
		}
		return "", "", true
	case "LOGIN":
		var u string
		if initial != "" {
			u = decode(initial)
		} else {
			line, ok := next(base64.StdEncoding.EncodeToString([]byte("Username:")))
			if !ok {
				return "", "", false
			}
			u = decode(line)
		}
		line, ok := next(base64.StdEncoding.EncodeToString([]byte("Password:")))
		if !ok {
			return "", "", false
		}
		return u, decode(line), true
	}
	return "", "", true
}

func smtpAngle(arg string) string {
	start := strings.Index(arg, "<")
	end := strings.Index(arg, ">")
	if start < 0 || end < start {
		return arg
	}
	return arg[start+1 : end]
}

// smtpLockedBuffer collects log output from any goroutine.
type smtpLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *smtpLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *smtpLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureSMTPLogs sends slog's default logger and the standard log package to
// one buffer for the rest of the test. Tests that use it must not run in
// parallel.
func captureSMTPLogs(t *testing.T) *smtpLockedBuffer {
	t.Helper()
	buf := &smtpLockedBuffer{}
	prevSlog := slog.Default()
	prevOut := log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	log.SetOutput(buf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevOut)
	})
	return buf
}

// smtpHasHeader reports whether the message's header block has a header named
// name whose value starts with valuePrefix (both case-insensitive).
func smtpHasHeader(data, name, valuePrefix string) bool {
	head, _, _ := strings.Cut(strings.ReplaceAll(data, "\r\n", "\n"), "\n\n")
	sc := bufio.NewScanner(strings.NewReader(head))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if ok && strings.EqualFold(strings.TrimSpace(k), name) &&
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), strings.ToLower(valuePrefix)) {
			return true
		}
	}
	return false
}

// B3: delivery, STARTTLS before AUTH, refusing to send without TLS when it is
// required, and the classification of every refusal.
func TestSMTPMailer_Send(t *testing.T) {
	const (
		wantDelivered = iota // Send succeeds and the relay holds the message
		wantRefusedNoTLS
		wantQuota
		wantUnreachable
		wantRecipient
		wantOther
	)
	cases := []struct {
		name        string
		script      smtpScript
		closedPort  bool
		credentials bool
		requireTLS  bool
		want        int
	}{
		{name: "plain relay delivers", want: wantDelivered},
		{
			name:        "STARTTLS then AUTH delivers",
			script:      smtpScript{startTLS: true, auth: true},
			credentials: true, requireTLS: true, want: wantDelivered,
		},
		{
			name:        "TLS required but relay offers no STARTTLS",
			script:      smtpScript{auth: true},
			credentials: true, requireTLS: true, want: wantRefusedNoTLS,
		},
		{name: "451 at MAIL FROM", script: smtpScript{mailReply: "451 4.3.0 daily quota exceeded"}, want: wantQuota},
		{name: "451 after DATA", script: smtpScript{dataEndReply: "451 4.3.0 try again later"}, want: wantQuota},
		{name: "closed port", closedPort: true, want: wantUnreachable},
		{name: "550 at RCPT TO", script: smtpScript{rcptReply: "550 5.1.1 no such user"}, want: wantRecipient},
		{name: "550 without enhanced status at RCPT TO", script: smtpScript{rcptReply: "550 No such user"}, want: wantRecipient},
		{name: "553 5.1.3 at RCPT TO", script: smtpScript{rcptReply: "553 5.1.3 bad recipient address syntax"}, want: wantRecipient},
		// Refusals at RCPT TO that are about Coves's own setup, not the address.
		{name: "530 at RCPT TO", script: smtpScript{rcptReply: "530 5.7.0 Authentication required"}, want: wantOther},
		{name: "550 5.7.1 at RCPT TO", script: smtpScript{rcptReply: "550 5.7.1 Relaying denied"}, want: wantOther},
		{name: "554 5.7.1 at RCPT TO", script: smtpScript{rcptReply: "554 5.7.1 sender domain not authorised"}, want: wantOther},
		{name: "503 at RCPT TO", script: smtpScript{rcptReply: "503 5.5.1 bad sequence of commands"}, want: wantOther},
		{name: "451 at RCPT TO", script: smtpScript{rcptReply: "451 4.3.0 rate limited"}, want: wantQuota},
		{
			name:        "535 at AUTH",
			script:      smtpScript{startTLS: true, auth: true, authReply: "535 5.7.8 authentication failed"},
			credentials: true, requireTLS: true, want: wantOther,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSMTPLogs(t)
			serverTLS, clientTLS := smtpTestCerts(t)

			var relay *smtpFakeRelay
			var port int
			if tc.closedPort {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatalf("listen: %v", err)
				}
				port = ln.Addr().(*net.TCPAddr).Port
				_ = ln.Close()
			} else {
				relay = startSMTPFakeRelay(t, tc.script, serverTLS)
				port = relay.port()
			}

			url := fmt.Sprintf("smtp://127.0.0.1:%d", port)
			if tc.credentials {
				url = fmt.Sprintf("smtp://%s:%s@127.0.0.1:%d", smtpUser, smtpPassword, port)
			}
			if tc.requireTLS {
				url += "?requireTLS=true"
			}
			m, err := mailer.NewSMTPMailer(url, smtpFrom, mailer.WithTLSConfig(clientTLS))
			if err != nil {
				t.Fatalf("NewSMTPMailer: %v", err)
			}
			if m == nil {
				t.Fatalf("NewSMTPMailer returned a nil mailer")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			sendErr := m.Send(ctx, mailer.Message{To: smtpRecipient, Subject: "Your Coves code", Body: smtpBody})

			switch tc.want {
			case wantDelivered:
				if sendErr != nil {
					t.Fatalf("Send error = %v, want delivery", sendErr)
				}
				seen := relay.snapshot()
				if seen.mailFrom != smtpFrom {
					t.Errorf("MAIL FROM = %q, want %q", seen.mailFrom, smtpFrom)
				}
				if len(seen.rcptTo) != 1 || seen.rcptTo[0] != smtpRecipient {
					t.Errorf("RCPT TO = %v, want [%s]", seen.rcptTo, smtpRecipient)
				}
				if !smtpHasHeader(seen.data, "Content-Type", "text/plain") {
					t.Errorf("DATA has no text/plain Content-Type header:\n%s", seen.data)
				}
				if !strings.Contains(seen.data, smtpBody) {
					t.Errorf("DATA does not hold the body:\n%s", seen.data)
				}
				if tc.credentials {
					if !seen.startTLS || !seen.authSeen || !seen.authUnderTLS {
						t.Errorf("STARTTLS %v, AUTH %v, AUTH under TLS %v; want STARTTLS before AUTH",
							seen.startTLS, seen.authSeen, seen.authUnderTLS)
					}
					if seen.authUser != smtpUser || seen.authPassword != smtpPassword {
						t.Errorf("relay saw different credentials than the URL holds")
					}
				}
			case wantRefusedNoTLS:
				if sendErr == nil {
					t.Fatalf("Send error = nil, want a refusal to send without STARTTLS")
				}
				seen := relay.snapshot()
				authSeen, dataCommanded := seen.authSeen, seen.dataCommanded
				if authSeen || dataCommanded {
					t.Errorf("relay received AUTH %v, DATA %v; want neither without TLS", authSeen, dataCommanded)
				}
			case wantQuota:
				if !errors.Is(sendErr, mailer.ErrQuotaRefused) {
					t.Errorf("Send error = %v, want ErrQuotaRefused", sendErr)
				}
			case wantUnreachable:
				if !errors.Is(sendErr, mailer.ErrRelayUnreachable) {
					t.Errorf("Send error = %v, want ErrRelayUnreachable", sendErr)
				}
			case wantRecipient:
				if !errors.Is(sendErr, mailer.ErrRecipientRejected) {
					t.Errorf("Send error = %v, want ErrRecipientRejected", sendErr)
				}
			case wantOther:
				if sendErr == nil {
					t.Fatalf("Send error = nil, want an unclassified failure")
				}
				for _, sentinel := range []error{mailer.ErrQuotaRefused, mailer.ErrRelayUnreachable, mailer.ErrRecipientRejected} {
					if errors.Is(sendErr, sentinel) {
						t.Errorf("Send error = %v, classified as %v; want none of the three", sendErr, sentinel)
					}
				}
			}

			out := logs.String()
			for _, sentinel := range []string{smtpPassword, smtpRecipient, smtpBody} {
				if strings.Contains(out, sentinel) {
					t.Errorf("log output contains %q:\n%s", sentinel, out)
				}
			}
		})
	}
}

// NewSMTPMailer rejects a bad URL or from address, and no error repeats the
// URL, which can hold the SMTP password.
func TestNewSMTPMailer_RejectsInvalidConfiguration(t *testing.T) {
	const passwordSentinel = "url-pass-sentinel-W3x"
	cases := []struct {
		name, smtpURL, from string
	}{
		{name: "non-smtp scheme", smtpURL: "http://u:" + passwordSentinel + "@relay.test:25", from: smtpFrom},
		{name: "missing host", smtpURL: "smtp://u:" + passwordSentinel + "@:25", from: smtpFrom},
		{name: "unknown requireTLS value", smtpURL: "smtp://u:" + passwordSentinel + "@relay.test:587?requireTLS=yes", from: smtpFrom},
		{name: "from address with CRLF", smtpURL: "smtp://relay.test:25", from: "no-reply@coves.test\r\nBcc: x@example.net"},
		{name: "from address without @", smtpURL: "smtp://relay.test:25", from: "no-reply"},
		{name: "malformed URL with password", smtpURL: "smtp://u:" + passwordSentinel + "@ho st:25", from: smtpFrom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := mailer.NewSMTPMailer(tc.smtpURL, tc.from)
			if err == nil {
				t.Fatalf("NewSMTPMailer returned no error, want an error")
			}
			if strings.Contains(err.Error(), passwordSentinel) {
				t.Errorf("NewSMTPMailer error repeats the SMTP password: %v", err)
			}
		})
	}
}
