package slackrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// defaultAPIBase is Slack's Web API root. Tests point apiClient at an
// httptest server instead.
const defaultAPIBase = "https://slack.com/api/"

// apiClient is the minimal Slack Web API client the relay needs: four
// methods, JSON in and out. Tokens are passed per call and never stored here,
// so the client can be shared between the bot-token and app-token paths.
type apiClient struct {
	base string
	http *http.Client
}

func newAPIClient() *apiClient {
	return &apiClient{base: defaultAPIBase, http: &http.Client{Timeout: 20 * time.Second}}
}

type apiResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// call POSTs body as JSON to method and decodes the reply into out. A reply
// with ok=false is an error carrying Slack's error code; the token is never
// part of any error text.
func (c *apiClient) call(ctx context.Context, method, token string, body, out any) error {
	var payload []byte
	contentType := ""
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("slack %s: encode: %w", method, err)
		}
		contentType = "application/json; charset=utf-8"
	}
	return c.do(ctx, method, token, contentType, payload, out)
}

// callForm is call with a form-encoded body.
func (c *apiClient) callForm(ctx context.Context, method, token string, form url.Values, out any) error {
	return c.do(ctx, method, token, "application/x-www-form-urlencoded", []byte(form.Encode()), out)
}

func (c *apiClient) do(ctx context.Context, method, token, contentType string, payload []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.base, "/")+"/"+method, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("slack %s: %w", method, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("slack %s: %w", method, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("slack %s: read: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("slack %s: http %d", method, resp.StatusCode)
	}
	var base apiResponse
	if err := json.Unmarshal(raw, &base); err != nil {
		return fmt.Errorf("slack %s: decode: %w", method, err)
	}
	if !base.OK {
		return fmt.Errorf("slack %s: %s", method, base.Error)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("slack %s: decode: %w", method, err)
		}
	}
	return nil
}

type authInfo struct {
	TeamID string `json:"team_id"`
	UserID string `json:"user_id"`
	BotID  string `json:"bot_id"`
}

func (c *apiClient) authTest(ctx context.Context, botToken string) (authInfo, error) {
	var out authInfo
	err := c.call(ctx, "auth.test", botToken, nil, &out)
	return out, err
}

// connectionsOpen trades the app-level token for a one-use Socket Mode URL.
func (c *apiClient) connectionsOpen(ctx context.Context, appToken string) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if err := c.call(ctx, "apps.connections.open", appToken, nil, &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", fmt.Errorf("slack apps.connections.open: empty url")
	}
	return out.URL, nil
}

type historyMessage struct {
	Type     string `json:"type"`
	Subtype  string `json:"subtype"`
	User     string `json:"user"`
	BotID    string `json:"bot_id"`
	Text     string `json:"text"`
	TS       string `json:"ts"`
	ThreadTS string `json:"thread_ts"`
}

type historyPage struct {
	Messages         []historyMessage `json:"messages"`
	HasMore          bool             `json:"has_more"`
	ResponseMetadata struct {
		NextCursor string `json:"next_cursor"`
	} `json:"response_metadata"`
	NextCursor string `json:"-"`
}

// conversationsHistory reads one page of a channel's messages after oldest
// (exclusive). It needs the bot's channels:history scope.
func (c *apiClient) conversationsHistory(ctx context.Context, botToken, channel, oldest, cursor string, limit int) (historyPage, error) {
	form := url.Values{"channel": {channel}, "oldest": {oldest}, "inclusive": {"false"}, "limit": {strconv.Itoa(limit)}}
	if cursor != "" {
		form.Set("cursor", cursor)
	}
	var out historyPage
	// Read methods take form-encoded bodies; JSON bodies are documented for
	// write methods only.
	if err := c.callForm(ctx, "conversations.history", botToken, form, &out); err != nil {
		return historyPage{}, err
	}
	out.NextCursor = out.ResponseMetadata.NextCursor
	return out, nil
}

type postMessage struct {
	Channel     string `json:"channel"`
	Text        string `json:"text"`
	ThreadTS    string `json:"thread_ts,omitempty"`
	UnfurlLinks bool   `json:"unfurl_links"`
	UnfurlMedia bool   `json:"unfurl_media"`
}

func (c *apiClient) postMessage(ctx context.Context, botToken string, m postMessage) (string, error) {
	var out struct {
		TS string `json:"ts"`
	}
	if err := c.call(ctx, "chat.postMessage", botToken, m, &out); err != nil {
		return "", err
	}
	return out.TS, nil
}
