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
// only when a fill succeeds with no other fill for that channel running.
// Otherwise a live message could move the cursor past messages the fill has
// not yet recorded, and a failed fill would then never come back for them.
// A channel stays frozen after a failed fill, and the freeze outlives a
// restart twice over: frozen channels are saved in state.json, and each
// fill's outcome is recorded in the ledger ("gap-filled" or
// "gap-fill-failed", with the channel and the cursor it started from), so
// the rebuild from the record restores a freeze even without the file.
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

	frozen  map[string]bool
	running map[string]int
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
		frozen: map[string]bool{}, running: map[string]int{}, liveMax: map[string]string{}}
	if root == "" {
		return s
	}
	s.path = filepath.Join(root, ".cog", "run", "slack-relay", "state.json")
	data, err := os.ReadFile(s.path)
	if err != nil {
		return s
	}
	var disk diskState
	if err := json.Unmarshal(data, &disk); err != nil {
		slog.Warn("slack-relay: replay state unreadable; starting fresh", "err", err)
		return s
	}
	if disk.Cursors != nil {
		s.Cursors = disk.Cursors
	}
	for _, ch := range disk.Frozen {
		if s.Cursors[ch] != "" {
			s.frozen[ch] = true
		}
	}
	for _, k := range disk.Recent {
		if !s.seen[k] {
			s.seen[k] = true
			s.Recent = append(s.Recent, k)
		}
	}
	return s
}

