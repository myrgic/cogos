package ircrelay

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// script answers each expected command, in order, with the lines after it.
func script(steps ...[]string) func(*bufio.Reader, net.Conn) error {
	return func(r *bufio.Reader, w net.Conn) error {
		for _, step := range steps {
			if err := expectIRC(r, step[0]); err != nil {
				return err
			}
			if len(step) > 1 {
				if err := replyIRC(w, step[1:]...); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

func wantRefusal(t *testing.T, err error, reason string) {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) || r.Reason != reason {
		t.Fatalf("err = %v, want refusal %q", err, reason)
	}
}

var whoisRook = []string{"@label=ask WHOIS Rook",
	"@label=ask :irc BATCH +1 labeled-response",
	"@batch=1 :irc 311 Rook Rook ~u host * :Rook",
	"@batch=1 :irc 319 Rook Rook :+#myrgic @#lab",
	"@batch=1 :irc 330 Rook Rook Rook :is logged in as",
	"@batch=1 :irc 317 Rook Rook 12 1798142174 :seconds idle, signon time",
	"@batch=1 :irc 301 Rook Rook :gone fishing",
	"@batch=1 :irc 318 Rook Rook :End of /WHOIS list",
	":irc BATCH -1"}

func TestIRCClientListsChannelsAndPeople(t *testing.T) {
	c := fakeIRCJoin(t, "Rook", "", script(whoisRook, []string{"@label=ask LIST",
		"@label=ask :irc BATCH +2 labeled-response",
		"@batch=2 :irc 322 Rook #myrgic 4 :Welcome",
		":Other!u@h JOIN #myrgic",
		"@batch=2 :irc 322 Rook #open 1 :",
		"@batch=2 :irc 323 Rook :End of LIST",
		":irc BATCH -2"}))
	got, err := c.Channels(context.Background())
	if want := []Channel{{"#myrgic", "Welcome", 4, true}, {"#open", "", 1, false}}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("channels: %+v %v", got, err)
	}

	c = fakeIRC(t, "Rook", script([]string{"@label=ask WHO #myrgic %tnfa,7",
		"@label=ask :irc BATCH +1 labeled-response",
		"@batch=1 :irc 354 Rook 7 Chaz H~r Chaz",
		"@batch=1 :irc 354 Rook 7 Rook G+r Rook",
		"@batch=1 :irc 354 Rook 7 Guest H 0",
		"@batch=1 :irc 315 Rook #myrgic :End of WHO list",
		":irc BATCH -1"}))
	people, err := c.Members(context.Background(), "#myrgic")
	if err != nil || len(people) != 3 || !people[0].Operator || people[0].Away || people[0].Account != "Chaz" ||
		people[1].Operator || !people[1].Away || people[2].Account != "" {
		t.Fatalf("members: %+v %v", people, err)
	}

	c = fakeIRCJoin(t, "Rook", "", script(whoisRook))
	who, err := c.Whois(context.Background(), "Rook")
	if err != nil || who.Account != "Rook" || !who.Away || who.AwayMessage != "gone fishing" ||
		who.IdleSeconds == nil || *who.IdleSeconds != 12 || !slices.Equal(who.Channels, []string{"#myrgic", "#lab"}) {
		t.Fatalf("whois: %+v %v", who, err)
	}
	c = fakeIRCJoin(t, "Rook", "", script([]string{"@label=ask WHOIS Nobody",
		"@label=ask :irc BATCH +1 labeled-response",
		"@batch=1 :irc 401 Rook Nobody :No such nick",
		"@batch=1 :irc 318 Rook Nobody :End of /WHOIS list",
		":irc BATCH -1"}))
	_, err = c.Whois(context.Background(), "Nobody")
	wantRefusal(t, err, "No such nick")
}

// A mistyped name must not open a channel, on the way to a read or by Join.
func TestIRCClientJoinOpensAChannelOnlyWhenAsked(t *testing.T) {
	none := []string{"@label=ask LIST #new", "@label=ask :irc 323 Rook :End of LIST"}
	// After the empty LIST the fake stays on the line, so a JOIN sent without
	// create would reach it.
	var joined atomic.Bool
	c := fakeIRCJoin(t, "Rook", "", func(r *bufio.Reader, w net.Conn) error {
		if err := script(none)(r, w); err != nil {
			return err
		}
		if line, err := r.ReadString('\n'); err == nil && strings.HasPrefix(line, "@label=ask JOIN ") {
			joined.Store(true)
		}
		return nil
	})
	_, err := c.Join(context.Background(), "#new", false)
	wantRefusal(t, err, "no channel of that name is visible to you; set create to open it")
	if joined.Load() {
		t.Fatal("sent JOIN for a channel that is not there, without create")
	}
	c = fakeIRCJoin(t, "Rook", "", script(none,
		[]string{"@label=ask JOIN #new", "@label=ask :Rook!u@h JOIN #new"},
		[]string{"@label=ask LIST #new",
			"@label=ask :irc BATCH +1 labeled-response", "@batch=1 :irc 322 Rook #new 1 :", ":irc BATCH -1"}))
	if got, err := c.Join(context.Background(), "#new", true); err != nil || got != (Channel{"#new", "", 1, true}) {
		t.Fatalf("create: %+v %v", got, err)
	}
	c = fakeIRCJoin(t, "Rook", "", script([]string{"CHATHISTORY LATEST #new * 32",
		":irc FAIL CHATHISTORY INVALID_TARGET LATEST #new :Messages could not be retrieved"}))
	_, err = c.Sync(context.Background(), SyncRequest{Target: "#new"})
	wantRefusal(t, err, "Messages could not be retrieved")
}

func TestIRCClientTopicAwayAndPart(t *testing.T) {
	ctx := context.Background()
	c := fakeIRC(t, "Rook", script([]string{"@label=ask TOPIC #myrgic :new topic",
		"@label=ask :irc 482 Rook #myrgic :You're not a channel operator"}))
	wantRefusal(t, c.SetTopic(ctx, "#myrgic", "new topic"), "You're not a channel operator")
	c = fakeIRCJoin(t, "Rook", "", script([]string{"@label=ask AWAY :at lunch", "@label=ask :irc 306 Rook :away"}))
	if err := c.SetAway(ctx, "at lunch"); err != nil {
		t.Fatal(err)
	}
	c = fakeIRCJoin(t, "Rook", "", script([]string{"@label=ask AWAY", "@label=ask :irc 305 Rook :back"}))
	if err := c.SetAway(ctx, ""); err != nil {
		t.Fatal(err)
	}
	c = fakeIRCJoin(t, "Rook", "", script([]string{"@label=ask PART #lab", "@label=ask :Rook!u@h PART #lab"}))
	if err := c.Part(ctx, "#lab"); err != nil {
		t.Fatal(err)
	}
}

// Nothing a caller passes can carry a second command or argument.
func TestIRCClientCommandsRefuseInjection(t *testing.T) {
	c := &Client{account: "Rook", dial: func(context.Context, string) (net.Conn, error) {
		t.Fatal("an invalid argument reached the server")
		return nil, nil
	}}
	ctx := context.Background()
	for _, bad := range []string{"", "#a b", "#a,#b", "#a\r\nQUIT", "Rook,Chaz", "Rook\r\nQUIT", "*", "$*"} {
		_, whois := c.Whois(ctx, bad)
		_, members := c.Members(ctx, bad)
		_, join := c.Join(ctx, bad, true)
		_, sync := c.Sync(ctx, SyncRequest{Target: bad})
		_, send := c.SendAndObserve(ctx, Entry{Channel: bad, RequestID: req, Text: "hi"})
		for i, err := range []error{whois, members, join, c.Part(ctx, bad), c.SetTopic(ctx, bad, "x"), sync, send} {
			if err == nil {
				t.Errorf("%q: call %d was accepted", bad, i)
			}
		}
	}
	for _, text := range []string{"a\r\nQUIT", "a\x00", strings.Repeat("x", MaxText+1), "\xff"} {
		if !errors.Is(c.SetTopic(ctx, "#lab", text), ErrInvalid) || !errors.Is(c.SetAway(ctx, text), ErrInvalid) {
			t.Errorf("%q was accepted as text", text)
		}
	}
}

// A message to a service is a command to it, not chat.
func TestIRCNeverMessagesAService(t *testing.T) {
	c := &Client{account: "Rook", dial: func(context.Context, string) (net.Conn, error) {
		t.Fatal("a service was messaged")
		return nil, nil
	}}
	for _, name := range []string{"NickServ", "nickserv", "CHANSERV", "HistServ", "HostServ"} {
		relay, _ := fixture(nil)
		relay.Channel, relay.Transport = name, c
		relay.MaySend = func(context.Context, Identity, string) bool { return true }
		if _, err := relay.Send(context.Background(), actor, name, req, "PASSWD x y y"); !errors.Is(err, ErrDenied) {
			t.Errorf("relay to %s: %v", name, err)
		}
		if _, err := c.SendAndObserve(context.Background(), Entry{Channel: name, RequestID: req, Text: "help"}); !errors.Is(err, ErrInvalid) {
			t.Errorf("send to %s: %v", name, err)
		}
		if _, err := c.Sync(context.Background(), SyncRequest{Target: name}); !errors.Is(err, ErrInvalid) {
			t.Errorf("read of %s: %v", name, err)
		}
	}
}

func dm(id, from, to, text string) string {
	return "msgid=" + id + ";time=" + mockAt + ";account=" + from + " :" + from + "!u@h PRIVMSG " + to + " :" + text
}

func TestIRCClientStatusListsConversationsNewestFirst(t *testing.T) {
	c := fakeIRCJoin(t, "Rook", "", func(r *bufio.Reader, w net.Conn) error {
		if err := script(whoisRook)(r, w); err != nil {
			return err
		}
		line, err := r.ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "@label=ask CHATHISTORY TARGETS timestamp=") {
			return errors.New("unexpected mock IRC command")
		}
		return replyIRC(w, "@label=ask :irc BATCH +t draft/chathistory-targets",
			"@batch=t :irc CHATHISTORY TARGETS #myrgic 2026-12-24T19:00:00.000Z",
			"@batch=t :irc CHATHISTORY TARGETS Vroku 2026-12-24T20:00:00.000Z",
			":irc BATCH -t")
	})
	st, err := c.Status(context.Background())
	if err != nil || st.Nick != "Rook" || len(st.Conversations) != 2 || st.Conversations[0].Name != "Vroku" ||
		!st.Conversations[0].Direct || st.Conversations[1].Direct {
		t.Fatalf("status: %+v %v", st, err)
	}
}

func TestIRCClientReadsDirectMessagesOfOnePersonOnly(t *testing.T) {
	c := fakeIRCJoin(t, "Rook", "", script([]string{"CHATHISTORY LATEST Vroku * 32",
		":irc BATCH +h chathistory Vroku",
		"@batch=h;" + dm("one", "Vroku", "Rook", "hi"),
		"@batch=h;" + dm("two", "Rook", "Vroku", "\x01ACTION waves\x01"),
		"@batch=h;" + dm("three", "Cog", "Rook", "another conversation"),
		":irc BATCH -h"}))
	h, err := c.Sync(context.Background(), SyncRequest{Target: "Vroku"})
	if err != nil || len(h.Messages) != 2 || h.Messages[0].Action || !h.Messages[1].Action || h.Messages[1].Text != "waves" || h.Cursor != "two" {
		t.Fatalf("direct messages: %+v %v", h, err)
	}
}

func TestIRCClientPagesBack(t *testing.T) {
	full := []string{"CHATHISTORY LATEST #lab * 32", ":irc BATCH +h chathistory #lab"}
	for i := range historyLimit {
		full = append(full, "@batch=h;"+dm("m"+string(rune('A'+i%26))+string(rune('A'+i/26)), "Vroku", "#lab", "x"))
	}
	c := fakeIRCJoin(t, "Rook", "", script(append(full, ":irc BATCH -h")))
	h, err := c.Sync(context.Background(), SyncRequest{Target: "#lab"})
	if err != nil || !h.Gap || h.Before != "mAA" {
		t.Fatalf("latest: before=%q gap=%v %v", h.Before, h.Gap, err)
	}
	c = fakeIRCJoin(t, "Rook", "", script(
		[]string{"CHATHISTORY AROUND #lab msgid=mAA 3", ":irc BATCH +a chathistory #lab", "@batch=a;" + dm("mAA", "Vroku", "#lab", "x"), ":irc BATCH -a"},
		[]string{"CHATHISTORY BEFORE #lab msgid=mAA 32", ":irc BATCH +b chathistory #lab", "@batch=b;" + dm("first", "Vroku", "#lab", "x"), ":irc BATCH -b"}))
	h, err = c.Sync(context.Background(), SyncRequest{Target: "#lab", Before: "mAA"})
	if err != nil || len(h.Messages) != 1 || h.Before != "" || h.Gap || h.Cursor != "" {
		t.Fatalf("older: %+v %v", h, err)
	}
	for _, bad := range []SyncRequest{{Target: "#lab", Before: "a", After: "b"}, {Target: "#lab", Before: "a", Wait: time.Second},
		{Target: "#lab", Wait: MaxWait + 1}, {Target: "#lab", Wait: -1}} {
		if _, err := c.Sync(context.Background(), bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}

func TestIRCClientWaitsForAMessage(t *testing.T) {
	latest, empty := "CHATHISTORY LATEST Vroku * 32", []string{":irc BATCH +h chathistory Vroku", ":irc BATCH -h"}
	c := fakeIRCJoin(t, "Rook", "", script(
		append([]string{latest}, append(empty, "@"+dm("other", "Cog", "Rook", "not this one"), "@"+dm("new", "Vroku", "Rook", "hi"))...),
		append([]string{latest}, empty...), // delivered, but not in the history yet
		[]string{latest, ":irc BATCH +h chathistory Vroku", "@batch=h;" + dm("new", "Vroku", "Rook", "hi"), ":irc BATCH -h"}))
	c.waits = make(chan struct{}, 1)
	c.slot <- struct{}{} // another call of this account does not hold it up
	h, err := c.Sync(context.Background(), SyncRequest{Target: "Vroku", Wait: 5 * time.Second})
	if err != nil || len(h.Messages) != 1 || h.Cursor != "new" {
		t.Fatalf("wait: %+v %v", h, err)
	}

	c = fakeIRCJoin(t, "Rook", "", func(r *bufio.Reader, w net.Conn) error {
		if err := script(append([]string{latest}, empty...))(r, w); err != nil {
			return err
		}
		_, _ = r.ReadString('\n') // until the client hangs up
		return nil
	})
	c.waits = make(chan struct{}, 1)
	h, err = c.Sync(context.Background(), SyncRequest{Target: "Vroku", Wait: 50 * time.Millisecond})
	if err != nil || len(h.Messages) != 0 || h.Gap {
		t.Fatalf("nothing came: %+v %v", h, err)
	}
}

func TestIRCSendReportsARefusalAndAnAwayRecipient(t *testing.T) {
	send := func(c *Client) Entry {
		t.Helper()
		relay, _ := fixture(nil)
		relay.Channel, relay.Transport = "Vroku", c
		relay.MaySend = func(context.Context, Identity, string) bool { return true }
		got, err := relay.Send(context.Background(), actor, "Vroku", req, "hello")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	line := "@label=" + req + " PRIVMSG Vroku :hello"
	got := send(fakeIRCJoin(t, "Rook", "", script([]string{line, "@label=" + req + " :irc 401 Rook Vroku :No such nick"})))
	if got.State != Refused || got.Reason != "No such nick" || got.IRCMessageID != "" {
		t.Fatalf("refused: %+v", got)
	}
	got = send(fakeIRCJoin(t, "Rook", "", script([]string{line,
		"@label=" + req + " :irc BATCH +1 labeled-response",
		"@batch=1;" + dm("sent", "Rook", "Vroku", "hello"),
		"@batch=1 :irc 301 Rook Vroku :gone fishing",
		":irc BATCH -1"})))
	if got.State != Observed || got.IRCMessageID != "sent" {
		t.Fatalf("away recipient: %+v", got)
	}
}

// A refusal is a settled receipt: the same request ID returns it, unsent.
func TestJournalKeepsARefusal(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	sends := 0
	r := Relay{Channel: "#lab", Journal: LocalJournal{Dir: dir}, MaySend: func(context.Context, Identity, string) bool { return true },
		Transport: wire(func(context.Context, Entry) (string, error) { sends++; return "", &Refusal{Reason: "no"} })}
	for range 2 {
		if e, err := r.Send(context.Background(), actor, "#lab", req, "hello"); err != nil || e.State != Refused || e.Reason != "no" {
			t.Fatalf("receipt: %+v %v", e, err)
		}
	}
	r.Action = true
	if _, err := r.Send(context.Background(), actor, "#lab", req, "hello"); !errors.Is(err, ErrConflict) || sends != 1 {
		t.Fatalf("same text as an action: %v, sends %d", err, sends)
	}
}
