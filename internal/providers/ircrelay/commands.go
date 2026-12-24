package ircrelay

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Refusal is the IRC server's own answer that it did not do what was asked.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return "the IRC server refused: " + r.Reason }

var errorNumeric = regexp.MustCompile(`^[45][0-9][0-9]$`)

// refusal is the server's error in f, or nil. 422 (no message of the day)
// follows every sign-in, and 433 is a failed sign-in, not an answer.
func (f frame) refusal() *Refusal {
	if len(f.args) == 0 || f.cmd != "FAIL" && (!errorNumeric.MatchString(f.cmd) || f.cmd == "422" || f.cmd == "433") {
		return nil
	}
	reason := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(f.args[len(f.args)-1], ""))
	if r := []rune(reason); len(r) > 200 {
		reason = string(r[:200])
	}
	return &Refusal{Reason: reason}
}

// ask sends one command and returns the whole of the server's reply to it. A
// server with labeled-response marks a reply of one line with the label, and
// wraps a longer one in a batch that carries it.
func (w ircWire) ask(command string) ([]frame, error) {
	const label = "ask"
	if err := w.write("@label=" + label + " " + command); err != nil {
		return nil, err
	}
	var batch string
	var out []frame
	for range 4096 {
		f, err := w.next()
		if err != nil {
			return nil, err
		}
		switch {
		case batch == "" && f.tags["label"] == label:
			if f.cmd != "BATCH" || len(f.args) < 2 || !strings.HasPrefix(f.args[0], "+") {
				out = append(out, f)
				return out, f.asError()
			}
			batch = f.args[0][1:]
		case batch == "":
		case f.cmd == "BATCH" && slices.Equal(f.args, []string{"-" + batch}):
			for _, f := range out {
				if err := f.asError(); err != nil {
					return nil, err
				}
			}
			return out, nil
		case f.tags["batch"] == batch:
			out = append(out, f)
		}
	}
	return nil, errProtocol
}

// asError is refusal as an error, so that no refusal is a nil error.
func (f frame) asError() error {
	if r := f.refusal(); r != nil {
		return r
	}
	return nil
}

// Channel is one channel this account can see.
type Channel struct {
	Name    string `json:"name"`
	Topic   string `json:"topic"`
	Members int    `json:"members"`
	Joined  bool   `json:"joined"`
}

// Person is one account on the server. Channels, Idle and AwayMessage are
// known only from Whois.
type Person struct {
	Nick        string   `json:"nick"`
	Account     string   `json:"account,omitempty"`
	Away        bool     `json:"away"`
	AwayMessage string   `json:"away_message,omitempty"`
	Operator    bool     `json:"operator"`
	Channels    []string `json:"channels,omitempty"`
	IdleSeconds *int     `json:"idle_seconds,omitempty"`
}

// Conversation is a channel or a nick this account has history with.
type Conversation struct {
	Name         string    `json:"name"`
	Direct       bool      `json:"direct"`
	LastActivity time.Time `json:"last_activity"`
}

// Status is this account's own place on the server.
type Status struct {
	Person
	Conversations []Conversation `json:"conversations"`
}

func (c *Client) Status(ctx context.Context) (out Status, err error) {
	out.Conversations = []Conversation{}
	err = c.run(ctx, "", 0, func(w ircWire) error {
		if out.Person, err = w.whois(c.account); err != nil {
			return err
		}
		const day = "2006-01-02T15:04:05.000Z"
		replies, err := w.ask("CHATHISTORY TARGETS timestamp=" + time.Now().UTC().AddDate(0, 0, 1).Format(day) +
			" timestamp=2000-01-01T00:00:00.000Z 100")
		if err != nil {
			return err
		}
		for _, f := range replies {
			if f.cmd != "CHATHISTORY" || len(f.args) != 3 || !targetName(f.args[1]) {
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, f.args[2])
			if err != nil {
				continue
			}
			out.Conversations = append(out.Conversations, Conversation{Name: f.args[1], Direct: !isChannel(f.args[1]), LastActivity: at})
		}
		slices.SortFunc(out.Conversations, func(a, b Conversation) int { return b.LastActivity.Compare(a.LastActivity) })
		return nil
	})
	return out, err
}

func (c *Client) Channels(ctx context.Context) (out []Channel, err error) {
	out = []Channel{}
	err = c.run(ctx, "", 0, func(w ircWire) error {
		me, err := w.whois(c.account)
		if err != nil {
			return err
		}
		out, err = w.list("", me.Channels)
		return err
	})
	return out, err
}

