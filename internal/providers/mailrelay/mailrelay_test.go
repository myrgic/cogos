package mailrelay

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myrgic/cogos/pkg/substrate/reconcile"
)

type recorded struct {
	eventType string
	data      map[string]interface{}
}

type mockSink struct {
	mu     sync.Mutex
	ledger []recorded
	fail   bool
}

func (m *mockSink) EmitLedgerEvent(t string, d map[string]interface{}) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("ledger down")
	}
	m.ledger = append(m.ledger, recorded{t, d})
	return nil
}

func (m *mockSink) EmitBusEvent(string, string, string, map[string]interface{}) error { return nil }

func (m *mockSink) types() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.ledger))
	for i, r := range m.ledger {
		out[i] = r.eventType
	}
	return out
}

// fakeSender records what reached it and the ledger state at that moment.
type fakeSender struct {
	sink         *mockSink
	sent         []outbound
	ledgerAtSend []string
	err          error
}

func (f *fakeSender) send(_ context.Context, m outbound) error {
	f.sent = append(f.sent, m)
	f.ledgerAtSend = f.sink.types()
	return f.err
}

const testConfig = `from: cog@example.com
from_name: Cog
recipients:
  dot: dot@example.net
sends_per_hour: 2
`

func newTestProvider(t *testing.T, cfg string) (*Provider, *mockSink, *fakeSender) {
	t.Helper()
	root := t.TempDir()
	if cfg != "" {
		if err := os.MkdirAll(filepath.Join(root, ".cog", "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath(root), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := NewProvider()
	sink := &mockSink{}
	fs := &fakeSender{sink: sink}
	p.sender = fs
	p.SetEventSink(sink)
	p.sec.password = "app-password"
	p.sec.once.Do(func() {})
	if _, err := p.LoadConfig(root); err != nil {
		t.Fatal(err)
	}
	return p, sink, fs
}

func TestLoadConfigAbsentIsSuspended(t *testing.T) {
	p, _, _ := newTestProvider(t, "")
	if h := p.Health(); h.Health != reconcile.HealthSuspended {
		t.Fatalf("health = %v, want Suspended", h.Health)
	}
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("err = %v, want ErrDisabled", err)
	}
}

func TestLoadConfigRejectsBadAddress(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, ".cog", "config"), 0o755)
	_ = os.WriteFile(configPath(root), []byte("from: not an address\n"), 0o600)
	if _, err := NewProvider().LoadConfig(root); err == nil {
		t.Fatal("LoadConfig accepted a bad from address")
	}
}

func TestPasswordIsUnsetAfterRead(t *testing.T) {
	t.Setenv(PasswordEnv, " pw ")
	s := &secret{}
	s.load()
	if s.password != "pw" {
		t.Fatalf("password = %q", s.password)
	}
	if _, ok := os.LookupEnv(PasswordEnv); ok {
		t.Fatal("password env var still set after read")
	}
}

func TestSendRecordsBeforeSending(t *testing.T) {
	p, sink, fs := newTestProvider(t, testConfig)
	res, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "wake", Body: "hello Dot"})
	if err != nil {
		t.Fatal(err)
	}
	if len(fs.sent) != 1 {
		t.Fatalf("sent %d messages", len(fs.sent))
	}
	if got := fs.ledgerAtSend; len(got) != 1 || got[0] != EventMessageSending {
		t.Fatalf("ledger at send = %v, want [%s]", got, EventMessageSending)
	}
	if got := sink.types(); len(got) != 2 || got[1] != EventMessageSent {
		t.Fatalf("ledger after = %v", got)
	}
	m := fs.sent[0]
	if m.host != "smtp.gmail.com" || m.port != 465 || m.user != "cog@example.com" || m.password != "app-password" {
		t.Fatalf("outbound = %+v", m)
	}
	if len(res.To) != 1 || res.To[0] != "dot@example.net" || !strings.HasPrefix(res.ID, "mail-") {
		t.Fatalf("result = %+v", res)
	}
	if sink.ledger[0].data["plane"] != "mail" {
		t.Fatal("record lacks plane")
	}
}

func TestSendNotSentWhenRecordFails(t *testing.T) {
	p, sink, fs := newTestProvider(t, testConfig)
	sink.fail = true
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); err == nil {
		t.Fatal("want error")
	}
	if len(fs.sent) != 0 {
		t.Fatal("message sent although the record failed")
	}
}

