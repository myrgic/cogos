// chat.go — reading and writing messages in one Discord server, for the Stage
// connector's discord_ tools. The reconciler (discord_reconcile.go) is about
// the server's structure; nothing here changes channels, roles or permissions.

package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

const (
	// ChatMaxText is Discord's limit on one message, counted the stricter way
	// (UTF-16 units), since its documentation doesn't say which.
	ChatMaxText = 2000
	// ChatMaxFile is what a server without boosts takes.
	ChatMaxFile = 10 << 20
	// ChatMaxRead is the most messages one read returns.
	ChatMaxRead = 100

	chatMaxResponse = 8 << 20
)

// ChatError is a refusal whose text is safe and useful to show the caller.
type ChatError struct{ msg string }

func (e *ChatError) Error() string { return e.msg }

func chatErrorf(format string, a ...any) error { return &ChatError{fmt.Sprintf(format, a...)} }

// ErrChatUnknown: the request left, and no answer says whether it was carried out.
var ErrChatUnknown = errors.New("discord gave no clear answer")

// ChatConfig is one server, the bot that acts in it, and where files may come from.
type ChatConfig struct {
	Guild string
	// TokenCommand prints the bot's token; a relative path is under Root.
	TokenCommand []string
	Root         string
	// FileSources are https addresses ending in "/"; a file is sent only from
	// under one of them.
	FileSources []string
}

// Chat is a client for the messages of one server.
type Chat struct {
	cfg  ChatConfig
	base string
	api  *http.Client
	web  *http.Client

	mu    sync.Mutex
	token string
}

// NewChat checks cfg. It runs no command and dials nothing.
func NewChat(cfg ChatConfig) (*Chat, error) {
	if !IsSnowflake(cfg.Guild) {
		return nil, errors.New("guild is not a Discord id")
	}
	if len(cfg.TokenCommand) == 0 || cfg.TokenCommand[0] == "" {
		return nil, errors.New("token_command is empty")
	}
	for _, s := range cfg.FileSources {
		if u, err := url.Parse(s); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
			!strings.HasSuffix(s, "/") || strings.ContainsAny(s, "?#%") {
			return nil, fmt.Errorf("file source %q is not an https address ending in /", s)
		}
	}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Chat{cfg: cfg, base: discordAPIBase,
		api: &http.Client{Timeout: 45 * time.Second, CheckRedirect: noRedirect},
		web: &http.Client{Timeout: 45 * time.Second, CheckRedirect: noRedirect}}, nil
}

// IsSnowflake reports whether s has the form of a Discord id.
func IsSnowflake(s string) bool {
	if len(s) < 15 || len(s) > 20 {
		return false
	}
	_, err := strconv.ParseUint(s, 10, 64)
	return err == nil && s[0] != '0' && s[0] != '+'
}

func (c *Chat) botToken() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == "" {
		tok, err := runTokenCommand(c.cfg.Root, c.cfg.TokenCommand)
		if err != nil {
			return "", err
		}
		c.token = tok
	}
	return c.token, nil
}

// do makes one call and decodes a 2xx answer into out.
func (c *Chat) do(ctx context.Context, method, p, contentType string, body []byte, out any) error {
	token, err := c.botToken()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+p, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bot "+token)
	req.Header.Set("User-Agent", "DiscordBot (https://github.com/myrgic/cogos, 1.0)")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.api.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrChatUnknown, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, chatMaxResponse))
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	if ok && err == nil {
		err = json.Unmarshal(raw, out)
	}
	switch {
	case ok && err == nil:
		return nil
	case ok || resp.StatusCode >= 500:
		return fmt.Errorf("%w: status %d", ErrChatUnknown, resp.StatusCode)
	case resp.StatusCode == http.StatusUnauthorized:
		c.mu.Lock()
		c.token = "" // read it again next time: it may have been replaced
		c.mu.Unlock()
		return chatErrorf("Discord refused the bot's token")
	case resp.StatusCode == http.StatusForbidden:
		return chatErrorf("Discord does not let the bot do this in that channel")
	case resp.StatusCode == http.StatusNotFound:
		return chatErrorf("Discord has no such channel that the bot can see")
	case resp.StatusCode == http.StatusTooManyRequests:
		return chatErrorf("Discord asks to slow down; try again in %s seconds", orUnknown(resp.Header.Get("Retry-After")))
	}
	var why struct {
		Message string `json:"message"`
		Code    int    `json:"code"`
	}
	_ = json.Unmarshal(raw, &why)
	return chatErrorf("Discord refused it: %s (code %d)", orUnknown(why.Message), why.Code)
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// ChatChannel is one channel or open thread.
type ChatChannel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	// In is the name of the category of a channel, or of the channel of a thread.
	In    string `json:"in,omitempty"`
	Topic string `json:"topic,omitempty"`
}

