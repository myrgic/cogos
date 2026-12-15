package slackrelay

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// replayState is what lets the plane survive a kernel restart without
// recording a message twice or losing the ones sent while it was down.
//
// It holds, per declared channel, the ts of the newest message recorded, and
// the keys (channel + ts) of the most recent messages recorded. It lives in
// .cog/run/slack-relay/state.json and is only a cursor into the ledger: the
// ledger is still the record, and losing this file costs at most a gap fill
// that starts from "now" and, for retries in flight, a duplicate that carries
// the same dedupe_key as the original.
//
// Recent holds message keys and Slack event ids alike, so a retry of any
// recorded event (a reaction too) is recognised after a restart.
//
// While a gap fill for a channel is under way its cursor is frozen: live
// messages that arrive meanwhile are noted in liveMax, and the cursor moves
// only when the fill succeeds. Otherwise a live message could move the
// cursor past messages the fill has not yet recorded, and a failed fill
// would then never come back for them.
//
// The file is written by one background writer that always writes the
// newest state, so a burst of messages costs a few writes, not one each,
// and no write happens under a caller's lock.
type replayState struct {
	mu   sync.Mutex
	path string
	max  int

	Cursors map[string]string `json:"cursors"`
	Recent  []string          `json:"recent"`
	seen    map[string]bool

	filling map[string]bool
	liveMax map[string]string

	dirty   bool
	writing bool
	writes  sync.WaitGroup

	// seeded is set once the state has been rebuilt from the kernel record.
	seeded bool
}

const replayKeep = 2048

func newReplayState(root string) *replayState {
	s := &replayState{max: replayKeep, Cursors: map[string]string{}, seen: map[string]bool{},
		filling: map[string]bool{}, liveMax: map[string]string{}}
	if root == "" {
		return s
	}
	s.path = filepath.Join(root, ".cog", "run", "slack-relay", "state.json")
	data, err := os.ReadFile(s.path)
	if err != nil {
		return s
	}
	var disk struct {
		Cursors map[string]string `json:"cursors"`
		Recent  []string          `json:"recent"`
	}
	if err := json.Unmarshal(data, &disk); err != nil {
		slog.Warn("slack-relay: replay state unreadable; starting fresh", "err", err)
		return s
	}
	if disk.Cursors != nil {
		s.Cursors = disk.Cursors
	}
	for _, k := range disk.Recent {
		if !s.seen[k] {
			s.seen[k] = true
			s.Recent = append(s.Recent, k)
		}
	}
	return s
}

// messageKey is the dedupe key for a message: Slack gives each message in a
// channel a unique ts, so channel + ts names it however it arrives (a live
// event, a Slack retry or a history page).
func messageKey(channel, ts string) string { return "slack:" + channel + ":" + ts }

func (s *replayState) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[key]
}

func (s *replayState) cursor(channel string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Cursors[channel]
}

// eventKey is the dedupe key for a Slack event id, which Slack keeps the
// same across its retries of one event.
func eventKey(id string) string { return "event:" + id }

// noteLocked adds key to the recent window. s.mu must be held.
func (s *replayState) noteLocked(key string) {
	if s.seen[key] {
		return
	}
	s.seen[key] = true
	s.Recent = append(s.Recent, key)
	if len(s.Recent) > s.max {
		delete(s.seen, s.Recent[0])
		s.Recent = s.Recent[1:]
	}
}

// noted records a key that is now in the ledger (an event id) and persists.
func (s *replayState) noted(key string) {
	s.mu.Lock()
	s.noteLocked(key)
	s.persistLocked()
	s.mu.Unlock()
}

// recorded notes a message that is now in the ledger and persists the state.
// A write failure is logged, not returned: the ledger record already exists.
func (s *replayState) recorded(channel, ts string) {
	s.mu.Lock()
	s.noteLocked(messageKey(channel, ts))
	if s.filling[channel] {
		if tsAfter(ts, s.liveMax[channel]) {
			s.liveMax[channel] = ts
		}
	} else if tsAfter(ts, s.Cursors[channel]) {
		s.Cursors[channel] = ts
	}
	s.persistLocked()
	s.mu.Unlock()
}

