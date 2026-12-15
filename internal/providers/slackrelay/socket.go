package slackrelay

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// frame is one Socket Mode message from Slack.
type frame struct {
	Type         string          `json:"type"`
	EnvelopeID   string          `json:"envelope_id"`
	Payload      json.RawMessage `json:"payload"`
	RetryAttempt int             `json:"retry_attempt"`
	Reason       string          `json:"reason"`
}

// frameHandler records a frame. It returns true when the frame may be
// acknowledged; an unrecorded frame is left unacknowledged so Slack resends
// it.
type frameHandler func(ctx context.Context, f frame) bool

// listener runs the Socket Mode connection, reconnecting with backoff.
type listener struct {
	api      *apiClient
	appToken string
	handle   frameHandler
	report   func(state, detail string)
	// onHello runs on the read loop at each hello, before the next frame is
	// handled; what it returns is passed to onConnect, which runs off the loop.
	onHello   func() map[string]string
	onConnect func(ctx context.Context, from map[string]string)

	mu  sync.Mutex
	st  string
	min time.Duration
	max time.Duration
}

func newListener(api *apiClient, appToken string, handle frameHandler, report func(state, detail string)) *listener {
	return &listener{api: api, appToken: appToken, handle: handle, report: report, st: "starting", min: time.Second, max: 2 * time.Minute}
}

func (l *listener) state() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.st
}

func (l *listener) setState(state, detail string) {
	l.mu.Lock()
	changed := l.st != state
	l.st = state
	l.mu.Unlock()
	if changed && l.report != nil {
		l.report(state, detail)
	}
}

func (l *listener) run(ctx context.Context) {
	wait := l.min
	for ctx.Err() == nil {
		connected, err := l.session(ctx)
		if ctx.Err() != nil {
			break
		}
		if connected {
			wait = l.min
		}
		detail := "disconnected"
		if err != nil {
			detail = err.Error()
			slog.Warn("slack-relay: socket mode", "err", err)
		}
		l.setState("reconnecting", detail)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		if wait *= 2; wait > l.max {
			wait = l.max
		}
	}
	l.setState("stopped", "")
}

// session runs one connection until it drops. connected reports whether the
// hello frame arrived, so a flapping URL still backs off.
func (l *listener) session(ctx context.Context) (connected bool, err error) {
	url, err := l.api.connectionsOpen(ctx, l.appToken)
	if err != nil {
		return false, err
	}
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		// The URL carries a one-use ticket; keep it out of logs and records.
		return false, scrubDialErr(err, url)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return connected, err
		}
		var f frame
		if err := json.Unmarshal(data, &f); err != nil {
			continue
		}
		switch f.Type {
		case "hello":
			connected = true
			l.setState("connected", "")
			var from map[string]string
			if l.onHello != nil {
				from = l.onHello()
			}
			if l.onConnect != nil {
				go l.onConnect(ctx, from)
			}
		case "disconnect":
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return connected, nil
		default:
			if f.EnvelopeID == "" {
				continue
			}
			if !l.handle(ctx, f) {
				continue
			}
			ack, _ := json.Marshal(map[string]string{"envelope_id": f.EnvelopeID})
			if err := conn.Write(ctx, websocket.MessageText, ack); err != nil {
				return connected, err
			}
		}
	}
}

// recentIDs remembers the last n event ids so a Slack retry of an event
// already recorded is acknowledged without being recorded twice.
type recentIDs struct {
	mu    sync.Mutex
	n     int
	order []string
	seen  map[string]bool
}

func newRecentIDs(n int) *recentIDs {
	return &recentIDs{n: n, seen: make(map[string]bool, n)}
}

func (r *recentIDs) has(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seen[id]
}

func (r *recentIDs) add(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen[id] {
		return
	}
	r.seen[id] = true
	r.order = append(r.order, id)
	if len(r.order) > r.n {
		delete(r.seen, r.order[0])
		r.order = r.order[1:]
	}
}

// rateWindow is a one-minute sliding window over outbound posts. Each slot
// carries its own id, so a post that gives its slot back removes its own
// and not whichever slot happens to be newest.
type rateWindow struct {
	mu    sync.Mutex
	next  uint64
	slots []rateSlot
}

type rateSlot struct {
	at time.Time
	id uint64
}

// allow takes a slot if fewer than limit were taken in the last minute, and
// returns its id (never 0) for release.
func (w *rateWindow) allow(now time.Time, limit int) (uint64, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	cut := now.Add(-time.Minute)
	kept := w.slots[:0]
	for _, s := range w.slots {
		if s.at.After(cut) {
			kept = append(kept, s)
		}
	}
	w.slots = kept
	if len(w.slots) >= limit {
		return 0, false
	}
	w.next++
	w.slots = append(w.slots, rateSlot{at: now, id: w.next})
	return w.next, true
}

// release gives back the slot allow returned, for a post that was refused
// before anything was recorded or sent.
func (w *rateWindow) release(id uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, s := range w.slots {
		if s.id == id {
			w.slots = append(w.slots[:i], w.slots[i+1:]...)
			return
		}
	}
}

// scrubDialErr keeps the one-use socket URL out of an error that will be
// logged and recorded.
func scrubDialErr(err error, url string) error {
	msg := err.Error()
	if url != "" {
		msg = strings.ReplaceAll(msg, url, "<socket-url>")
	}
	return errors.New("socket dial: " + msg)
}
