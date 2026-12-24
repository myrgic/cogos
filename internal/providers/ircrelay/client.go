package ircrelay

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

var packetID = regexp.MustCompile(`^[A-Za-z0-9_+/=-]{1,128}$`)
var ircNick = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,23}$`)

const historyLimit = 32

var capabilities = []string{"account-tag", "batch", "draft/chathistory", "echo-message", "labeled-response", "message-tags", "sasl", "server-time"}

var errProtocol = errors.New("private IRC protocol unavailable")

// Client is one private IRC identity. NewClient accepts loopback TLS only, with
// a deployment-owned CA rather than the platform's public trust store.
type Client struct {
	address string
	account string
	pass    string
	dial    func(context.Context, string) (net.Conn, error)
	slot    chan struct{}
}

func NewClient(address, serverName string, pem []byte, account, password string) (*Client, error) {
	host, port, err := net.SplitHostPort(address)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.IsLoopback() || port == "" || serverName == "" || !ircNick.MatchString(account) ||
		password == "" || len(password) > 1024 || strings.ContainsRune(password, 0) {
		return nil, errProtocol
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errProtocol
	}
	d := tls.Dialer{Config: &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12}}
	return &Client{address: address, account: account, pass: password, slot: make(chan struct{}, 1),
		dial: func(ctx context.Context, addr string) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", addr)
		}}, nil
}

type Message struct {
	ID      string    `json:"id"`
	Time    time.Time `json:"time"`
	Nick    string    `json:"nick"`
	Account string    `json:"account,omitempty"`
	Text    string    `json:"text"`
}

type History struct {
	Messages []Message `json:"messages"`
	Cursor   string    `json:"cursor"`
	More     bool      `json:"more"`
	Gap      bool      `json:"gap"`
}

type frame struct {
	tags   map[string]string
	prefix string
	cmd    string
	args   []string
}

func readFrame(line string) (f frame) {
	if block, rest, ok := strings.Cut(line, " "); ok && strings.HasPrefix(block, "@") {
		f.tags = map[string]string{}
		for _, item := range strings.Split(block[1:], ";") {
			k, v, _ := strings.Cut(item, "=")
			f.tags[k] = v
		}
		line = rest
	}
	line = strings.TrimLeft(line, " ")
	if strings.HasPrefix(line, ":") {
		pre, rest, ok := strings.Cut(line, " ")
		if !ok {
			return frame{}
		}
		f.prefix, line = pre[1:], rest
	}
	core, tail, trailing := strings.Cut(strings.TrimLeft(line, " "), " :")
	fields := strings.Fields(core)
	if len(fields) == 0 {
		return frame{}
	}
	f.cmd, f.args = fields[0], fields[1:]
	if trailing {
		f.args = append(f.args, tail)
	}
	return f
}

func (f frame) nick() string {
	n, _, _ := strings.Cut(f.prefix, "!")
	return n
}

func (f frame) message(channel string) (Message, bool) {
	if f.cmd != "PRIVMSG" || len(f.args) != 2 || !strings.EqualFold(f.args[0], channel) ||
		!packetID.MatchString(f.tags["msgid"]) || !ircNick.MatchString(f.tags["account"]) || f.nick() == "" || !utf8.ValidString(f.args[1]) {
		return Message{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, f.tags["time"])
	if err != nil {
		return Message{}, false
	}
	return Message{ID: f.tags["msgid"], Time: t, Nick: f.nick(), Account: f.tags["account"], Text: f.args[1]}, true
}

type ircWire struct {
	c net.Conn
	s *bufio.Scanner
}

func (w ircWire) write(s string) error {
	if strings.ContainsAny(s, "\r\n\x00") {
		return errProtocol
	}
	n, err := w.c.Write([]byte(s + "\r\n"))
	if err != nil || n != len(s)+2 {
		return errProtocol
	}
	return nil
}

func (w ircWire) next() (frame, error) {
	for w.s.Scan() {
		f := readFrame(w.s.Text())
		if f.cmd == "PING" && len(f.args) == 1 {
			if err := w.write("PONG :" + f.args[0]); err != nil {
				return frame{}, err
			}
			continue
		}
		return f, nil
	}
	return frame{}, errProtocol
}

func (w ircWire) until(command string, accept func(frame) bool) error {
	for range 128 {
		f, err := w.next()
		if err != nil {
			return err
		}
		if f.cmd == command && accept(f) {
			return nil
		}
		if f.cmd == "ERROR" || f.cmd == "FAIL" || f.cmd == "433" ||
			f.cmd == "471" || f.cmd == "473" || f.cmd == "474" || f.cmd == "475" ||
			f.cmd == "904" || f.cmd == "905" || f.cmd == "906" || f.cmd == "907" ||
			(f.cmd == "CAP" && len(f.args) > 1 && f.args[1] == "NAK") {
			return errProtocol
		}
	}
	return errProtocol
}

func (c *Client) run(ctx context.Context, channel string, action func(ircWire) error) error {
	if !channelName.MatchString(channel) {
		return ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	select {
	case c.slot <- struct{}{}:
		defer func() { <-c.slot }()
	case <-ctx.Done():
		return errProtocol
	}
	conn, err := c.dial(ctx, c.address)
	if err != nil {
		return errProtocol
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return errProtocol
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), 16384)
	w := ircWire{conn, scanner}
	if err := c.identify(w, channel); err != nil {
		return err
	}
	return action(w)
}

func (c *Client) identify(w ircWire, channel string) error {
	for _, line := range []string{"CAP LS 302", "NICK " + c.account, "USER stage 0 * :Stage IRC",
		"CAP REQ :" + strings.Join(capabilities, " ")} {
		if err := w.write(line); err != nil {
			return err
		}
	}
	if err := w.until("CAP", func(f frame) bool {
		if len(f.args) != 3 || f.args[1] != "ACK" {
			return false
		}
		has := strings.Fields(f.args[2])
		for _, cap := range capabilities {
			if !slices.Contains(has, cap) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	if err := w.write("AUTHENTICATE PLAIN"); err != nil {
		return err
	}
	if err := w.until("AUTHENTICATE", func(f frame) bool { return slices.Equal(f.args, []string{"+"}) }); err != nil {
		return err
	}
	payload := base64.StdEncoding.EncodeToString([]byte("\x00" + c.account + "\x00" + c.pass))
	for len(payload) >= 400 {
		if err := w.write("AUTHENTICATE " + payload[:400]); err != nil {
			return err
		}
		payload = payload[400:]
	}
	if payload == "" {
		payload = "+"
	}
	if err := w.write("AUTHENTICATE " + payload); err != nil {
		return err
	}
	if err := w.until("903", func(frame) bool { return true }); err != nil {
		return err
	}
	if err := w.write("CAP END"); err != nil {
		return err
	}
	if err := w.until("001", func(f frame) bool { return len(f.args) > 0 && strings.EqualFold(f.args[0], c.account) }); err != nil {
		return err
	}
	if err := w.write("JOIN " + channel); err != nil {
		return err
	}
	return w.until("JOIN", func(f frame) bool {
		// An always-on account is in the channel already: the server replays its
		// JOIN when this connection attaches, without an account tag. SASL (903)
		// and the nick in 001 have already tied this connection to the account.
		account, tagged := f.tags["account"]
		return len(f.args) >= 1 && strings.EqualFold(f.args[0], channel) &&
			strings.EqualFold(f.nick(), c.account) && (!tagged || strings.EqualFold(account, c.account))
	})
}

// SendAndObserve implements the journal-guarded Transport for the selected
// actor. Only this connection's labeled echo can complete the attempt.
func (c *Client) SendAndObserve(ctx context.Context, e Entry) (string, error) {
	if !requestID.MatchString(e.RequestID) || !utf8.ValidString(e.Text) || len(e.Text) > 320 {
		return "", ErrInvalid
	}
	var id string
	err := c.run(ctx, e.Channel, func(w ircWire) error {
		if err := w.write("@label=" + e.RequestID + " PRIVMSG " + e.Channel + " :" + e.Text); err != nil {
			return err
		}
		return w.until("PRIVMSG", func(f frame) bool {
			msg, ok := f.message(e.Channel)
			if !ok || f.tags["label"] != e.RequestID || msg.Text != e.Text ||
				!strings.EqualFold(msg.Account, c.account) || !strings.EqualFold(msg.Nick, c.account) {
				return false
			}
			id = msg.ID
			return true
		})
	})
	return id, err
}

func (c *Client) Sync(ctx context.Context, channel, cursor string) (out History, err error) {
	if cursor != "" && !packetID.MatchString(cursor) {
		return out, ErrInvalid
	}
	out.Messages = []Message{}
	err = c.run(ctx, channel, func(w ircWire) error {
		if cursor != "" {
			near, _, e := w.history(channel, "AROUND", "msgid="+cursor, 3)
			if e != nil || !slices.ContainsFunc(near, func(m Message) bool { return m.ID == cursor }) {
				// Do not advance a receipt across an unverifiable gap. A caller
				// may explicitly start at the latest visible window instead.
				if e != nil {
					return e
				}
				out.Cursor, out.Gap = cursor, true
				return nil
			}
		}
		mode, at := "LATEST", "*"
		if cursor != "" {
			mode, at = "AFTER", "msgid="+cursor
		}
		msgs, seen, e := w.history(channel, mode, at, historyLimit)
		if e != nil {
			return e
		}
		out.Cursor, out.More = cursor, cursor != "" && seen == historyLimit
		out.Gap = cursor == "" && seen == historyLimit
		for _, m := range msgs {
			out.Messages = append(out.Messages, m)
			out.Cursor = m.ID
		}
		// If a full batch contains no advancing displayable message, reporting
		// more pages would give the client a non-advancing cursor loop.
		if out.More && out.Cursor == cursor {
			out.More, out.Gap = false, true
		}
		return nil
	})
	return out, err
}

func (w ircWire) history(channel, mode, at string, limit int) ([]Message, int, error) {
	if err := w.write(fmt.Sprintf("CHATHISTORY %s %s %s %d", mode, channel, at, limit)); err != nil {
		return nil, 0, err
	}
	var batch string
	if err := w.until("BATCH", func(f frame) bool {
		if len(f.args) != 3 || !strings.HasPrefix(f.args[0], "+") ||
			f.args[1] != "chathistory" || !strings.EqualFold(f.args[2], channel) {
			return false
		}
		batch = f.args[0][1:]
		return packetID.MatchString(batch)
	}); err != nil {
		return nil, 0, err
	}
	var messages []Message
	seen := 0
	ids := map[string]bool{}
	for range 128 {
		f, err := w.next()
		if err != nil {
			return nil, 0, err
		}
		if f.cmd == "BATCH" && slices.Equal(f.args, []string{"-" + batch}) {
			return messages, seen, nil
		}
		if f.tags["batch"] != batch {
			continue
		}
		seen++
		if seen > limit {
			return nil, 0, errProtocol
		}
		if m, ok := f.message(channel); ok && !ids[m.ID] {
			ids[m.ID] = true
			messages = append(messages, m)
		}
	}
	return nil, 0, errProtocol
}
