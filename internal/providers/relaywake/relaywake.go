// Package relaywake is the kernel's outbound call that wakes a seat which
// runs as a claude.ai routine: one POST to the routine's API trigger, holding
// nothing but the room id and the entry id of a line that is already in the
// room. The seat reads the line from the room itself.
//
// The room is the record. A nudge is a hint: it may be lost, refused or
// arrive twice, and nothing here retries one. Every call is in the ledger
// before it is made, and how it ended follows as fixed words, so a nudge whose
// answer never came reads as unknown, never as delivered. A kernel that stops
// before the call, while the token is being read, leaves no record of it: the
// line in the room is then all there is.
//
// It is off until the workspace declares a seat in .cog/config/relay-wake.hcl:
//
//	seat "duet" {
//	  routine      = "trig_..."        # the routine's id
//	  token_item   = "relay-wake/duet" # vault item, by name
//	  rooms        = ["e354e6"]        # the only rooms that may wake it
//	  max_per_hour = 10                # optional, 1 to 30, default 10
//	}
//
// The file is read again for every wake, so a declaration or its removal
// takes effect without a restart. A file that cannot be read or does not
// validate wakes nobody.
//
// The token is read from the node vault for each call and is held only for
// that call. It never appears in a log line, an error, a record or a result.
package relaywake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/myrgic/cogos/internal/nodedecl"
	"github.com/myrgic/cogos/internal/providers/vaultitem"
)

// DeclPath is the declaration file, relative to the workspace root.
const DeclPath = ".cog/config/relay-wake.hcl"

// VaultPrefix bounds the vault items this package may read, whatever the
// declaration says.
const VaultPrefix = "relay-wake/"

// Ledger event types. "sending" is written before the call; a "sending" with
// no "result" (the kernel stopped in between) is an unknown delivery.
const (
	EventSending = "relay.nudge.sending"
	EventResult  = "relay.nudge.result"
)

// Decision states: what Wake did about one named seat.
const (
	StateQueued         = "queued"           // a call is about to be made; the ledger says if it was
	StateOff            = "off"              // no declaration file, or no seats in it
	StateInvalid        = "invalid"          // the declaration does not validate
	StateNotDeclared    = "not_declared"     // this seat is not in it
	StateRoomNotAllowed = "room_not_allowed" // the seat does not list this room
	StateCapped         = "capped"           // the seat's hourly cap is spent
	StateHeld           = "held"             // the service asked for a pause
)

// Outcomes of a nudge, as EventResult records them.
const (
	OutcomeAccepted = "accepted" // the service started a session
	OutcomeRefused  = "refused"  // the service answered that it did not
	OutcomeUnknown  = "unknown"  // no usable answer: it may have started one
	OutcomeNotSent  = "not_sent" // no call was made
)

const (
	defaultBase       = "https://api.anthropic.com"
	apiVersion        = "2023-06-01"
	defaultMaxPerHour = 10
	ceilingMaxPerHour = 30 // the service's own limit for one routine
	callTimeout       = 20 * time.Second
	maxResponse       = 64 << 10
	defaultHold       = time.Minute
	maxHold           = time.Hour
)

