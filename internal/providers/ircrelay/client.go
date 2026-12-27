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
	// waits bounds the calls that hold a connection open for new messages, so
	// they never keep the account's other calls out of slot.
	waits chan struct{}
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
	return &Client{address: address, account: account, pass: password, slot: make(chan struct{}, 1), waits: make(chan struct{}, 4),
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
	// Action marks a "/me" line; Text is then the action alone.
	Action bool `json:"action,omitempty"`
}

type History struct {
	Messages []Message `json:"messages"`
	Cursor   string    `json:"cursor"`
	More     bool      `json:"more"`
	Gap      bool      `json:"gap"`
	// Before is set when older messages may exist: the SyncRequest.Before that
	// reads the page before this one.
	Before string `json:"before,omitempty"`
}

// SyncRequest reads one conversation: a channel, or the direct messages with
// one nick. After and Before are server message IDs and exclude each other;
// with neither, the latest window is read. Wait, up to MaxWait, holds a call
// that found nothing new until a message arrives.
type SyncRequest struct {
	Target, After, Before string
	Wait                  time.Duration
}

// MaxWait keeps a waiting call under the proxies' idle timeouts.
const MaxWait = 25 * time.Second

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

// between reports whether f is part of the conversation target has with self.
func (f frame) between(target, self string) bool {
	if len(f.args) == 0 {
		return false
	}
	if isChannel(target) {
		return strings.EqualFold(f.args[0], target)
	}
	return strings.EqualFold(f.args[0], target) && strings.EqualFold(f.nick(), self) ||
		strings.EqualFold(f.args[0], self) && strings.EqualFold(f.nick(), target)
}

func (f frame) message(target, self string) (Message, bool) {
	if f.cmd != "PRIVMSG" || len(f.args) != 2 || !f.between(target, self) ||
		!packetID.MatchString(f.tags["msgid"]) || !ircNick.MatchString(f.tags["account"]) || f.nick() == "" || !utf8.ValidString(f.args[1]) {
		return Message{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, f.tags["time"])
	if err != nil {
		return Message{}, false
	}
	m := Message{ID: f.tags["msgid"], Time: t, Nick: f.nick(), Account: f.tags["account"], Text: f.args[1]}
	if body, ok := strings.CutPrefix(m.Text, actionPrefix); ok {
		m.Text, m.Action = strings.TrimSuffix(body, "\x01"), true
	}
	return m, true
}

const actionPrefix = "\x01ACTION "

type ircWire struct {
	c net.Conn
	s *bufio.Scanner
	// live, when set, notes a message that arrives outside any batch, even
	// while another reply is being read.
	live *liveWatch
}

type liveWatch struct {
	match func(frame) bool
	seen  bool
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
		if w.live != nil && f.tags["batch"] == "" && w.live.match(f) {
			w.live.seen = true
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
		if e := f.refusal(); e != nil {
			return e
		}
		if f.cmd == "ERROR" || f.cmd == "433" ||
			f.cmd == "904" || f.cmd == "905" || f.cmd == "906" || f.cmd == "907" ||
			(f.cmd == "CAP" && len(f.args) > 1 && f.args[1] == "NAK") {
			return errProtocol
		}
	}
	return errProtocol
}

// run signs in, and hands action the connection. target is the conversation
// the action is about, checked by the caller, or "" for none.
func (c *Client) run(ctx context.Context, target string, wait time.Duration, action func(ircWire) error) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second+wait)
	defer cancel()
	slot := c.slot
	if wait > 0 {
		slot = c.waits
	}
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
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
	w := ircWire{c: conn, s: scanner}
	if err := c.identify(w, target); err != nil {
		return err
	}
	return action(w)
}

func (c *Client) identify(w ircWire, target string) error {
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
	// Only the home channel is joined on the way. Any other is joined by Join:
	// a JOIN of a mistyped name would make that channel.
	if !strings.EqualFold(target, HomeChannel) {
		return nil
	}
	if err := w.write("JOIN " + target); err != nil {
		return err
	}
	return w.until("JOIN", func(f frame) bool {
		// An always-on account is in the channel already: the server replays its
		// JOIN when this connection attaches, without an account tag. SASL (903)
		// and the nick in 001 have already tied this connection to the account.
		account, tagged := f.tags["account"]
		return len(f.args) >= 1 && strings.EqualFold(f.args[0], target) &&
			strings.EqualFold(f.nick(), c.account) && (!tagged || strings.EqualFold(account, c.account))
	})
}

// SendAndObserve implements the journal-guarded Transport for the selected
// actor. Only this connection's labeled echo can complete the attempt.
func (c *Client) SendAndObserve(ctx context.Context, e Entry) (string, error) {
	if !targetName(e.Channel) || !requestID.MatchString(e.RequestID) || !plainText(e.Text) {
		return "", ErrInvalid
	}
	text := e.Text
	if e.Action {
		text = actionPrefix + text + "\x01"
	}
	var id string
	err := c.run(ctx, e.Channel, 0, func(w ircWire) error {
		if err := w.write("@label=" + e.RequestID + " PRIVMSG " + e.Channel + " :" + text); err != nil {
			return err
		}
		// A reply of several lines (the recipient is away) carries the label on
		// its batch, not on the echo.
		batch := ""
		for range 128 {
			f, err := w.next()
			if err != nil {
				return err
			}
			if f.tags["label"] != e.RequestID && (batch == "" || f.tags["batch"] != batch) {
				continue
			}
			if f.cmd == "BATCH" && len(f.args) > 1 && strings.HasPrefix(f.args[0], "+") {
				batch = f.args[0][1:]
				continue
			}
			if e := f.refusal(); e != nil {
				return e
			}
			msg, ok := f.message(e.Channel, c.account)
			if ok && msg.Text == e.Text && msg.Action == e.Action &&
				strings.EqualFold(msg.Account, c.account) && strings.EqualFold(msg.Nick, c.account) {
				id = msg.ID
				return nil
			}
		}
		return errProtocol
	})
	return id, err
}