// diskState is what state.json holds.
type diskState struct {
	Cursors map[string]string `json:"cursors"`
	Recent  []string          `json:"recent"`
	// Frozen lists the channels whose last gap fill has not succeeded; their
	// cursor is where the next fill must start.
	Frozen []string `json:"frozen,omitempty"`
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
	if s.frozen[channel] {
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
// before any event after the hello is handled, and saves the freeze before
// returning, so a live message recorded next is never ahead of it on disk.
//
// A channel with no cursor yet (new, or with no record in the seed window
// and no state file) starts at upto, the hello's own time less a margin, and
// is filled from there; so from its first connect on, a channel's downtime
// is always covered.
func (s *replayState) beginFill(channels []string, upto string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	from := map[string]string{}
	for _, ch := range channels {
		c := s.Cursors[ch]
		if c == "" {
			c = upto
			s.Cursors[ch] = c
		}
		if c == "" {
			continue
		}
		from[ch] = c
		s.frozen[ch] = true
		s.running[ch]++
	}
	if len(from) > 0 {
		s.persistLocked()
	}
	return from
}

// endFill ends one fill of a channel. The cursor moves, to the newest
// message recorded meanwhile, only when this fill succeeded and no other
// fill of the channel is still running; after a failure the channel stays
// frozen where it was, so the next connect fills from there again (the
// recent keys stop repeats).
func (s *replayState) endFill(channel string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[channel] > 0 {
		s.running[channel]--
	}
	if !ok || s.running[channel] > 0 || !s.frozen[channel] {
		return
	}
	if tsAfter(s.liveMax[channel], s.Cursors[channel]) {
		s.Cursors[channel] = s.liveMax[channel]
	}
	delete(s.frozen, channel)
	delete(s.running, channel)
	delete(s.liveMax, channel)
	s.persistLocked()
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
		disk := diskState{Cursors: s.Cursors, Recent: s.Recent}
		for ch := range s.frozen {
			disk.Frozen = append(disk.Frozen, ch)
		}
		sort.Strings(disk.Frozen)
		data, err := json.Marshal(disk)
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

// Gap-fill outcome states, recorded with the channel and the cursor the
// fill started from.
const (
	fillDone   = "gap-filled"
	fillFailed = "gap-fill-failed"
)

// seedWindow is how far back the rebuild from the kernel record reads.
const seedWindow = 7 * 24 * time.Hour

// seedLimit caps the records read per event type; past it the reader keeps
// the newest. The cursors and freezes come from the newest records read, and
// of their dedupe keys only the newest replayKeep are kept, as in state.json.
const seedLimit = 20000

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
	// The last recorded fill outcome per channel: a failure freezes the
	// channel at the cursor that fill started from; a success says the
	// channel was recorded up to that fill's hello ("upto").
	states, err := read(EventListenerState, since, seedLimit)
	if err != nil {
		slog.Warn("slack-relay: rebuild replay state from the record", "type", EventListenerState, "err", err)
		_ = p.emit(EventListenerState, map[string]interface{}{"state": "replay-rebuild-failed", "detail": err.Error()})
		return
	}
	type outcome struct {
		at     time.Time
		failed bool
		from   string
		upto   string
	}
	last := map[string]outcome{}
	for _, d := range states {
		st, _ := d["state"].(string)
		ch, _ := d["channel"].(string)
		at, _ := d["at"].(string)
		from, _ := d["from"].(string)
		upto, _ := d["upto"].(string)
		if (st != fillFailed && st != fillDone) || ch == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			continue
		}
		if o, ok := last[ch]; !ok || t.After(o.at) {
			last[ch] = outcome{at: t, failed: st == fillFailed, from: from, upto: upto}
		}
	}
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
	for ch, o := range last {
		if !o.failed {
			if !s.frozen[ch] && tsAfter(o.upto, s.Cursors[ch]) {
				s.Cursors[ch] = o.upto
			}
			continue
		}
		if o.from == "" {
			continue
		}
		if !s.frozen[ch] || tsAfter(s.Cursors[ch], o.from) {
			s.Cursors[ch] = o.from
		}
		s.frozen[ch] = true
	}
	for ch, ts := range cursors {
		if s.frozen[ch] {
			if tsAfter(ts, s.liveMax[ch]) {
				s.liveMax[ch] = ts
			}
		} else if tsAfter(ts, s.Cursors[ch]) {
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
	historyMaxPages  = 10
)

// gapFill records the messages each declared channel received after its
// cursor, oldest first, marked via "history". It runs on every (re)connect.
// A channel with no cursor yet has nothing to fill: the plane starts from the
// first message it sees. conversations.history returns top-level messages
// only, so thread replies sent while disconnected are not recovered here.
//
// beginGapFill runs on the read loop at the hello and freezes the cursors;
// gapFill then runs off the loop from those frozen points.
// fillPlan is what the hello hands the gap fill: where each channel's fill
// starts, and the hello's own ts, up to which a good fill has recorded all.
type fillPlan struct {
	from map[string]string
	upto string
}

func (p *Provider) beginGapFill() fillPlan {
	return p.beginGapFillAt(p.helloTS())
}

// helloMargin is how far before the hello a fresh channel's cursor starts,
// against clock skew between the node and Slack; repeats are deduped.
const helloMargin = time.Minute

// helloTS is the Slack-style ts of now less helloMargin.
func (p *Provider) helloTS() string {
	t := p.now().Add(-helloMargin)
	return fmt.Sprintf("%d.%06d", t.Unix(), t.Nanosecond()/1000)
}

func (p *Provider) beginGapFillAt(upto string) fillPlan {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.Enabled || p.replay == nil {
		return fillPlan{}
	}
	channels := make([]string, 0, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		channels = append(channels, ch)
	}
	return fillPlan{from: p.replay.beginFill(channels, upto), upto: upto}
}

func (p *Provider) gapFill(ctx context.Context, plan fillPlan) {
	if p.replay == nil {
		return
	}
	// beginFill counted every channel in plan.from as running. Each one is
	// counted down exactly once, whatever path this fill takes: a channel
	// this fill does not reach (no token, the plane turned off, the channel
	// dropped from the config meanwhile) ends as a failure, so it stays
	// frozen and the next connect fills from the same place.
	ended := make(map[string]bool, len(plan.from))
	end := func(channel string, ok bool) {
		if ended[channel] {
			return
		}
		ended[channel] = true
		p.replay.endFill(channel, ok)
	}
	defer func() {
		for channel := range plan.from {
			end(channel, false)
		}
	}()
	cfg := p.currentConfig()
	if cfg == nil || !cfg.Enabled {
		return
	}
	if p.sec.bot() == "" {
		return
	}
	names := make([]string, 0, len(cfg.Channels))
	for name := range cfg.Channels {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		channel := cfg.Channels[name]
		oldest := plan.from[channel]
		if oldest == "" {
			continue
		}
		n, truncated, err := p.fillChannel(ctx, cfg, channel, name, oldest)
		// The outcome is recorded before the cursor moves, so the record
		// never says less than state.json.
		rec := map[string]interface{}{
			"channel": channel, "channel_name": name, "from": oldest, "upto": plan.upto,
			"at": p.now().UTC().Format(time.RFC3339Nano),
		}
		if err != nil {
			slog.Warn("slack-relay: gap fill", "channel", name, "err", err)
			rec["state"], rec["detail"] = fillFailed, name+": "+err.Error()
			_ = p.emit(EventListenerState, rec)
			end(channel, false)
			continue
		}
		rec["state"], rec["detail"], rec["count"] = fillDone, fmt.Sprintf("%s: %d messages", name, n), n
		if truncated {
			// Slack had more than one fill reads. History pages run newest
			// first, so what was left is the oldest part of the gap; the
			// record says so, and the cursor still moves (a frozen cursor
			// would only re-read the same newest pages).
			rec["truncated"] = true
			slog.Warn("slack-relay: gap fill truncated; the oldest missed messages were not fetched", "channel", name, "recorded", n)
		}
		if eerr := p.emit(EventListenerState, rec); eerr != nil {
			// Without the outcome on record the freeze is kept.
			end(channel, false)
			continue
		}
		end(channel, true)
	}
}

func (p *Provider) fillChannel(ctx context.Context, cfg *Config, channel, name, oldest string) (int, bool, error) {
	var msgs []historyMessage
	cursor := ""
	truncated := false
	for page := 0; ; page++ {
		if page == historyMaxPages {
			truncated = true
			break
		}
		res, err := p.api.conversationsHistory(ctx, p.sec.bot(), channel, oldest, cursor, historyPageLimit)
		if err != nil {
			return 0, false, err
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
			return n, false, fmt.Errorf("record history message: %w", err)
		}
		n++
	}
	return n, truncated, nil
}
