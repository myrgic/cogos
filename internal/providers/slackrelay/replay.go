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
type replayState struct {
	mu   sync.Mutex
	path string
	max  int

	Cursors map[string]string `json:"cursors"`
	Recent  []string          `json:"recent"`
	seen    map[string]bool
}

const replayKeep = 2048

func newReplayState(root string) *replayState {
	s := &replayState{max: replayKeep, Cursors: map[string]string{}, seen: map[string]bool{}}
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

// recorded notes a message that is now in the ledger and persists the state.
// A write failure is logged, not returned: the ledger record already exists.
func (s *replayState) recorded(channel, ts string) {
	s.mu.Lock()
	key := messageKey(channel, ts)
	if !s.seen[key] {
		s.seen[key] = true
		s.Recent = append(s.Recent, key)
		if len(s.Recent) > s.max {
			delete(s.seen, s.Recent[0])
			s.Recent = s.Recent[1:]
		}
	}
	if tsAfter(ts, s.Cursors[channel]) {
		s.Cursors[channel] = ts
	}
	data, err := json.Marshal(struct {
		Cursors map[string]string `json:"cursors"`
		Recent  []string          `json:"recent"`
	}{s.Cursors, s.Recent})
	path := s.path
	s.mu.Unlock()
	if path == "" || err != nil {
		return
	}
	if err := writeFileAtomic(path, data); err != nil {
		slog.Warn("slack-relay: persist replay state", "err", err)
	}
}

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
func (p *Provider) gapFill(ctx context.Context) {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.Enabled || p.sec.botToken == "" || p.replay == nil {
		return
	}
	names := make([]string, 0, len(cfg.Channels))
	for name := range cfg.Channels {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		channel := cfg.Channels[name]
		oldest := p.replay.cursor(channel)
		if oldest == "" {
			continue
		}
		n, err := p.fillChannel(ctx, cfg, channel, name, oldest)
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
		res, err := p.api.conversationsHistory(ctx, p.sec.botToken, channel, oldest, cursor, historyPageLimit)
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
