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
	// onConnect runs after each hello, off the read loop.
	onConnect func(ctx context.Context)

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
			if l.onConnect != nil {
				go l.onConnect(ctx)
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

// release gives back the newest slot, for a post that was refused before
// anything was recorded or sent.
func (w *rateWindow) release() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if n := len(w.times); n > 0 {
		w.times = w.times[:n-1]
	}
}

// rateWindow is a one-minute sliding window over outbound posts.
type rateWindow struct {
	mu    sync.Mutex
	times []time.Time
}

func (w *rateWindow) allow(now time.Time, limit int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	cut := now.Add(-time.Minute)
	kept := w.times[:0]
	for _, t := range w.times {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	w.times = kept
	if len(w.times) >= limit {
		return false
	}
	w.times = append(w.times, now)
	return true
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
