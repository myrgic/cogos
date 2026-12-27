// Package ircrelay defines the private IRC relay's delivery boundary.
// No routes, daemon, or credentials are enabled by this package.
package ircrelay

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

var (
	ErrDenied   = errors.New("IRC relay access denied")
	ErrInvalid  = errors.New("invalid IRC message or request ID")
	ErrConflict = errors.New("request ID already used for different content")
)

type State string

const (
	// Pending is recorded before touching IRC. If the process disappears
	// after claiming, Pending is unresolved and must never auto-resend.
	Pending   State = "pending"
	Observed  State = "observed"
	Uncertain State = "outcome_unknown"
	// Refused is the server's own answer to this attempt: it was not delivered.
	Refused State = "refused"
)

type Entry struct {
	Channel, Principal, Seat, RequestID, Text string
	State                                     State
	IRCMessageID                              string
	// Action sends Text as a "/me" line. Reason is why a Refused attempt was.
	Action bool   `json:",omitempty"`
	Reason string `json:",omitempty"`
}

type Identity struct {
	Principal, Seat string
}

// Journal must atomically and durably claim the (channel, principal, seat,
// request ID) tuple before returning claimed=true. The channel (a channel or a
// nick) is compared by foldTarget, as IRC names are case-insensitive: one
// request ID to #lab and to #LAB is one attempt. A duplicate returns the
// existing entry and never grants another claim. An ambiguous journal error
// must not be reported as a successful claim. Observe must preserve terminal
// evidence and cannot reopen an attempt for sending.
type Journal interface {
	Claim(context.Context, Entry) (existing Entry, claimed bool, err error)
	Observe(context.Context, Entry) error
}

// Transport sends one message from the configured relay account. A nonempty
// IRC message ID means a matching server echo was observed on the wire; a
// successful socket write or an arbitrary inbound PRIVMSG is not evidence.
type Transport interface {
	SendAndObserve(context.Context, Entry) (ircMessageID string, err error)
}

// Relay separates the identity decision from the user's message fields.
// MaySend must use a verified kernel actor, not a client-asserted identity.
type Relay struct {
	Channel   string
	Action    bool // send as a "/me" line
	MaySend   func(context.Context, Identity, string) bool
	Journal   Journal
	Transport Transport
}

// MaxText is the longest message, topic or away message, in bytes.
const MaxText = 320

var requestID = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,80}$`)
var channelName = regexp.MustCompile(`^#[A-Za-z0-9_-]{1,48}$`)

// HomeChannel is the shared channel every seat is in. The client joins it on
// its own; any other channel is joined on request.
const HomeChannel = "#myrgic"

func isChannel(target string) bool { return strings.HasPrefix(target, "#") }

// targetName reports whether target is a channel or a person's nick, and so
// safe to put in a command. A service's nick is neither: a message to NickServ
// or ChanServ is a command, which could change the seat's own password or drop
// its account.
func targetName(target string) bool {
	return channelName.MatchString(target) ||
		ircNick.MatchString(target) && !strings.HasSuffix(strings.ToLower(target), "serv")
}

// foldTarget is target in the case a Journal keys it by. A target that
// passed targetName is ASCII letters, digits, '_', '-' and a leading '#', so
// ASCII lowercase is the server's casemapping too (rfc1459 differs only on
// []\~, which no target may hold) and agrees with the client's EqualFold.
func foldTarget(target string) string {
	b := []byte(target)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

var seatName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)

// Send is one user-initiated plain message, not a raw IRC command. The byte limit
// leaves room for the command, channel, and the relay's attribution prefix.
func (r Relay) Send(ctx context.Context, who Identity, channel, id, text string) (Entry, error) {
	if r.MaySend == nil || r.Journal == nil || r.Transport == nil ||
		who.Principal == "" || !seatName.MatchString(who.Seat) ||
		!targetName(r.Channel) || channel != r.Channel ||
		!r.MaySend(ctx, who, channel) {
		return Entry{}, ErrDenied
	}
	if !requestID.MatchString(id) || !plainText(text) ||
		strings.TrimSpace(text) == "" {
		return Entry{}, ErrInvalid
	}
	attempt := Entry{Channel: channel, Principal: who.Principal, Seat: who.Seat,
		RequestID: id, Text: text, Action: r.Action, State: Pending}
	existing, claimed, err := r.Journal.Claim(ctx, attempt)
	if err != nil {
		return Entry{}, err
	}
	if !claimed {
		if existing.Text != text || existing.Action != r.Action {
			return Entry{}, ErrConflict
		}
		return existing, nil
	}
	echo, sendErr := r.Transport.SendAndObserve(ctx, attempt)
	var refusal *Refusal
	if sendErr == nil && echo != "" {
		attempt.State, attempt.IRCMessageID = Observed, echo
	} else if errors.As(sendErr, &refusal) {
		attempt.State, attempt.Reason = Refused, refusal.Reason
	} else {
		attempt.State = Uncertain
	}
	if err := r.Journal.Observe(ctx, attempt); err != nil {
		// The claim was already recorded. Losing the update is not permission
		// to retry; present unknown rather than success without evidence.
		attempt.State, attempt.IRCMessageID, attempt.Reason = Uncertain, "", ""
	}
	return attempt, nil
}
