package slackrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// defaultAPIBase is Slack's Web API root. Tests point apiClient at an
// httptest server instead.
const defaultAPIBase = "https://slack.com/api/"

// apiClient is the minimal Slack Web API client the relay needs: three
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
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("slack %s: encode: %w", method, err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.base, "/")+"/"+method, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("slack %s: %w", method, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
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