func TestSendRejectsUndeclaredRecipientAndRateLimits(t *testing.T) {
	p, _, fs := newTestProvider(t, testConfig)
	ctx := context.Background()
	if _, err := p.Send(ctx, SendRequest{To: []string{"someone@else.org"}, Subject: "s", Body: "b"}); err == nil {
		t.Fatal("undeclared recipient accepted")
	}
	// A declared address works, case-insensitively.
	if _, err := p.Send(ctx, SendRequest{To: []string{"DOT@example.net"}, Subject: "s", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Send(ctx, SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Send(ctx, SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("third send err = %v, want ErrRateLimited", err)
	}
	if len(fs.sent) != 2 {
		t.Fatalf("sent %d, want 2", len(fs.sent))
	}
}

func TestSendRejectsHeaderInjection(t *testing.T) {
	p, _, fs := newTestProvider(t, testConfig)
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "hi\r\nBcc: x@y.z", Body: "b"}); err == nil {
		t.Fatal("subject with a line break accepted")
	}
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot@example.net\r\nBcc: x@y.z"}, Subject: "s", Body: "b"}); err == nil {
		t.Fatal("recipient with a line break accepted")
	}
	if len(fs.sent) != 0 {
		t.Fatal("injected message sent")
	}
}

func TestSendFailureIsRecorded(t *testing.T) {
	p, sink, fs := newTestProvider(t, testConfig)
	fs.err = errors.New("535 auth failed")
	res, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"})
	if err == nil || res.ID == "" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if got := sink.types(); len(got) != 2 || got[1] != EventMessageFailed {
		t.Fatalf("ledger = %v", got)
	}
}

func TestBuildMessageEncodesSubjectAndBody(t *testing.T) {
	msg := string(buildMessage("cog@example.com", "Cog", []string{"dot@example.net"}, "Wake ✨", "line one\n.\nlong "+strings.Repeat("x", 100), "mail-1", time.Unix(0, 0)))
	head, body, ok := strings.Cut(msg, "\r\n\r\n")
	if !ok {
		t.Fatal("no header/body split")
	}
	for _, want := range []string{`From: "Cog" <cog@example.com>`, "To: <dot@example.net>", "Subject: =?utf-8?q?", "Message-ID: <mail-1@example.com>", "X-Cog-Relay-Id: mail-1", "Content-Transfer-Encoding: quoted-printable"} {
		if !strings.Contains(head, want) {
			t.Errorf("header lacks %q:\n%s", want, head)
		}
	}
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(decoded), "line one") || !strings.Contains(string(decoded), strings.Repeat("x", 100)) {
		t.Fatalf("body round trip lost text: %q", decoded)
	}
}

// TestSMTPSenderOverTLS drives the production sender against a scripted
// implicit-TLS SMTP server.
func TestSMTPSenderOverTLS(t *testing.T) {
	ts := httptest.NewUnstartedServer(nil)
	ts.StartTLS()
	serverTLS := ts.TLS.Clone()
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	ts.Close()

	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var (
		mu       sync.Mutex
		commands []string
		data     strings.Builder
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		write := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
		write("220 fake ESMTP")
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if inData {
				if line == "." {
					inData = false
					write("250 queued")
					continue
				}
				mu.Lock()
				data.WriteString(line + "\n")
				mu.Unlock()
				continue
			}
			mu.Lock()
			commands = append(commands, line)
			mu.Unlock()
			switch {
			case strings.HasPrefix(line, "EHLO"):
				write("250-fake")
				write("250 AUTH PLAIN")
			case strings.HasPrefix(line, "AUTH PLAIN"):
				write("235 ok")
			case strings.HasPrefix(line, "MAIL FROM"), strings.HasPrefix(line, "RCPT TO"):
				write("250 ok")
			case line == "DATA":
				inData = true
				write("354 go")
			case line == "QUIT":
				write("221 bye")
				return
			default:
				write("250 ok")
			}
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	s := &smtpSender{tlsConfig: &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}}
	msg := buildMessage("cog@example.com", "", []string{"dot@example.net"}, "s", "hi\n.\nend", "mail-2", time.Now())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.send(ctx, outbound{host: "127.0.0.1", port: port, user: "cog@example.com", password: "pw", from: "cog@example.com", to: []string{"dot@example.net"}, data: msg}); err != nil {
		t.Fatal(err)
	}
	<-done
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(commands, "\n")
	for _, want := range []string{"AUTH PLAIN", "MAIL FROM:<cog@example.com>", "RCPT TO:<dot@example.net>", "DATA", "QUIT"} {
		if !strings.Contains(joined, want) {
			t.Errorf("server never saw %q in:\n%s", want, joined)
		}
	}
	if !strings.Contains(data.String(), "X-Cog-Relay-Id: mail-2") {
		t.Errorf("data lacks relay id header:\n%s", data.String())
	}
	// A lone "." body line is dot-stuffed on the wire, so DATA did not end early.
	if !strings.Contains(data.String(), "..") {
		t.Errorf("lone dot was not stuffed:\n%s", data.String())
	}
}
