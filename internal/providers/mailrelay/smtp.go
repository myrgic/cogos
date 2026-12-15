package mailrelay

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// sender is the SMTP seam, so tests can stand in for the server.
type sender interface {
	send(ctx context.Context, m outbound) error
}

// outbound is one message ready for the wire.
type outbound struct {
	host     string
	port     int
	user     string
	password string
	from     string
	to       []string
	data     []byte
}

// smtpSender speaks SMTP over implicit TLS (port 465).
type smtpSender struct {
	// tlsConfig overrides the client TLS config in tests.
	tlsConfig *tls.Config
}

const smtpTimeout = 30 * time.Second

func (s *smtpSender) send(ctx context.Context, m outbound) error {
	addr := net.JoinHostPort(m.host, strconv.Itoa(m.port))
	cfg := s.tlsConfig
	if cfg == nil {
		cfg = &tls.Config{ServerName: m.host, MinVersion: tls.VersionTLS12}
	}
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: smtpTimeout}, Config: cfg}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("connect %s: %w", addr, err)
	}
	deadline := time.Now().Add(smtpTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	c, err := smtp.NewClient(conn, m.host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp greeting: %w", err)
	}
	defer c.Close()
	if err := c.Auth(smtp.PlainAuth("", m.user, m.password, m.host)); err != nil {
		// A server may echo the AUTH payload; Send scrubs it before the
		// error is recorded.
		return fmt.Errorf("smtp auth: %w", err)
	}
	if err := c.Mail(m.from); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	for _, rcpt := range m.to {
		if err := c.Rcpt(rcpt); err != nil {
			return fmt.Errorf("smtp rcpt %s: %w", rcpt, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err := w.Write(m.data); err != nil {
		_ = w.Close()
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp end of data: %w", err)
	}
	return c.Quit()
}

// buildMessage renders a plain-text message. Header values have already been
// checked for line breaks; the subject is MIME-encoded and the body is
// quoted-printable, so no caller text can start a new header or end DATA.
func buildMessage(from, fromName string, to []string, subject, body, id string, now time.Time) []byte {
	var b bytes.Buffer
	fromAddr := (&mail.Address{Name: fromName, Address: from}).String()
	toAddrs := make([]string, len(to))
	for i, a := range to {
		toAddrs[i] = (&mail.Address{Address: a}).String()
	}
	domain := from[strings.LastIndex(from, "@")+1:]
	header := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	header("From", fromAddr)
	header("To", strings.Join(toAddrs, ", "))
	header("Subject", mime.QEncoding.Encode("utf-8", subject))
	header("Date", now.UTC().Format(time.RFC1123Z))
	header("Message-ID", "<"+id+"@"+domain+">")
	header("X-Cog-Relay-Id", id)
	header("MIME-Version", "1.0")
	header("Content-Type", `text/plain; charset="utf-8"`)
	header("Content-Transfer-Encoding", "quoted-printable")
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(&b)
	_, _ = qp.Write([]byte(strings.ReplaceAll(body, "\r\n", "\n")))
	_ = qp.Close()
	return b.Bytes()
}
