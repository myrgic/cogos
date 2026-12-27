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
	EventTS  string `json:"event_ts"`
	// Message is the edited message on a message_changed event, and
	// PreviousMessage the removed one on message_deleted; the top-level user
	// is empty on both.
	Message         *slackEventMessage `json:"message"`
	PreviousMessage *slackEventMessage `json:"previous_message"`
	Item            struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	} `json:"item"`
}

type slackEventMessage struct {
	User  string `json:"user"`
	BotID string `json:"bot_id"`
	Text  string `json:"text"`
	TS    string `json:"ts"`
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
	var ev slackEvent
	if err := json.Unmarshal(pl.Event, &ev); err != nil {
		return true
	}
	// Slack keeps event_id across its retries. A frame without one falls
	// back to what names the event itself: channel + ts for a message, and
	// for a reaction its channel, item, user, reaction and event_ts.
	dedupe := pl.EventID
	if dedupe == "" && ev.Type == "reaction_added" && ev.EventTS != "" {
		dedupe = "reaction:" + ev.Item.Channel + ":" + ev.Item.TS + ":" + ev.User + ":" + ev.Reaction + ":" + ev.EventTS
	}
	if dedupe != "" && (p.recent.has(dedupe) || (p.replay != nil && p.replay.has(eventKey(dedupe)))) {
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
	var eventType string
	var data map[string]interface{}
	switch ev.Type {
	case "message":
		p.msgMu.Lock()
		defer p.msgMu.Unlock()
		if ev.TS != "" && p.replay != nil && p.replay.has(messageKey(channel, ev.TS)) {
			return true
		}
		eventType = EventMessageReceived
		data = p.messageRecord(cfg, ev, name)
		data["via"] = "socket"
	case "reaction_added":
		eventType = EventReactionReceived
		data = map[string]interface{}{
			"channel":      channel,
			"channel_name": name,
			"sender":       ev.User,
			"reaction":     ev.Reaction,
			"item_ts":      ev.Item.TS,
			"verified":     cfg.BotUserID != "" && ev.User == cfg.BotUserID,
		}
	default:
		return true
	}
	data["event_id"] = pl.EventID
	data["team_id"] = pl.TeamID
	data["retry_attempt"] = f.RetryAttempt
	if err := p.emit(eventType, data); err != nil {
		slog.Warn("slack-relay: record inbound event; leaving it unacknowledged", "err", err)
		return false
	}
	if dedupe != "" {
		p.recent.add(dedupe)
	}
	if eventType == EventMessageReceived && ev.TS != "" && p.replay != nil {
		p.replay.recorded(channel, ev.TS)
	}
	if dedupe != "" && p.replay != nil {
		// Kept on disk too, so a reaction retried after a restart is
		// recognised; a message is also known by its channel + ts.
		p.replay.noted(eventKey(dedupe))
	}
	return true
}

// messageRecord builds the ledger record for one Slack message, however it
// arrived. dedupe_key (channel + ts) names the message across a live event,
// a Slack retry and a history page, so a consumer can collapse repeats.
func (p *Provider) messageRecord(cfg *Config, ev slackEvent, name string) map[string]interface{} {
	sender, botID, text := ev.User, ev.BotID, ev.Text
	data := map[string]interface{}{
		"channel":      ev.Channel,
		"channel_name": name,
		"ts":           ev.TS,
		"thread_ts":    ev.ThreadTS,
		"dedupe_key":   messageKey(ev.Channel, ev.TS),
	}
	if ev.Subtype != "" {
		data["subtype"] = ev.Subtype
	}
	// An edit or a delete names its author inside the nested message.
	nested := ev.Message
	if nested == nil && ev.Subtype == "message_deleted" {
		nested = ev.PreviousMessage
	}
	if nested != nil {
		sender, botID = nested.User, nested.BotID
		if ev.Subtype == "message_changed" {
			text = nested.Text
		}
		data["message_ts"] = nested.TS
	}
	data["sender"] = sender
	if botID != "" {
		data["sender_bot_id"] = botID
	}
	data["text"] = text
	// verified: the post came from the kernel's own bot user, the only
	// sender whose envelope seat can be trusted. echo: it is one of our own
	// outbound posts coming back, already in the record as sent.
	verified := cfg.BotUserID != "" && sender == cfg.BotUserID
	data["verified"] = verified
	data["echo"] = verified
	if env, body, ok := ParseEnvelope(text); ok {
		data["envelope"] = env
		data["body"] = body
	}
	return data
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
		"verified":     cfg.BotUserID != "" && pl.User.ID == cfg.BotUserID,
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
