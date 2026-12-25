package ircrelay

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fakeIRC(t *testing.T, name string, work func(*bufio.Reader, net.Conn) error) *Client {
	t.Helper()
	return fakeIRCJoin(t, name, "@account="+name+" :"+name+"!stage@localhost JOIN #myrgic", work)
}

func fakeIRCJoin(t *testing.T, name, join string, work func(*bufio.Reader, net.Conn) error) *Client {
	t.Helper()
	return &Client{account: name, pass: "synthetic-password", slot: make(chan struct{}, 1), waits: make(chan struct{}, 1),
		dial: func(context.Context, string) (net.Conn, error) {
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				_ = server.SetDeadline(time.Now().Add(5 * time.Second))
				r := bufio.NewReader(server)
				if e := fakeIRCAuth(r, server, name, join); e != nil {
					t.Errorf("mock registration: %v", e)
					return
				}
				if e := work(r, server); e != nil {
					t.Errorf("mock operation: %v", e)
				}
			}()
			return client, nil
		}}
}

func expectIRC(r *bufio.Reader, want string) error {
	got, err := r.ReadString('\n')
	if err != nil || got != want+"\r\n" {
		// No sent credentials in diagnostics, even for a synthetic test.
		return errors.New("unexpected mock IRC command")
	}
	return nil
}

func replyIRC(w net.Conn, lines ...string) error {
	_, err := fmt.Fprint(w, strings.Join(lines, "\r\n")+"\r\n")
	return err
}

func fakeIRCAuth(r *bufio.Reader, w net.Conn, name, join string) error {
	for _, want := range []string{"CAP LS 302", "NICK " + name, "USER stage 0 * :Stage IRC", "CAP REQ :" + strings.Join(capabilities, " ")} {
		if err := expectIRC(r, want); err != nil {
			return err
		}
	}
	if err := replyIRC(w, ":irc CAP * LS :"+strings.Join(capabilities, " "), ":irc CAP "+name+" ACK :"+strings.Join(capabilities, " ")); err != nil {
		return err
	}
	if err := expectIRC(r, "AUTHENTICATE PLAIN"); err != nil {
		return err
	}
	if err := replyIRC(w, "AUTHENTICATE +"); err != nil {
		return err
	}
	if err := expectIRC(r, "AUTHENTICATE "+base64.StdEncoding.EncodeToString([]byte("\x00"+name+"\x00synthetic-password"))); err != nil {
		return err
	}
	if err := replyIRC(w, ":irc 903 "+name+" :SASL authentication successful"); err != nil {
		return err
	}
	if err := expectIRC(r, "CAP END"); err != nil {
		return err
	}
	if err := replyIRC(w, ":irc 001 "+name+" :Welcome"); err != nil {
		return err
	}
	if join == "" { // nothing about the home channel: no JOIN
		return nil
	}
	if err := expectIRC(r, "JOIN #myrgic"); err != nil {
		return err
	}
	return replyIRC(w, join)
}

const mockAt = "2026-12-17T20:12:00.000Z"

func TestIRCClientUsesTwoSASLAccountsAndCorrelatedEcho(t *testing.T) {
	for _, account := range []string{"Chaz", "CogDot"} {
		t.Run(account, func(t *testing.T) {
			c := fakeIRC(t, account, func(r *bufio.Reader, w net.Conn) error {
				if err := expectIRC(r, "@label="+req+" PRIVMSG #myrgic :hello"); err != nil {
					return err
				}
				return replyIRC(w,
					"@label="+req+";msgid=wrong;time="+mockAt+";account=Other :"+account+"!u@h PRIVMSG #myrgic :hello",
					"@label=wrong;msgid=wrong2;time="+mockAt+";account="+account+" :"+account+"!u@h PRIVMSG #myrgic :hello",
					"@label="+req+";msgid=server-42;time="+mockAt+";account="+account+" :"+account+"!u@h PRIVMSG #myrgic :hello")
			})
			got, err := c.SendAndObserve(context.Background(), Entry{Channel: "#myrgic", RequestID: req, Text: "hello"})
			if err != nil || got != "server-42" {
				t.Fatalf("echo: %q, %v", got, err)
			}
		})
	}
}