// list is the channels this account can see, or the one named.
func (w ircWire) list(name string, joined []string) ([]Channel, error) {
	replies, err := w.ask(strings.TrimSpace("LIST " + name))
	if err != nil {
		return nil, err
	}
	out := []Channel{}
	for _, f := range replies {
		if f.cmd != "322" || len(f.args) != 4 {
			continue
		}
		n, _ := strconv.Atoi(f.args[2])
		out = append(out, Channel{Name: f.args[1], Members: n, Topic: strings.ToValidUTF8(f.args[3], ""),
			Joined: slices.ContainsFunc(joined, func(in string) bool { return strings.EqualFold(in, f.args[1]) })})
	}
	return out, nil
}

func (c *Client) Members(ctx context.Context, channel string) (out []Person, err error) {
	if !channelName.MatchString(channel) {
		return nil, ErrInvalid
	}
	err = c.run(ctx, channel, 0, func(w ircWire) error {
		replies, err := w.ask("WHO " + channel + " %tnfa,7")
		if err != nil {
			return err
		}
		for _, f := range replies {
			if f.cmd != "354" || len(f.args) != 5 || f.args[1] != "7" {
				continue
			}
			flags, account := f.args[3], f.args[4]
			if account == "0" {
				account = ""
			}
			out = append(out, Person{Nick: f.args[2], Account: account, Away: strings.HasPrefix(flags, "G"),
				Operator: strings.ContainsAny(flags, "~&@")})
		}
		if len(out) == 0 {
			return &Refusal{Reason: "no such channel, or you are not in it"}
		}
		return nil
	})
	return out, err
}

func (c *Client) Whois(ctx context.Context, nick string) (out Person, err error) {
	if !ircNick.MatchString(nick) {
		return out, ErrInvalid
	}
	err = c.run(ctx, "", 0, func(w ircWire) error {
		out, err = w.whois(nick)
		return err
	})
	return out, err
}

func (w ircWire) whois(nick string) (out Person, err error) {
	replies, err := w.ask("WHOIS " + nick)
	if err != nil {
		return out, err
	}
	for _, f := range replies {
		if len(f.args) < 3 {
			continue
		}
		switch f.cmd {
		case "311":
			out.Nick = f.args[1]
		case "330":
			out.Account = f.args[2]
		case "301":
			out.Away, out.AwayMessage = true, strings.ToValidUTF8(f.args[2], "")
		case "313":
			out.Operator = true
		case "317":
			if n, err := strconv.Atoi(f.args[2]); err == nil {
				out.IdleSeconds = &n
			}
		case "319":
			for _, ch := range strings.Fields(f.args[2]) {
				out.Channels = append(out.Channels, strings.TrimLeft(ch, "~&@%+"))
			}
		}
	}
	if out.Nick == "" {
		return out, errProtocol
	}
	return out, nil
}

// Join enters a channel. One that this account cannot see is made only when
// create is set, so that a mistyped name does not open a new channel.
func (c *Client) Join(ctx context.Context, channel string, create bool) (out Channel, err error) {
	if !channelName.MatchString(channel) {
		return out, ErrInvalid
	}
	err = c.run(ctx, "", 0, func(w ircWire) error {
		found, err := w.list(channel, nil)
		if err != nil {
			return err
		}
		if len(found) == 0 && !create && !strings.EqualFold(channel, HomeChannel) {
			return &Refusal{Reason: "no channel of that name is visible to you; set create to open it"}
		}
		if _, err := w.ask("JOIN " + channel); err != nil {
			return err
		}
		if found, err = w.list(channel, []string{channel}); err != nil {
			return err
		}
		if len(found) != 1 {
			return errProtocol
		}
		out = found[0]
		return nil
	})
	return out, err
}

func (c *Client) Part(ctx context.Context, channel string) error {
	if !channelName.MatchString(channel) {
		return ErrInvalid
	}
	return c.run(ctx, "", 0, func(w ircWire) error {
		_, err := w.ask("PART " + channel)
		return err
	})
}

// SetTopic replaces a channel's topic; "" clears it.
func (c *Client) SetTopic(ctx context.Context, channel, topic string) error {
	if !channelName.MatchString(channel) || !plainText(topic) {
		return ErrInvalid
	}
	return c.run(ctx, channel, 0, func(w ircWire) error {
		_, err := w.ask("TOPIC " + channel + " :" + topic)
		return err
	})
}

// SetAway marks the account away with a message; "" marks it back.
func (c *Client) SetAway(ctx context.Context, message string) error {
	if !plainText(message) {
		return ErrInvalid
	}
	command := "AWAY"
	if message != "" {
		command += " :" + message
	}
	return c.run(ctx, "", 0, func(w ircWire) error {
		_, err := w.ask(command)
		return err
	})
}

// plainText reports whether s is one line that fits in a command.
func plainText(s string) bool {
	return len(s) <= MaxText && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}
