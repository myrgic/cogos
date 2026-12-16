package slackrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

// PostRequest is one outbound message. Channel is a declared short name or a
// declared channel id. When Envelope is set, it is written as the message's
// header and its ID is filled in if empty.
type PostRequest struct {
	Channel  string    `json:"channel"`
	Text     string    `json:"text"`
	ThreadTS string    `json:"thread_ts,omitempty"`
	Envelope *Envelope `json:"envelope,omitempty"`

	// caller is filled by PostHandler from the verified grant, never from
	// the request body.
	caller map[string]string
}

// PostResult names the record entry and the Slack message it produced.
type PostResult struct {
	ID      string `json:"id"`
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

// Errors a caller can tell apart.
var (
	ErrDisabled    = errors.New("slack-relay is not configured")
	ErrNoBotToken  = errors.New(BotTokenEnv + " is not set")
	ErrRateLimited = errors.New("slack-relay outbound rate limit reached")
	// ErrNotRecorded means the kernel record could not be written, so
	// nothing was sent. It is a server fault and worth retrying.
	ErrNotRecorded = errors.New("record before send failed, not sent")
)

// Post records the message in the ledger, then sends it. If the record write
// fails, nothing is sent.
func (p *Provider) Post(ctx context.Context, req PostRequest) (PostResult, error) {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.Enabled {
		return PostResult{}, ErrDisabled
	}
	p.sec.load()
	p.fillFromVault(ctx, cfg)
	bot := p.sec.bot()
	if bot == "" {
		return PostResult{}, ErrNoBotToken
	}
	channelID, channelName, err := cfg.resolveChannel(req.Channel)
	if err != nil {
		return PostResult{}, err
	}
	if strings.TrimSpace(req.Text) == "" {
		return PostResult{}, fmt.Errorf("text is empty")
	}
	id := "slk-" + uuid.NewString()
	text := req.Text
	if req.Envelope != nil {
		env := *req.Envelope
		if env.ID == "" {
			env.ID = id
		}
		if env.Via == "" {
			env.Via = "kernel"
		}
		text = env.Format(req.Text)
	}
	if len(text) > cfg.maxTextBytes() {
		return PostResult{}, fmt.Errorf("message is %d bytes, limit %d", len(text), cfg.maxTextBytes())
	}
	slot, ok := p.posts.allow(p.now(), cfg.postsPerMinute())
	if !ok {
		return PostResult{}, ErrRateLimited
	}
	posted := false
	defer func() {
		if !posted {
			p.posts.release(slot)
		}
	}()
	record := map[string]interface{}{
		"id":           id,
		"channel":      channelID,
		"channel_name": channelName,
		"thread_ts":    req.ThreadTS,
		"text":         text,
		"sender":       cfg.BotUserID,
	}
	// Every send names who asked: the HTTP route always has a resolved
	// caller (it refuses otherwise), so a record without one came from code
	// inside the kernel.
	if req.caller != nil {
		record["caller"] = req.caller
	} else {
		record["caller"] = map[string]string{"kind": "in-process"}
	}
	if err := p.emit(EventMessageSending, record); err != nil {
		return PostResult{}, fmt.Errorf("%w: %w", ErrNotRecorded, err)
	}
	posted = true
	ts, err := p.api.postMessage(ctx, bot, postMessage{Channel: channelID, Text: text, ThreadTS: req.ThreadTS})
	if err != nil {
		if rerr := p.emit(EventMessageFailed, map[string]interface{}{"id": id, "channel": channelID, "error": err.Error()}); rerr != nil {
			slog.Warn("slack-relay: record failed send", "id", id, "err", rerr)
		}
		return PostResult{ID: id, Channel: channelID}, err
	}
	if rerr := p.emit(EventMessageSent, map[string]interface{}{"id": id, "channel": channelID, "ts": ts}); rerr != nil {
		slog.Warn("slack-relay: record sent message", "id", id, "err", rerr)
	}
	return PostResult{ID: id, Channel: channelID, TS: ts}, nil
}

// PostRoute is the HTTP route the kernel mounts for outbound posts. The
// kernel's write-route gate requires a grant with the relay:send scope.
const PostRoute = "POST /v1/relay/slack/post"

// PostHandler serves PostRoute.
func (p *Provider) PostHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req PostRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request: " + err.Error()})
			return
		}
		p.mu.Lock()
		resolve := p.caller
		p.mu.Unlock()
		if resolve == nil {
			// Without attribution a send over HTTP could not say who asked
			// for it, so the route refuses rather than send unattributed.
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "slack-relay: caller attribution is not installed"})
			return
		}
		req.caller = resolve(r)
		if req.caller == nil {
			// The route sits behind the grant gate, so a request with no
			// verified grant should never get here; if one does, it is not
			// sent, rather than recorded as if it came from inside.
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "slack-relay: no verified grant on the request"})
			return
		}
		res, err := p.Post(r.Context(), req)
		switch {
		case err == nil:
			writeJSON(w, http.StatusOK, res)
		case errors.Is(err, ErrNotRecorded):
			// The wrapped ledger error stays in the kernel log; the caller
			// gets only the fixed message.
			slog.Warn("slack-relay: post not recorded", "err", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": ErrNotRecorded.Error()})
		case errors.Is(err, ErrDisabled), errors.Is(err, ErrNoBotToken):
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		case errors.Is(err, ErrRateLimited):
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
		case res.ID != "":
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error(), "id": res.ID})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
