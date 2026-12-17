// Package ircrelay defines the private IRC relay's delivery boundary.
// No routes, daemon, or credentials are enabled by this package.
package ircrelay

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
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
)

type Entry struct {
	Channel, Principal, Seat, RequestID, Text string
	State                                     State
	IRCMessageID                              string
}

type Identity struct {
	Principal, Seat string
}

// Journal must atomically and durably claim the (channel, principal, seat,
// request ID) tuple before returning claimed=true. A duplicate returns the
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
	MaySend   func(context.Context, Identity, string) bool
	Journal   Journal
	Transport Transport
}

var requestID = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,80}$`)
var channelName = regexp.MustCompile(`^#[A-Za-z0-9_-]{1,48}$`)
var seatName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)

// Send is one user-initiated plain message, not a raw IRC command. The byte limit
// leaves room for the command, channel, and the relay's attribution prefix.
func (r Relay) Send(ctx context.Context, who Identity, channel, id, text string) (Entry, error) {
	if r.MaySend == nil || r.Journal == nil || r.Transport == nil ||
		who.Principal == "" || !seatName.MatchString(who.Seat) ||
		!channelName.MatchString(r.Channel) || channel != r.Channel ||
		!r.MaySend(ctx, who, channel) {
		return Entry{}, ErrDenied
	}
	if !requestID.MatchString(id) || !utf8.ValidString(text) || len(text) > 320 ||
		strings.TrimSpace(text) == "" || strings.ContainsFunc(text, unicode.IsControl) {
		return Entry{}, ErrInvalid
	}
	attempt := Entry{Channel: channel, Principal: who.Principal, Seat: who.Seat,
		RequestID: id, Text: text, State: Pending}
	existing, claimed, err := r.Journal.Claim(ctx, attempt)
	if err != nil {
		return Entry{}, err
	}
	if !claimed {
		if existing.Text != text {
			return Entry{}, ErrConflict
		}
		return existing, nil
	}
	if echo, sendErr := r.Transport.SendAndObserve(ctx, attempt); sendErr == nil && echo != "" {
		attempt.State, attempt.IRCMessageID = Observed, echo
	} else {
		attempt.State = Uncertain
	}
	if err := r.Journal.Observe(ctx, attempt); err != nil {
		// The claim was already recorded. Losing the update is not permission
		// to retry; present unknown rather than success without evidence.
		attempt.State, attempt.IRCMessageID = Uncertain, ""
	}
	return attempt, nil
}