// beginFill freezes the cursor of each channel that has one and returns
// those cursors, the points each fill starts from. It runs on the read loop,
// before any event after the hello is handled.
func (s *replayState) beginFill(channels []string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	from := map[string]string{}
	for _, ch := range channels {
		c := s.Cursors[ch]
		if c == "" {
			continue
		}
		from[ch] = c
		s.filling[ch] = true
	}
	return from
}

// endFill unfreezes a channel. Only a fill that recorded everything moves
// the cursor; after a failure the cursor stays where the fill started, so
// the next connect fills from there again (the recent keys stop repeats).
func (s *replayState) endFill(channel string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.filling[channel] {
		return
	}
	if ok {
		if tsAfter(s.liveMax[channel], s.Cursors[channel]) {
			s.Cursors[channel] = s.liveMax[channel]
		}
		delete(s.filling, channel)
		delete(s.liveMax, channel)
		s.persistLocked()
	}
}

// persistLocked marks the state dirty and starts the writer if none runs.
// s.mu must be held.
func (s *replayState) persistLocked() {
	if s.path == "" {
		return
	}
	s.dirty = true
	if s.writing {
		return
	}
	s.writing = true
	s.writes.Add(1)
	go s.writeLoop()
}

func (s *replayState) writeLoop() {
	defer s.writes.Done()
	for {
		s.mu.Lock()
		if !s.dirty {
			s.writing = false
			s.mu.Unlock()
			return
		}
		s.dirty = false
		data, err := json.Marshal(struct {
			Cursors map[string]string `json:"cursors"`
			Recent  []string          `json:"recent"`
		}{s.Cursors, s.Recent})
		path := s.path
		s.mu.Unlock()
		if err == nil {
			err = writeFileAtomic(path, data)
		}
		if err != nil {
			slog.Warn("slack-relay: persist replay state", "err", err)
		}
	}
}

// seedWindow is how far back the rebuild from the kernel record reads.
const seedWindow = 7 * 24 * time.Hour

// seedLimit caps the records read per event type.
const seedLimit = 1000