func (c *Client) Sync(ctx context.Context, in SyncRequest) (out History, err error) {
	if !targetName(in.Target) || in.After != "" && !packetID.MatchString(in.After) || in.Before != "" && !packetID.MatchString(in.Before) ||
		in.After != "" && in.Before != "" || in.Wait < 0 || in.Wait > MaxWait || in.Wait > 0 && in.Before != "" {
		return out, ErrInvalid
	}
	out.Messages = []Message{}
	err = c.run(ctx, in.Target, in.Wait, func(w ircWire) error {
		until := time.Now().Add(in.Wait)
		if in.Wait > 0 {
			w.live = &liveWatch{match: func(f frame) bool { _, ok := f.message(in.Target, c.account); return ok }}
		}
		if at := in.After + in.Before; at != "" {
			near, e := c.history(w, in.Target, "AROUND", "msgid="+at, 3)
			if e != nil || !near.ids[at] {
				// Do not advance a receipt across an unverifiable gap. A caller
				// may explicitly start at the latest visible window instead.
				if e != nil {
					return e
				}
				out.Cursor, out.Gap = in.After, true
				return nil
			}
		}
		mode, at := "LATEST", "*"
		if in.After != "" {
			mode, at = "AFTER", "msgid="+in.After
		} else if in.Before != "" {
			mode, at = "BEFORE", "msgid="+in.Before
		}
		settle := 0
		for {
			if w.live != nil {
				w.live.seen = false
			}
			page, e := c.history(w, in.Target, mode, at, historyLimit)
			if e != nil {
				return e
			}
			full := page.seen == historyLimit
			out.Messages = append(out.Messages, page.messages...)
			if in.Before != "" {
				if full && page.oldest != in.Before {
					out.Before = page.oldest
				}
				return nil
			}
			out.Cursor, out.More = in.After, in.After != "" && full
			out.Gap = in.After == "" && full
			if out.Gap {
				out.Before = page.oldest
			}
			if n := len(page.messages); n > 0 {
				out.Cursor = page.messages[n-1].ID
			}
			// If a full batch contains no advancing displayable message, reporting
			// more pages would give the client a non-advancing cursor loop.
			if out.More && out.Cursor == in.After {
				out.More, out.Gap = false, true
			}
			if len(out.Messages) > 0 || full || in.Wait == 0 {
				return nil
			}
			// The server delivers a message just before its history has it.
			if settle > 0 {
				settle--
				time.Sleep(50 * time.Millisecond)
				continue
			}
			if arrived, e := w.wait(until); e != nil || !arrived {
				return e
			}
			settle = 20
		}
	})
	return out, err
}

// wait reads until the live watch has seen a message, or until the deadline.
// The connection is of no further use once it has reported false.
func (w ircWire) wait(until time.Time) (arrived bool, err error) {
	if err := w.c.SetReadDeadline(until); err != nil {
		return false, errProtocol
	}
	for !w.live.seen {
		if _, err := w.next(); err != nil {
			var timeout net.Error
			if errors.As(w.s.Err(), &timeout) && timeout.Timeout() && !time.Now().Before(until) {
				return false, nil
			}
			return false, err
		}
	}
	if err := w.c.SetReadDeadline(time.Now().Add(8 * time.Second)); err != nil {
		return false, errProtocol
	}
	return true, nil
}

type historyPage struct {
	messages []Message
	seen     int    // entries the server returned, shown here or not
	oldest   string // ID of the first of them that has one
	ids      map[string]bool
}

func (c *Client) history(w ircWire, target, mode, at string, limit int) (page historyPage, err error) {
	if err := w.write(fmt.Sprintf("CHATHISTORY %s %s %s %d", mode, target, at, limit)); err != nil {
		return historyPage{}, err
	}
	var batch string
	if err := w.until("BATCH", func(f frame) bool {
		if len(f.args) != 3 || !strings.HasPrefix(f.args[0], "+") ||
			f.args[1] != "chathistory" || !strings.EqualFold(f.args[2], target) {
			return false
		}
		batch = f.args[0][1:]
		return packetID.MatchString(batch)
	}); err != nil {
		return historyPage{}, err
	}
	page.ids = map[string]bool{}
	for range 128 {
		f, err := w.next()
		if err != nil {
			return historyPage{}, err
		}
		if f.cmd == "BATCH" && slices.Equal(f.args, []string{"-" + batch}) {
			return page, nil
		}
		if f.tags["batch"] != batch {
			continue
		}
		page.seen++
		if page.seen > limit {
			return historyPage{}, errProtocol
		}
		id := f.tags["msgid"]
		if !packetID.MatchString(id) || page.ids[id] {
			continue
		}
		page.ids[id] = true
		if page.oldest == "" {
			page.oldest = id
		}
		if m, ok := f.message(target, c.account); ok {
			page.messages = append(page.messages, m)
		}
	}
	return historyPage{}, errProtocol
}