// An always-on account's JOIN is replayed on attach with no account tag. One
// that names another account is still not this seat's.
func TestIRCClientAcceptsReplayedJoinOnly(t *testing.T) {
	empty := func(r *bufio.Reader, w net.Conn) error {
		if err := expectIRC(r, "CHATHISTORY LATEST #myrgic * 32"); err != nil {
			return err
		}
		return replyIRC(w, ":irc BATCH +h chathistory #myrgic", ":irc BATCH -h")
	}
	c := fakeIRCJoin(t, "Rook", "@time="+mockAt+" :Rook!~u@h JOIN #myrgic", empty)
	if _, err := c.Sync(context.Background(), SyncRequest{Target: "#myrgic"}); err != nil {
		t.Fatalf("replayed join: %v", err)
	}
	// The fake goes on to answer CHATHISTORY, so only the JOIN check can
	// refuse: a client that took any tagged JOIN would read history here.
	var asked atomic.Bool
	refused := func(r *bufio.Reader, w net.Conn) error {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil // the client hung up after the JOIN: refused there
		}
		if line == "CHATHISTORY LATEST #myrgic * 32\r\n" {
			asked.Store(true)
			return replyIRC(w, ":irc BATCH +h chathistory #myrgic", ":irc BATCH -h")
		}
		return nil
	}
	c = fakeIRCJoin(t, "Rook", "@account=Other :Rook!~u@h JOIN #myrgic", refused)
	// The client waits for its own JOIN, which never comes: bound the wait.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := c.Sync(ctx, SyncRequest{Target: "#myrgic"}); err == nil {
		t.Fatal("a join tagged with another account was accepted")
	}
	if asked.Load() {
		t.Fatal("the client read history after a join tagged with another account")
	}
}

func TestIRCClientWrongSenderLeavesJournalUnknownAndNeverReplays(t *testing.T) {
	c := fakeIRC(t, "CogDot", func(r *bufio.Reader, w net.Conn) error {
		if err := expectIRC(r, "@label="+req+" PRIVMSG #myrgic :hello"); err != nil {
			return err
		}
		return replyIRC(w, "@label="+req+";msgid=wrong;time="+mockAt+";account=Chaz :Chaz!u@h PRIVMSG #myrgic :hello")
	})
	relay, _ := fixture(nil)
	relay.Transport = c
	first, err := relay.Send(context.Background(), actor, "#myrgic", req, "hello")
	if err != nil || first.State != Uncertain || first.IRCMessageID != "" {
		t.Fatalf("first receipt: %+v %v", first, err)
	}
	c.dial = func(context.Context, string) (net.Conn, error) {
		t.Fatal("a repeated attempt opened another connection")
		return nil, nil
	}
	second, err := relay.Send(context.Background(), actor, "#myrgic", req, "hello")
	if err != nil || second != first {
		t.Fatalf("replay: %+v %v", second, err)
	}
}

func TestIRCClientHistoryReturnsDistinctAccountsAndDetectsLostCursor(t *testing.T) {
	c := fakeIRC(t, "Chaz", func(r *bufio.Reader, w net.Conn) error {
		if err := expectIRC(r, "CHATHISTORY LATEST #myrgic * 32"); err != nil {
			return err
		}
		return replyIRC(w,
			":irc BATCH +h chathistory #myrgic",
			"@batch=h;msgid=first;time="+mockAt+";account=Chaz :Chaz!u@h PRIVMSG #myrgic :hello",
			"@batch=h;msgid=second;time="+mockAt+";account=CogDot :CogDot!u@h PRIVMSG #myrgic :hi",
			"@batch=h;msgid=repeated;time="+mockAt+";account=Other :Other!u@h PRIVMSG #unrelated :hidden",
			":irc BATCH -h")
	})
	h, err := c.Sync(context.Background(), SyncRequest{Target: "#myrgic"})
	if err != nil || len(h.Messages) != 2 || h.Messages[0].Account != "Chaz" ||
		h.Messages[1].Account != "CogDot" || h.Cursor != "second" || h.Gap {
		t.Fatalf("history: %+v %v", h, err)
	}
	stale := fakeIRC(t, "Chaz", func(r *bufio.Reader, w net.Conn) error {
		if err := expectIRC(r, "CHATHISTORY AROUND #myrgic msgid=second 3"); err != nil {
			return err
		}
		return replyIRC(w, ":irc BATCH +h chathistory #myrgic", ":irc BATCH -h")
	})
	h, err = stale.Sync(context.Background(), SyncRequest{Target: "#myrgic", After: "second"})
	if err != nil || !h.Gap || h.Cursor != "second" || h.More || len(h.Messages) != 0 {
		t.Fatalf("lost history cursor: %+v %v", h, err)
	}
}

func TestIRCClientRefusesNonLoopback(t *testing.T) {
	for _, addr := range []string{"192.0.2.11:6697", "irc.example.test:6697", "0.0.0.0:6697", "[::]:6697"} {
		if c, err := NewClient(addr, "irc.test", nil, "Chaz", "synthetic"); c != nil || err == nil {
			t.Errorf("admitted %s", addr)
		}
	}
}