var chatKinds = map[int]string{0: "text", 2: "voice", 5: "announcement", 10: "thread", 11: "thread", 12: "thread", 13: "stage", 15: "forum", 16: "media"}

// Channels lists the server's channels in the order Discord shows them, then
// its open threads.
func (c *Chat) Channels(ctx context.Context) ([]ChatChannel, error) {
	var channels []DiscordChannel
	if err := c.do(ctx, http.MethodGet, "/guilds/"+c.cfg.Guild+"/channels", "", nil, &channels); err != nil {
		return nil, err
	}
	var open struct {
		Threads []DiscordChannel `json:"threads"`
	}
	if err := c.do(ctx, http.MethodGet, "/guilds/"+c.cfg.Guild+"/threads/active", "", nil, &open); err != nil {
		return nil, err
	}
	names, order := map[string]string{}, map[string]int{}
	for _, ch := range channels {
		names[ch.ID], order[ch.ID] = ch.Name, ch.Position
	}
	parent := func(ch DiscordChannel) string {
		if ch.ParentID == nil {
			return ""
		}
		return *ch.ParentID
	}
	slices.SortStableFunc(channels, func(a, b DiscordChannel) int {
		pa, pb := parent(a), parent(b)
		if pa != pb {
			if pa == "" || pb == "" { // channels in no category come first
				return strings.Compare(pa, pb)
			}
			if d := order[pa] - order[pb]; d != 0 {
				return d
			}
			return strings.Compare(pa, pb)
		}
		return a.Position - b.Position
	})
	out := []ChatChannel{}
	for _, ch := range append(channels, open.Threads...) {
		if kind := chatKinds[ch.Type]; kind != "" {
			out = append(out, ChatChannel{ID: ch.ID, Name: ch.Name, Kind: kind, In: names[parent(ch)], Topic: ch.Topic})
		}
	}
	return out, nil
}

// inGuild refuses a channel of any other server: the bot may be in several.
func (c *Chat) inGuild(ctx context.Context, channel string) error {
	if !IsSnowflake(channel) {
		return chatErrorf("channel must be a channel's id, as discord_channels lists it")
	}
	var ch DiscordChannel
	if err := c.do(ctx, http.MethodGet, "/channels/"+channel, "", nil, &ch); err != nil {
		return err
	}
	if ch.GuildID != c.cfg.Guild {
		return chatErrorf("Discord has no such channel that the bot can see")
	}
	return nil
}

// ChatFile is an attachment of a message.
type ChatFile struct {
	Name string `json:"filename"`
	URL  string `json:"url"`
	Size int64  `json:"size"`
}

// ChatMessage is one message as a reader needs it.
type ChatMessage struct {
	ID       string     `json:"id"`
	At       string     `json:"at"`
	EditedAt string     `json:"edited_at,omitempty"`
	Author   string     `json:"author"`
	AuthorID string     `json:"author_id"`
	Bot      bool       `json:"bot,omitempty"`
	Text     string     `json:"text"`
	ReplyTo  string     `json:"reply_to,omitempty"`
	Files    []ChatFile `json:"files,omitempty"`
}

type chatWireMessage struct {
	ID        string `json:"id"`
	Content   string `json:"content"`
	Timestamp string `json:"timestamp"`
	Edited    string `json:"edited_timestamp"`
	Author    struct {
		ID         string `json:"id"`
		Username   string `json:"username"`
		GlobalName string `json:"global_name"`
		Bot        bool   `json:"bot"`
	} `json:"author"`
	Reference *struct {
		MessageID string `json:"message_id"`
	} `json:"message_reference"`
	Attachments []ChatFile `json:"attachments"`
}

func (m chatWireMessage) message() ChatMessage {
	out := ChatMessage{ID: m.ID, At: m.Timestamp, EditedAt: m.Edited, Author: m.Author.GlobalName, AuthorID: m.Author.ID,
		Bot: m.Author.Bot, Text: m.Content, Files: m.Attachments}
	if out.Author == "" {
		out.Author = m.Author.Username
	}
	if m.Reference != nil {
		out.ReplyTo = m.Reference.MessageID
	}
	return out
}