// seedReplay rebuilds the replay state from the kernel's own record before
// the listener first connects: every message and event the plane recorded
// in the last week is marked seen, and each channel's cursor moves to the
// newest message recorded there. So the record, not state.json, is what
// decides whether a message was recorded; the file only saves the read. A
// failed read is recorded as a "replay-rebuild-failed" listener state and
// retried on each reconcile tick; the listener starts anyway, so the worst
// case is a repeat that carries the same dedupe_key as the original.
func (p *Provider) seedReplay() {
	p.mu.Lock()
	read, s := p.records, p.replay
	p.mu.Unlock()
	if read == nil || s == nil {
		return
	}
	s.mu.Lock()
	done := s.seeded
	s.mu.Unlock()
	if done {
		return
	}
	since := p.now().Add(-seedWindow)
	var keys []string
	cursors := map[string]string{}
	for _, typ := range []string{EventMessageReceived, EventReactionReceived} {
		rows, err := read(typ, since, seedLimit)
		if err != nil {
			// Visible, not silent: recorded as a listener state, and tried
			// again on the next reconcile tick until it succeeds.
			slog.Warn("slack-relay: rebuild replay state from the record", "type", typ, "err", err)
			_ = p.emit(EventListenerState, map[string]interface{}{"state": "replay-rebuild-failed", "detail": err.Error()})
			return
		}
		for _, d := range rows {
			if id, _ := d["event_id"].(string); id != "" {
				keys = append(keys, eventKey(id))
			}
			ch, _ := d["channel"].(string)
			ts, _ := d["ts"].(string)
			if typ != EventMessageReceived || ch == "" || ts == "" {
				continue
			}
			keys = append(keys, messageKey(ch, ts))
			if tsAfter(ts, cursors[ch]) {
				cursors[ch] = ts
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		s.noteLocked(k)
	}
	for ch, ts := range cursors {
		if tsAfter(ts, s.Cursors[ch]) {
			s.Cursors[ch] = ts
		}
	}
	s.seeded = true
	s.persistLocked()
}

// flush waits until the newest state is on disk.
func (s *replayState) flush() { s.writes.Wait() }

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}

// tsAfter reports whether Slack timestamp a is later than b ("" is earliest).
// A ts is "seconds.micros"; both parts compare as integers.
func tsAfter(a, b string) bool {
	if b == "" {
		return a != ""
	}
	as, af := splitTS(a)
	bs, bf := splitTS(b)
	if as != bs {
		return as > bs
	}
	return af > bf
}

func splitTS(ts string) (int64, int64) {
	sec, frac, _ := strings.Cut(ts, ".")
	s, _ := strconv.ParseInt(sec, 10, 64)
	frac = (frac + "000000")[:6]
	f, _ := strconv.ParseInt(frac, 10, 64)
	return s, f
}

// historyPageLimit bounds one gap-fill page; historyMaxPages bounds one fill.
const (
	historyPageLimit = 200
	historyMaxPages  = 5
)

// gapFill records the messages each declared channel received after its
// cursor, oldest first, marked via "history". It runs on every (re)connect.
// A channel with no cursor yet has nothing to fill: the plane starts from the
// first message it sees. conversations.history returns top-level messages
// only, so thread replies sent while disconnected are not recovered here.
//
// beginGapFill runs on the read loop at the hello and freezes the cursors;
// gapFill then runs off the loop from those frozen points.
func (p *Provider) beginGapFill() map[string]string {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.Enabled || p.replay == nil {
		return nil
	}
	channels := make([]string, 0, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		channels = append(channels, ch)
	}
	return p.replay.beginFill(channels)
}

func (p *Provider) gapFill(ctx context.Context, from map[string]string) {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.Enabled || p.replay == nil {
		return
	}
	if p.sec.bot() == "" {
		// The cursors stay frozen: the next connect fills from them.
		return
	}
	names := make([]string, 0, len(cfg.Channels))
	for name := range cfg.Channels {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		channel := cfg.Channels[name]
		oldest := from[channel]
		if oldest == "" {
			continue
		}
		n, err := p.fillChannel(ctx, cfg, channel, name, oldest)
		p.replay.endFill(channel, err == nil)
		if err != nil {
			slog.Warn("slack-relay: gap fill", "channel", name, "err", err)
			_ = p.emit(EventListenerState, map[string]interface{}{"state": "gap-fill-failed", "detail": name + ": " + err.Error()})
			continue
		}
		if n > 0 {
			_ = p.emit(EventListenerState, map[string]interface{}{"state": "gap-filled", "detail": fmt.Sprintf("%s: %d messages", name, n)})
		}
	}
}

func (p *Provider) fillChannel(ctx context.Context, cfg *Config, channel, name, oldest string) (int, error) {
	var msgs []historyMessage
	cursor := ""
	for page := 0; page < historyMaxPages; page++ {
		res, err := p.api.conversationsHistory(ctx, p.sec.bot(), channel, oldest, cursor, historyPageLimit)
		if err != nil {
			return 0, err
		}
		msgs = append(msgs, res.Messages...)
		if !res.HasMore || res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	sort.Slice(msgs, func(i, j int) bool { return tsAfter(msgs[j].TS, msgs[i].TS) })
	n := 0
	for _, m := range msgs {
		if m.TS == "" || !tsAfter(m.TS, oldest) {
			continue
		}
		p.msgMu.Lock()
		if p.replay.has(messageKey(channel, m.TS)) {
			p.msgMu.Unlock()
			continue
		}
		ev := slackEvent{Type: "message", Subtype: m.Subtype, User: m.User, BotID: m.BotID, Text: m.Text, Channel: channel, TS: m.TS, ThreadTS: m.ThreadTS}
		data := p.messageRecord(cfg, ev, name)
		data["via"] = "history"
		err := p.emit(EventMessageReceived, data)
		if err == nil {
			p.replay.recorded(channel, m.TS)
		}
		p.msgMu.Unlock()
		if err != nil {
			return n, fmt.Errorf("record history message: %w", err)
		}
		n++
	}
	return n, nil
}