var (
	seatName  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	routineID = regexp.MustCompile(`^trig_[A-Za-z0-9]{8,64}$`)
	roomID    = regexp.MustCompile(`^[0-9a-f]{6}$`)
	entryID   = regexp.MustCompile(`^m-[0-9a-f]{8}$`)
	tokenForm = regexp.MustCompile(`^[\x21-\x7e]{16,512}$`)
	declLine  = regexp.MustCompile(`relay-wake\.hcl:(\d+),`)
	sessionID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// ValidSeatName reports whether s is shaped like a seat name.
func ValidSeatName(s string) bool { return seatName.MatchString(s) }

// Seat is one declared seat.
type Seat struct {
	Name       string
	Routine    string
	TokenItem  string
	Rooms      []string
	MaxPerHour int
}

type declFile struct {
	Seats []declSeat `hcl:"seat,block"`
}

type declSeat struct {
	Name       string   `hcl:"name,label"`
	Routine    string   `hcl:"routine"`
	TokenItem  string   `hcl:"token_item"`
	Rooms      []string `hcl:"rooms"`
	MaxPerHour *int     `hcl:"max_per_hour,optional"`
}

// Load reads the declaration under root. An absent file is no seats and no
// error. One bad seat refuses the whole file. An error names the seat and the
// field but never repeats a value: the file is where a token is most likely to
// be pasted by mistake, and Wake logs the error.
func Load(root string) (map[string]Seat, error) {
	f, err := nodedecl.Load(filepath.Join(root, filepath.FromSlash(DeclPath)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, declError(err)
	}
	var d declFile
	if err := f.Root().Decode(&d); err != nil {
		return nil, declError(err)
	}
	seats := make(map[string]Seat, len(d.Seats))
	routines := map[string]string{}
	for _, s := range d.Seats {
		if !seatName.MatchString(s.Name) {
			return nil, errors.New("a seat's name is not a valid seat name")
		}
		if _, dup := seats[s.Name]; dup {
			return nil, fmt.Errorf("seat %q is declared twice", s.Name)
		}
		if !routineID.MatchString(s.Routine) {
			return nil, fmt.Errorf("seat %q: routine is not a routine id", s.Name)
		}
		// Two seats on one routine would each get a cap of their own.
		if other, dup := routines[s.Routine]; dup {
			return nil, fmt.Errorf("seats %q and %q name the same routine", other, s.Name)
		}
		routines[s.Routine] = s.Name
		if err := vaultitem.Check(s.TokenItem, VaultPrefix); err != nil {
			return nil, fmt.Errorf("seat %q: token_item is not the name of a vault item under %s", s.Name, VaultPrefix)
		}
		if len(s.Rooms) == 0 {
			return nil, fmt.Errorf("seat %q: rooms names no room", s.Name)
		}
		for _, r := range s.Rooms {
			if !roomID.MatchString(r) {
				return nil, fmt.Errorf("seat %q: rooms holds something that is not a room id", s.Name)
			}
		}
		limit := defaultMaxPerHour
		if s.MaxPerHour != nil {
			limit = *s.MaxPerHour
		}
		if limit < 1 || limit > ceilingMaxPerHour {
			return nil, fmt.Errorf("seat %q: max_per_hour must be 1 to %d", s.Name, ceilingMaxPerHour)
		}
		seats[s.Name] = Seat{Name: s.Name, Routine: s.Routine, TokenItem: s.TokenItem, Rooms: s.Rooms, MaxPerHour: limit}
	}
	return seats, nil
}

// declError keeps the line an HCL error points at and drops its text, which
// can quote the file. An error from opening the file holds only its path.
func declError(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return err
	}
	if m := declLine.FindStringSubmatch(err.Error()); m != nil {
		return fmt.Errorf("line %s: not a valid seat declaration", m[1])
	}
	return errors.New("not a valid seat declaration")
}

// Record writes one event to the ledger.
type Record func(eventType string, data map[string]any) error

// Decision is what Wake did about one named seat.
type Decision struct {
	Seat  string
	State string
}

// Waker sends nudges. Use one per kernel: the hourly caps and holds live in
// it, in memory, so a restart starts them again (the service has its own).
type Waker struct {
	root   string
	vault  vaultitem.Reader
	record Record
	client *http.Client
	base   string
	now    func() time.Time

	mu   sync.Mutex
	sent map[string][]time.Time // by routine id, calls in the last hour
	held map[string]time.Time   // by routine id, no call before this
	wg   sync.WaitGroup
}

// New returns a Waker for the workspace at root. It reads nothing and calls
// nobody until Wake.
func New(root string, record Record) *Waker {
	return &Waker{
		root:   root,
		vault:  vaultitem.CLI(root, VaultPrefix),
		record: record,
		client: &http.Client{
			Timeout: callTimeout,
			// The bearer token goes to the one fixed host only.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		base: defaultBase,
		now:  time.Now,
		sent: map[string][]time.Time{},
		held: map[string]time.Time{},
	}
}

// Wake nudges each named seat about one entry of one room, both already
// recorded by the caller. It decides at once and returns one Decision per
// name, in order; the calls run on their own and end in the ledger.
func (w *Waker) Wake(room, entry string, to []string) []Decision {
	out := make([]Decision, 0, len(to))
	seats, err := Load(w.root)
	if err != nil {
		slog.Warn("relaywake: the declaration does not validate; waking nobody", "file", DeclPath, "err", err)
	}
	for _, name := range to {
		state := StateInvalid
		if err == nil {
			state = w.wakeOne(seats, name, room, entry)
		}
		out = append(out, Decision{Seat: name, State: state})
	}
	return out
}

func (w *Waker) wakeOne(seats map[string]Seat, name, room, entry string) string {
	if len(seats) == 0 {
		return StateOff
	}
	seat, ok := seats[name]
	if !ok {
		return StateNotDeclared
	}
	allowed := false
	for _, r := range seat.Rooms {
		allowed = allowed || r == room
	}
	// The ids are the whole message, so neither may carry anything else.
	if !allowed || !entryID.MatchString(entry) {
		return StateRoomNotAllowed
	}
	n := nudge{w: w, seat: seat, room: room, entry: entry}
	if state := w.reserve(seat); state != "" {
		n.result(OutcomeNotSent, state, 0, "")
		return state
	}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		n.send()
	}()
	return StateQueued
}

// reserve takes one call out of the seat's hour, or says why it may not.
func (w *Waker) reserve(seat Seat) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	if now.Before(w.held[seat.Routine]) {
		return StateHeld
	}
	recent := w.sent[seat.Routine][:0]
	for _, t := range w.sent[seat.Routine] {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	w.sent[seat.Routine] = recent
	if len(recent) >= seat.MaxPerHour {
		return StateCapped
	}
	w.sent[seat.Routine] = append(recent, now)
	return ""
}

// hold keeps the routine from being called for as long as the service asked. A
// later, shorter answer never cuts a longer pause short.
func (w *Waker) hold(routine, retryAfter string) {
	now := w.now()
	d := defaultHold
	if s, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil {
		d = min(time.Duration(max(s, 1)), maxHold/time.Second) * time.Second
	} else if at, err := http.ParseTime(retryAfter); err == nil {
		d = min(max(at.Sub(now), time.Second), maxHold)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if until := now.Add(d); until.After(w.held[routine]) {
		w.held[routine] = until
	}
}

// wait blocks until every call Wake started has ended (tests).
func (w *Waker) wait() { w.wg.Wait() }

type nudge struct {
	w           *Waker
	seat        Seat
	room, entry string
}

func (n nudge) data() map[string]any {
	return map[string]any{"seat": n.seat.Name, "routine": n.seat.Routine, "room": n.room, "entry": n.entry}
}

// result records how the nudge ended. reason is one of this package's own
// words, never text from the service, the vault or an error.
func (n nudge) result(outcome, reason string, status int, session string) {
	d := n.data()
	d["outcome"] = outcome
	if reason != "" {
		d["reason"] = reason
	}
	if status != 0 {
		d["status"] = status
	}
	if session != "" {
		d["session"] = session
	}
	if err := n.w.record(EventResult, d); err != nil {
		slog.Warn("relaywake: a nudge's result could not be recorded", "seat", n.seat.Name, "entry", n.entry, "outcome", outcome)
	}
}

func (n nudge) send() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*callTimeout)
	defer cancel()
	token, err := n.w.vault(ctx, n.seat.TokenItem)
	if err != nil {
		slog.Warn("relaywake: no token, nothing sent", "seat", n.seat.Name, "err", err)
		n.result(OutcomeNotSent, "no_token", 0, "")
		return
	}
	// A routine is started by its own token. A direct API key is refused: it
	// would be a second, metered way into the account.
	if !tokenForm.MatchString(token) || strings.HasPrefix(token, "sk-ant-api") {
		n.result(OutcomeNotSent, "bad_token", 0, "")
		return
	}
	body, err := json.Marshal(map[string]string{"text": n.room + " " + n.entry})
	if err != nil {
		n.result(OutcomeNotSent, "bad_request", 0, "")
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		n.w.base+"/v1/claude_code/routines/"+n.seat.Routine+"/fire", bytes.NewReader(body))
	if err != nil {
		n.result(OutcomeNotSent, "bad_request", 0, "")
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-version", apiVersion)
	req.Header.Set("Content-Type", "application/json")
	// No body rewind: net/http must not send this request a second time on
	// its own after a dropped connection.
	req.GetBody = nil

	// Recorded first: a call the ledger does not know of is never made.
	if err := n.w.record(EventSending, n.data()); err != nil {
		slog.Warn("relaywake: the nudge could not be recorded, nothing sent", "seat", n.seat.Name, "entry", n.entry)
		return
	}
	resp, err := n.w.client.Do(req)
	if err != nil {
		reason := "transport"
		var te interface{ Timeout() bool }
		if errors.As(err, &te) && te.Timeout() {
			reason = "timeout"
		}
		n.result(OutcomeUnknown, reason, 0, "")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	code := resp.StatusCode
	switch {
	case code == http.StatusOK:
		var ok struct {
			Type    string `json:"type"`
			Session string `json:"claude_code_session_id"`
		}
		if readErr != nil || json.Unmarshal(raw, &ok) != nil || ok.Type != "routine_fire" || !sessionID.MatchString(ok.Session) {
			n.result(OutcomeUnknown, "unexpected_answer", code, "")
			return
		}
		n.result(OutcomeAccepted, "", code, ok.Session)
	case code == http.StatusTooManyRequests:
		n.w.hold(n.seat.Routine, resp.Header.Get("Retry-After"))
		n.result(OutcomeRefused, "rate_limited", code, "")
	case code >= 400 && code < 500 && code != http.StatusRequestTimeout:
		n.result(OutcomeRefused, "status", code, "")
	default:
		n.result(OutcomeUnknown, "status", code, "")
	}
}