// Read returns up to limit messages, oldest first: the newest, or those before
// or after a message id.
func (c *Chat) Read(ctx context.Context, channel, before, after string, limit int) ([]ChatMessage, error) {
	if before != "" && after != "" {
		return nil, chatErrorf("give before or after, not both")
	}
	if limit < 1 || limit > ChatMaxRead {
		return nil, chatErrorf("limit must be 1 to %d", ChatMaxRead)
	}
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	for name, id := range map[string]string{"before": before, "after": after} {
		if id == "" {
			continue
		}
		if !IsSnowflake(id) {
			return nil, chatErrorf("%s must be a message's id", name)
		}
		q.Set(name, id)
	}
	if err := c.inGuild(ctx, channel); err != nil {
		return nil, err
	}
	var wire []chatWireMessage
	if err := c.do(ctx, http.MethodGet, "/channels/"+channel+"/messages?"+q.Encode(), "", nil, &wire); err != nil {
		return nil, err
	}
	out := make([]ChatMessage, 0, len(wire))
	for _, m := range slices.Backward(wire) { // Discord answers newest first
		out = append(out, m.message())
	}
	return out, nil
}

// Send posts one message and returns its id. nonce (at most 25 characters)
// makes a repeat within a few minutes return the first message instead of a
// second one. No mention in text notifies anybody.
func (c *Chat) Send(ctx context.Context, channel, text, fileURL, nonce string) (string, error) {
	if strings.TrimSpace(text) == "" && fileURL == "" {
		return "", chatErrorf("there is nothing to send")
	}
	if n := len(utf16.Encode([]rune(text))); n > ChatMaxText {
		return "", chatErrorf("text is %d characters; Discord takes %d in one message", n, ChatMaxText)
	}
	if err := c.inGuild(ctx, channel); err != nil {
		return "", noSend(err)
	}
	payload := map[string]any{"content": text, "nonce": nonce, "enforce_nonce": true,
		"allowed_mentions": map[string]any{"parse": []string{}}}
	var name string
	var data []byte
	if fileURL != "" {
		var err error
		if name, data, err = c.fetchFile(ctx, fileURL); err != nil {
			return "", err
		}
		payload["attachments"] = []map[string]any{{"id": 0, "filename": name}}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	contentType := "application/json"
	if fileURL != "" {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		if err := w.WriteField("payload_json", string(body)); err != nil {
			return "", err
		}
		part, err := w.CreateFormFile("files[0]", name)
		if err != nil {
			return "", err
		}
		if _, err := part.Write(data); err != nil {
			return "", err
		}
		if err := w.Close(); err != nil {
			return "", err
		}
		body, contentType = buf.Bytes(), w.FormDataContentType()
	}
	var sent chatWireMessage
	if err := c.do(ctx, http.MethodPost, "/channels/"+channel+"/messages", contentType, body, &sent); err != nil {
		return "", err
	}
	if sent.ID == "" {
		return "", ErrChatUnknown
	}
	return sent.ID, nil
}

// noSend words a failure from before the message left, so that it is never
// taken for a message whose fate is unknown.
func noSend(err error) error {
	if errors.Is(err, ErrChatUnknown) {
		return chatErrorf("Discord could not be reached; nothing was sent")
	}
	return err
}

// fetchFile reads a file from under one of the configured sources.
func (c *Chat) fetchFile(ctx context.Context, raw string) (name string, data []byte, err error) {
	u, err := url.Parse(raw)
	plain := err == nil && u.User == nil && !strings.ContainsAny(raw, "?#%\\") && u.Path == path.Clean(u.Path)
	if !plain || !slices.ContainsFunc(c.cfg.FileSources, func(s string) bool { return strings.HasPrefix(raw, s) }) {
		return "", nil, chatErrorf("file_url is not under one of the places files may be sent from: %s",
			orUnknown(strings.Join(c.cfg.FileSources, ", ")))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return "", nil, err
	}
	resp, err := c.web.Do(req)
	if err != nil {
		return "", nil, chatErrorf("the file could not be fetched; nothing was sent")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, chatErrorf("the file could not be fetched (status %d); nothing was sent", resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, ChatMaxFile+1))
	if err != nil {
		return "", nil, chatErrorf("the file could not be fetched; nothing was sent")
	}
	if len(data) > ChatMaxFile {
		return "", nil, chatErrorf("the file is over %d MB; nothing was sent", ChatMaxFile>>20)
	}
	return path.Base(u.Path), data, nil
}
