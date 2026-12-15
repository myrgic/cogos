package slackrelay

import (
	"context"
	"encoding/json"
	"log/slog"
)

type eventsAPIPayload struct {
	EventID   string          `json:"event_id"`
	TeamID    string          `json:"team_id"`
	EventTime int64           `json:"event_time"`
	Event     json.RawMessage `json:"event"`
}

type slackEvent struct {
	Type     string `json:"type"`
	Subtype  string `json:"subtype"`
	User     string `json:"user"`
	BotID    string `json:"bot_id"`
	Text     string `json:"text"`
	Channel  string `json:"channel"`
	TS       string `json:"ts"`
	ThreadTS string `json:"thread_ts"`
	Reaction string `json:"reaction"`
	Item     struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	} `json:"item"`
}

type interactivePayload struct {
	Type string `json:"type"`
	User struct {
		ID string `json:"id"`
	} `json:"user"`
	Team struct {
		ID string `json:"id"`
	} `json:"team"`
	Channel struct {
		ID string `json:"id"`
	} `json:"channel"`
	Message struct {
		TS string `json:"ts"`
	} `json:"message"`
	Actions []struct {
		ActionID string `json:"action_id"`
		BlockID  string `json:"block_id"`
		Value    string `json:"value"`
	} `json:"actions"`
	TriggerID string `json:"trigger_id"`
}

// handleFrame turns one Socket Mode frame into an observation. It returns
// true when the frame is recorded (or deliberately ignored) and may be
// acknowledged.
func (p *Provider) handleFrame(_ context.Context, f frame) bool {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.Enabled {
		return true
	}
	switch f.Type {
	case "events_api":
		return p.observeEvent(cfg, f)
	case "interactive":
		return p.observeAction(cfg, f)
	}
	return true
}

func (p *Provider) observeEvent(cfg *Config, f frame) bool {
	var pl eventsAPIPayload
	if err := json.Unmarshal(f.Payload, &pl); err != nil {
		return true
	}
	if pl.EventID != "" && p.recent.has(pl.EventID) {
		return true
	}
	var ev slackEvent
	if err := json.Unmarshal(pl.Event, &ev); err != nil {
		return true
	}
	channel := ev.Channel
	if ev.Type == "reaction_added" {
		channel = ev.Item.Channel
	}
	name, declared := cfg.channelName(channel)
	if !declared {
		return true
	}
	data := map[string]interface{}{
		"event_id":      pl.EventID,
		"team_id":       pl.TeamID,
		"channel":       channel,
		"channel_name":  name,
		"sender":        ev.User,
		"retry_attempt": f.RetryAttempt,
	}
	if ev.BotID != "" {
		data["sender_bot_id"] = ev.BotID
	}
	var eventType string
	switch ev.Type {
	case "message":
		if ev.Subtype == "message_changed" || ev.Subtype == "message_deleted" {
			data["subtype"] = ev.Subtype
		}
		eventType = EventMessageReceived
		data["ts"] = ev.TS
		data["thread_ts"] = ev.ThreadTS
		data["text"] = ev.Text
		// verified: the post came from the kernel's own bot user, the only
		// sender whose envelope seat can be trusted. echo: it is one of our
		// own outbound posts coming back, already in the record as sent.
		verified := cfg.BotUserID != "" && ev.User == cfg.BotUserID
		data["verified"] = verified
		data["echo"] = verified
		if env, body, ok := ParseEnvelope(ev.Text); ok {
			data["envelope"] = env
			data["body"] = body
		}
	case "reaction_added":
		eventType = EventReactionReceived
		data["reaction"] = ev.Reaction
		data["item_ts"] = ev.Item.TS
	default:
		return true
	}
	if err := p.emit(eventType, data); err != nil {
		slog.Warn("slack-relay: record inbound event; leaving it unacknowledged", "err", err)
		return false
	}
	if pl.EventID != "" {
		p.recent.add(pl.EventID)
	}
	return true
}

// observeAction records a Block Kit button press. It is an observation of
// what was pressed in Slack, not an approval: approvals are typed and
// answered only on the owner's paired device, so nothing here releases a
// hold or authorizes a step.
func (p *Provider) observeAction(cfg *Config, f frame) bool {
	var pl interactivePayload
	if err := json.Unmarshal(f.Payload, &pl); err != nil || pl.Type != "block_actions" {
		return true
	}
	name, declared := cfg.channelName(pl.Channel.ID)
	if !declared {
		return true
	}
	key := "action:" + pl.TriggerID
	if pl.TriggerID != "" && p.recent.has(key) {
		return true
	}
	actions := make([]map[string]string, 0, len(pl.Actions))
	for _, a := range pl.Actions {
		actions = append(actions, map[string]string{"action_id": a.ActionID, "block_id": a.BlockID, "value": a.Value})
	}
	data := map[string]interface{}{
		"team_id":      pl.Team.ID,
		"channel":      pl.Channel.ID,
		"channel_name": name,
		"sender":       pl.User.ID,
		"message_ts":   pl.Message.TS,
		"actions":      actions,
		"authority":    "none",
	}
	if err := p.emit(EventActionReceived, data); err != nil {
		slog.Warn("slack-relay: record block action; leaving it unacknowledged", "err", err)
		return false
	}
	if pl.TriggerID != "" {
		p.recent.add(key)
	}
	return true
}
