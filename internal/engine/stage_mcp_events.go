// MCP Events on the Stage's OAuth door: the ChatGPT wake.
//
// A port of the retired Python Stage's mcp_events.py (the room.cog_message
// half), so a connector client such as Cog Dot (ChatGPT) can ask to be woken
// when Cog finishes a reply in a room it can reach. The protocol is OpenAI's
// MCP Events extension:
//
//   - initialize advertises capabilities.events = {} (the go-sdk has no field
//     for it, so the initialize response is amended on the way out);
//   - events/list, events/subscribe and events/unsubscribe are JSON-RPC
//     methods the SDK does not know, so the OAuth door answers them itself
//     and hands every other request to the SDK byte for byte;
//   - the client supplies an HTTPS callback and a whsec_ secret; the kernel
//     verifies the callback with a signed challenge before it activates, and
//     signs every delivery with Standard Webhooks headers.
//
// What fires: KernelStageFrontTurner calls OnReply once per finished reply.
// Only a reply to a person-sourced turn wakes anyone (the Python allowlist),
// only subscriptions for that room whose recipient is the subscribing client
// itself, only while that client can still reach the room, and at most 30
// deliveries per subscription (and per client and room) per hour.
//
// The callback is never trusted: https on port 443 only, a DNS name (no IP
// literal, no credentials, no fragment), every resolved address must be
// public, the connection dials the vetted address with the name kept for TLS,
// no proxy, no redirects, a 15 s deadline and a 4 KiB response cap.
//
// Subscriptions persist as one 0600 JSON file under the workspace
// (.cog/var/stage/mcp_events.json); a corrupt file is moved aside and the
// store starts empty. Nothing about deliveries is persisted but a log line
// with ids, the callback host and the outcome (never the path, the secret or
// the text).
package engine

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	stageEventRoomCogMessage = "room.cog_message"
	stageEventsHomeRoom      = "a1c4ef"
	stageEventsCogDotRoom    = "e354e6" // CogDot: the default room for room.cog_message

	stageEventsSubCap         = 30 // deliveries per subscription (and per client+room) per window
	stageEventsSubWindow      = time.Hour
	stageEventsDefaultTTL     = 7 * 24 * time.Hour
	stageEventsMaxTTL         = 30 * 24 * time.Hour
	stageEventsVerifyCache    = 6 * time.Hour
	stageEventsMaxCallbackURL = 2048
	stageEventsMaxBody        = 256 << 10 // one event, and the largest events/* request answered
	stageEventsMaxResponse    = 4096
	stageEventsConnectTimeout = 5 * time.Second
	stageEventsReadTimeout    = 10 * time.Second
	stageEventsDeadline       = 15 * time.Second // the whole exchange, so a drip-fed answer cannot hold it
	stageEventsTextCap        = 2000
	stageEventsAttempts       = 4
	// stageEventsPeekCap is how much of a POST body the door reads to decide
	// whether it is an events/* call. A larger body is never one; it goes to
	// the SDK untouched (prefix replayed, rest streamed).
	stageEventsPeekCap = 4 << 20

	stageEventsErrInvalidParams  = -32602
	stageEventsErrMethodNotFound = -32601
	stageEventsErrForbidden      = -32003
	stageEventsErrCallback       = -32015 // CallbackEndpointError (spec)
	stageEventsErrInternal       = -32603
	stageEventsErrTooLarge       = -32600
)

// stageEventsPersonSources is rooms.py MCP_EVENTS_PERSON_SOURCES: the turn
// sources that count as a person prompting the room ("" is Python's None).
// An allowlist, not a denylist: a meeting, cron, heartbeat, worker or agent
// turn never wakes anyone.
var stageEventsPersonSources = map[string]bool{
	"": true, "pad": true, "cli": true, "local": true, "connector": true, "claude-web": true,
}

var (
	stageEventsSecretRE = regexp.MustCompile(`^whsec_[A-Za-z0-9+/]+={0,2}$`)
	stageEventsRoomRE   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// stageEventsExtraNets are the ranges mcp_events.py blocked that
// oauthPublicIP does not already refuse.
var stageEventsExtraNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{
		"192.88.99.0/24", // 6to4 relay anycast
		"::/96",          // IPv4-compatible
		"2001::/23",      // IETF protocol assignments (Teredo inside)
		"2002::/16",      // 6to4: can embed a private v4
		"3fff::/20",      // documentation
	} {
		if _, n, err := net.ParseCIDR(c); err == nil {
			out = append(out, n)
		}
	}
	return out
}()

func stageEventsPublicIP(ip net.IP) bool {
	if !oauthPublicIP(ip) {
		return false
	}
	if ip.To4() != nil {
		ip = ip.To4()
	}
	for _, n := range stageEventsExtraNets {
		if n.Contains(ip) {
			return false
		}
	}
	return ip.IsGlobalUnicast()
}

// stageEventsError is a JSON-RPC error with the spec's data.reason.
type stageEventsError struct {
	code   int
	msg    string
	reason string
}

func (e *stageEventsError) Error() string { return e.msg }

func (e *stageEventsError) payload() map[string]any {
	p := map[string]any{"code": e.code, "message": e.msg}
	if e.reason != "" {
		p["data"] = map[string]any{"reason": e.reason}
	}
	return p
}

func stageEventsErr(code int, msg, reason string) *stageEventsError {
	return &stageEventsError{code: code, msg: msg, reason: reason}
}

// stageEventsSub is one subscription as stored. Times are unix milliseconds.
type stageEventsSub struct {
	ID         string `json:"id"`
	Owner      string `json:"owner"`
	Origin     string `json:"origin"` // the subscribing client_id; also the only recipient
	Name       string `json:"name"`
	Room       string `json:"room"` // Python room id (e354e6)
	Recipient  string `json:"recipient"`
	URL        string `json:"url"`
	Secret     string `json:"secret"`
	ExpiresAt  int64  `json:"expires_at"`
	VerifiedAt int64  `json:"verified_at"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

// stageMCPEventsConfig wires the service to the server. Every func may be nil
// in a test that does not reach it.
type stageMCPEventsConfig struct {
	// Path is the subscription file; "" keeps subscriptions in memory only.
	Path string
	// Reach reports whether a client (its OAuth client_id) can reach a Python
	// room through the connector now. nil: no room is reachable.
	Reach func(origin, pythonRoom string) bool
	// PythonRoomOf maps the kernel room a reply landed in to its Python id.
	PythonRoomOf func(kernelRoom string) (string, bool)

	// Test seams.
	now       func() time.Time
	lookup    func(ctx context.Context, host string) ([]net.IP, error)
	dial      func(ctx context.Context, network, addr string) (net.Conn, error)
	tlsConfig *tls.Config
	sleep     func(ctx context.Context, d time.Duration)
}

// stageMCPEvents is the service: the store, the JSON-RPC methods, the
// callback client and the reply hook.
type stageMCPEvents struct {
	cfg stageMCPEventsConfig

	mu         sync.Mutex
	subs       map[string]*stageEventsSub
	gen        map[string]int         // bumped by every unsubscribe, so a subscribe mid-verify notices
	deliveries map[string][]time.Time // cap windows, in memory

	wg sync.WaitGroup // spawned deliveries (tests wait on it)
}

func newStageMCPEvents(cfg stageMCPEventsConfig) *stageMCPEvents {
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.sleep == nil {
		cfg.sleep = func(ctx context.Context, d time.Duration) {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
			}
		}
	}
	e := &stageMCPEvents{cfg: cfg, subs: map[string]*stageEventsSub{}, gen: map[string]int{}, deliveries: map[string][]time.Time{}}
	e.load()
	return e
}

// ---------------------------------------------------------------- store

func (e *stageMCPEvents) load() {
	if e.cfg.Path == "" {
		return
	}
	data, err := os.ReadFile(e.cfg.Path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("stage events: read subscriptions", "err", err)
		}
		return
	}
	var doc struct {
		Subscriptions map[string]*stageEventsSub `json:"subscriptions"`
	}
	if err := json.Unmarshal(data, &doc); err != nil || doc.Subscriptions == nil {
		// Corrupt or truncated: move it aside under a unique name and start
		// empty, so one bad file cannot fail every events/* call forever.
		aside := fmt.Sprintf("%s.corrupt-%d-%d", e.cfg.Path, time.Now().Unix(), os.Getpid())
		if rerr := os.Rename(e.cfg.Path, aside); rerr != nil {
			slog.Warn("stage events: subscriptions unreadable and could not be moved aside", "err", rerr)
		} else {
			slog.Warn("stage events: subscriptions unreadable; moved aside", "aside", filepath.Base(aside))
		}
		return
	}
	for id, s := range doc.Subscriptions {
		if s != nil && s.ID == id {
			e.subs[id] = s
		}
	}
}

// saveLocked writes the store; e.mu must be held.
func (e *stageMCPEvents) saveLocked() error {
	if e.cfg.Path == "" {
		return nil
	}
	data, err := json.MarshalIndent(map[string]any{"subscriptions": e.subs}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(e.cfg.Path), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(e.cfg.Path, data)
}

func (e *stageMCPEvents) activeLocked(nowMS int64) []*stageEventsSub {
	out := make([]*stageEventsSub, 0, len(e.subs))
	for _, s := range e.subs {
		if s.ExpiresAt > nowMS {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ---------------------------------------------------------------- definitions

var stageEventsPayloadSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"event_id":       map[string]any{"type": "string"},
		"room":           map[string]any{"type": "string"},
		"recipient":      map[string]any{"type": "string"},
		"text":           map[string]any{"type": "string"},
		"correlation_id": map[string]any{"type": "string"},
		"timestamp":      map[string]any{"type": "string"},
	},
	"required":             []string{"event_id", "room", "recipient", "text", "correlation_id", "timestamp"},
	"additionalProperties": false,
}

func stageEventDefinitions() []map[string]any {
	return []map[string]any{{
		"name": stageEventRoomCogMessage,
		"description": "Wake me when Cog finishes a reply to a person-sourced message (including my own post through the " +
			"connector) in a room I can reach. To be woken for the CogDot room (e354e6) subscribe with " +
			"arguments {} (room defaults to e354e6); for Home pass {\"room\": \"a1c4ef\"}. Any other room must be " +
			"one I opened or hold an attach_room binding for, else -32003 room_not_reachable. The recipient " +
			"is always the subscribing client's own id (it may be omitted; naming another client is refused). " +
			"Capped at 30 deliveries per subscription per hour.",
		"delivery": []string{"webhook"},
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"room": map[string]any{"type": "string", "default": stageEventsCogDotRoom,
					"description": "Room id to be woken for. Default " + stageEventsCogDotRoom + " (CogDot). Must be reachable " +
						"by this client: Home, a room it opened, or one it holds a binding for."},
				"recipient": map[string]any{"type": "string",
					"description": "Optional. If given it must equal this client's own OAuth client_id."},
			},
			"required":             []string{},
			"additionalProperties": false,
		},
		"payloadSchema": stageEventsPayloadSchema,
	}}
}

// ---------------------------------------------------------------- validation

func stageEventsCheckPrincipal(p stageOAuthPrincipal) *stageEventsError {
	if p.Actor != oauthActor || !stageOAuthRegistered(p.ClientID) {
		return stageEventsErr(stageEventsErrForbidden, "forbidden: events are available to registered connector clients only", "not_registered")
	}
	return nil
}

// stageEventsRoomArgs is _check_room_args: {room, recipient}, room defaulting
// to CogDot and recipient forced to the caller.
func stageEventsRoomArgs(raw json.RawMessage, origin string) (room string, err *stageEventsError) {
	args := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(raw)) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if json.Unmarshal(raw, &args) != nil {
			return "", stageEventsErr(stageEventsErrInvalidParams, "arguments must be an object", "invalid_arguments")
		}
	}
	for k := range args {
		if k != "room" && k != "recipient" {
			return "", stageEventsErr(stageEventsErrInvalidParams, "arguments may only contain room and recipient", "invalid_arguments")
		}
	}
	room = stageEventsCogDotRoom
	if v, ok := args["room"]; ok && string(v) != "null" {
		if json.Unmarshal(v, &room) != nil || !stageEventsRoomRE.MatchString(room) {
			return "", stageEventsErr(stageEventsErrInvalidParams, "room must be a room id string", "invalid_arguments")
		}
	}
	if v, ok := args["recipient"]; ok && string(v) != "null" {
		var rec string
		if json.Unmarshal(v, &rec) != nil || rec != origin {
			return "", stageEventsErr(stageEventsErrInvalidParams, "recipient must be the subscribing client itself", "recipient_not_allowed")
		}
	}
	return room, nil
}

// stageEventsSecretKey validates a whsec_ secret and returns the HMAC key.
func stageEventsSecretKey(secret string) ([]byte, *stageEventsError) {
	if !stageEventsSecretRE.MatchString(secret) {
		return nil, stageEventsErr(stageEventsErrInvalidParams, "secret must be a whsec_ value", "invalid_secret")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return nil, stageEventsErr(stageEventsErrInvalidParams, "secret is not valid base64", "invalid_secret")
	}
	if len(key) < 24 || len(key) > 64 {
		return nil, stageEventsErr(stageEventsErrInvalidParams, "secret must decode to 24-64 bytes", "invalid_secret")
	}
	return key, nil
}

// stageEventsParseCallback is parse_callback.
func stageEventsParseCallback(raw string) (*url.URL, *stageEventsError) {
	bad := func(msg string) (*url.URL, *stageEventsError) {
		return nil, stageEventsErr(stageEventsErrInvalidParams, msg, "invalid_callback_url")
	}
	if raw == "" || len(raw) > stageEventsMaxCallbackURL {
		return bad("callback url is missing or too long")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return bad("callback url is malformed")
	}
	if u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return bad("callback url must be an https URL with no credentials or fragment")
	}
	if net.ParseIP(u.Hostname()) != nil || strings.HasPrefix(u.Host, "[") {
		return bad("callback host must be a DNS name, not an IP literal")
	}
	if p := u.Port(); p != "" && p != "443" {
		return bad("callback url must use the default HTTPS port (443)")
	}
	for _, r := range u.Hostname() {
		if r > 0x7f {
			return bad("callback host must be ASCII")
		}
	}
	return u, nil
}

// stageEventsSubID is subscription_id: stable per (actor, client, url, name,
// arguments), so a re-subscribe refreshes the same record.
func stageEventsSubID(actor, origin, callback, name, room string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode([]any{actor, origin, callback, name, map[string]string{"recipient": origin, "room": room}})
	sum := sha256.Sum256(bytes.TrimRight(buf.Bytes(), "\n"))
	return "sub_" + hex.EncodeToString(sum[:])[:32]
}

func stageEventsISO(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05Z")
}

// ---------------------------------------------------------------- handlers

type stageEventsSubscribeParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Delivery  json.RawMessage `json:"delivery"`
	TTLMs     json.RawMessage `json:"ttlMs"`
}

type stageEventsDelivery struct {
	Mode   string `json:"mode"`
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

func (e *stageMCPEvents) reach(origin, room string) bool {
	return e.cfg.Reach != nil && e.cfg.Reach(origin, room)
}

func (e *stageMCPEvents) subscribe(ctx context.Context, p stageOAuthPrincipal, raw json.RawMessage) (map[string]any, *stageEventsError) {
	if err := stageEventsCheckPrincipal(p); err != nil {
		return nil, err
	}
	var params stageEventsSubscribeParams
	if json.Unmarshal(raw, &params) != nil {
		return nil, stageEventsErr(stageEventsErrInvalidParams, "params must be an object", "invalid_params")
	}
	if params.Name != stageEventRoomCogMessage {
		return nil, stageEventsErr(stageEventsErrInvalidParams, "unknown event name", "unknown_event")
	}
	room, aerr := stageEventsRoomArgs(params.Arguments, p.ClientID)
	if aerr != nil {
		return nil, aerr
	}
	if !e.reach(p.ClientID, room) {
		return nil, stageEventsErr(stageEventsErrForbidden, "forbidden: that room is not reachable by this client through the connector", "room_not_reachable")
	}
	var d stageEventsDelivery
	if len(params.Delivery) == 0 || json.Unmarshal(params.Delivery, &d) != nil || d.Mode != "webhook" {
		return nil, stageEventsErr(stageEventsErrInvalidParams, "delivery.mode must be webhook", "invalid_delivery")
	}
	if _, err := stageEventsSecretKey(d.Secret); err != nil {
		return nil, err
	}
	if _, err := stageEventsParseCallback(d.URL); err != nil {
		return nil, err
	}
	ttl := stageEventsDefaultTTL
	if t := bytes.TrimSpace(params.TTLMs); len(t) > 0 {
		if string(t) == "null" {
			// Python's "no expiry". Never unbounded here: the longest TTL, and
			// refreshBefore tells the client when to come back.
			ttl = stageEventsMaxTTL
		} else {
			n, err := strconv.ParseInt(string(t), 10, 64)
			if err != nil || n <= 0 {
				return nil, stageEventsErr(stageEventsErrInvalidParams, "ttlMs must be a positive integer or null", "invalid_ttl")
			}
			if n > int64(stageEventsMaxTTL/time.Millisecond) {
				ttl = stageEventsMaxTTL
			} else {
				ttl = time.Duration(n) * time.Millisecond
			}
		}
	}
	now := e.cfg.now()
	nowMS := now.UnixMilli()
	sid := stageEventsSubID(p.Actor, p.ClientID, d.URL, params.Name, room)

	e.mu.Lock()
	existing := e.subs[sid]
	var verifiedAt int64
	fresh := true
	if existing != nil && existing.Secret == d.Secret && existing.VerifiedAt > 0 &&
		now.Sub(time.UnixMilli(existing.VerifiedAt)) < stageEventsVerifyCache {
		fresh = false
		verifiedAt = existing.VerifiedAt
	}
	gen := e.gen[sid]
	e.mu.Unlock()

	if fresh {
		if err := e.verifyCallback(ctx, d.URL, d.Secret, sid); err != nil {
			return nil, err
		}
		verifiedAt = nowMS
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gen[sid] != gen {
		// An unsubscribe for this id landed while the callback was verified:
		// the unsubscribe wins and nothing activates.
		return nil, stageEventsErr(stageEventsErrInvalidParams, "subscription was cancelled during verification", "cancelled")
	}
	created := nowMS
	if prev := e.subs[sid]; prev != nil {
		created = prev.CreatedAt
	}
	rec := &stageEventsSub{
		ID: sid, Owner: p.Actor, Origin: p.ClientID, Name: params.Name, Room: room, Recipient: p.ClientID,
		URL: d.URL, Secret: d.Secret, ExpiresAt: now.Add(ttl).UnixMilli(), VerifiedAt: verifiedAt,
		CreatedAt: created, UpdatedAt: nowMS,
	}
	prev := e.subs[sid]
	e.subs[sid] = rec
	if err := e.saveLocked(); err != nil {
		if prev != nil {
			e.subs[sid] = prev
		} else {
			delete(e.subs, sid)
		}
		slog.Warn("stage events: save subscription", "err", err)
		return nil, stageEventsErr(stageEventsErrInternal, "subscription could not be recorded", "store_failed")
	}
	slog.Info("stage events: subscribed", "sub", sid[:20], "room", room, "client", p.ClientID, "expires", stageEventsISO(rec.ExpiresAt))
	return map[string]any{"id": sid, "refreshBefore": stageEventsISO(rec.ExpiresAt), "cursor": nil, "truncated": false}, nil
}

func (e *stageMCPEvents) unsubscribe(p stageOAuthPrincipal, raw json.RawMessage) (map[string]any, *stageEventsError) {
	if err := stageEventsCheckPrincipal(p); err != nil {
		return nil, err
	}
	var params stageEventsSubscribeParams
	if json.Unmarshal(raw, &params) != nil {
		return nil, stageEventsErr(stageEventsErrInvalidParams, "params must be an object", "invalid_params")
	}
	if params.Name != stageEventRoomCogMessage {
		return nil, stageEventsErr(stageEventsErrInvalidParams, "unknown event name", "unknown_event")
	}
	room, aerr := stageEventsRoomArgs(params.Arguments, p.ClientID) // no reach check: leaving is always allowed
	if aerr != nil {
		return nil, aerr
	}
	var d stageEventsDelivery
	if len(params.Delivery) == 0 || json.Unmarshal(params.Delivery, &d) != nil || d.URL == "" {
		return nil, stageEventsErr(stageEventsErrInvalidParams, "delivery.url is required", "invalid_delivery")
	}
	sid := stageEventsSubID(p.Actor, p.ClientID, d.URL, params.Name, room)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.gen[sid]++ // even when absent: a subscribe still verifying must notice
	if rec := e.subs[sid]; rec != nil && rec.Owner == p.Actor && rec.Origin == p.ClientID {
		delete(e.subs, sid)
		if err := e.saveLocked(); err != nil {
			slog.Warn("stage events: save after unsubscribe", "err", err)
		}
		slog.Info("stage events: unsubscribed", "sub", sid[:20], "room", room, "client", p.ClientID)
	}
	return map[string]any{}, nil
}

func (e *stageMCPEvents) dispatch(ctx context.Context, p stageOAuthPrincipal, method string, params json.RawMessage) (any, *stageEventsError) {
	switch method {
	case "events/list":
		if err := stageEventsCheckPrincipal(p); err != nil {
			return nil, err
		}
		return map[string]any{"events": stageEventDefinitions()}, nil
	case "events/subscribe":
		return e.subscribe(ctx, p, params)
	case "events/unsubscribe":
		return e.unsubscribe(p, params)
	}
	return nil, stageEventsErr(stageEventsErrMethodNotFound, "method not found: "+method, "method_not_found")
}

// ---------------------------------------------------------------- callback client

func stageEventsSign(key []byte, msgID string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(msgID + "." + strconv.FormatInt(ts, 10) + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func stageEventsRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (e *stageMCPEvents) resolvePublic(ctx context.Context, u *url.URL) ([]net.IP, *stageEventsError) {
	host := u.Hostname()
	var ips []net.IP
	var err error
	if e.cfg.lookup != nil {
		ips, err = e.cfg.lookup(ctx, host)
	} else {
		var addrs []net.IPAddr
		addrs, err = net.DefaultResolver.LookupIPAddr(ctx, host)
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	if err != nil {
		return nil, stageEventsErr(stageEventsErrCallback, "callback host does not resolve", "unreachable")
	}
	if len(ips) == 0 {
		return nil, stageEventsErr(stageEventsErrCallback, "callback host has no addresses", "unreachable")
	}
	for _, ip := range ips {
		if !stageEventsPublicIP(ip) {
			// Strict: ANY non-public answer blocks the URL.
			return nil, stageEventsErr(stageEventsErrInvalidParams, "callback url resolves to a non-public address", "callback_url_blocked")
		}
	}
	return ips, nil
}

// post sends one signed body to the vetted addresses of u and returns the
// status and at most stageEventsMaxResponse bytes of the answer.
func (e *stageMCPEvents) post(ctx context.Context, u *url.URL, headers map[string]string, body []byte) (int, []byte, *stageEventsError) {
	ips, rerr := e.resolvePublic(ctx, u)
	if rerr != nil {
		return 0, nil, rerr
	}
	dialer := &net.Dialer{Timeout: stageEventsConnectTimeout}
	dial := e.cfg.dial
	if dial == nil {
		dial = dialer.DialContext
	}
	tlsCfg := e.cfg.tlsConfig
	if tlsCfg == nil {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	tlsCfg = tlsCfg.Clone()
	tlsCfg.ServerName = u.Hostname() // verify against the name, dial the vetted IP
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var last error
			for _, ip := range ips {
				c, err := dial(ctx, network, net.JoinHostPort(ip.String(), "443"))
				if err == nil {
					return c, nil
				}
				last = err
			}
			return nil, last
		},
		TLSClientConfig:       tlsCfg,
		DisableKeepAlives:     true,
		DisableCompression:    true, // the response cap counts wire bytes
		ResponseHeaderTimeout: stageEventsReadTimeout,
		TLSHandshakeTimeout:   stageEventsConnectTimeout,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport:     tr,
		Timeout:       stageEventsDeadline,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx, cancel := context.WithTimeout(ctx, stageEventsDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, stageEventsErr(stageEventsErrInvalidParams, "callback url is malformed", "invalid_callback_url")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "cogos-stage-events/1")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Timeout") {
			return 0, nil, stageEventsErr(stageEventsErrCallback, "callback timed out", "timeout")
		}
		return 0, nil, stageEventsErr(stageEventsErrCallback, "callback unreachable", "unreachable")
	}
	defer resp.Body.Close()
	buf, _ := io.ReadAll(io.LimitReader(resp.Body, stageEventsMaxResponse))
	return resp.StatusCode, buf, nil
}

func stageEventsWebhookHeaders(key []byte, msgID, subID string, when time.Time, body []byte) map[string]string {
	ts := when.Unix()
	return map[string]string{
		"webhook-id":            msgID,
		"webhook-timestamp":     strconv.FormatInt(ts, 10),
		"webhook-signature":     stageEventsSign(key, msgID, ts, body),
		"X-MCP-Subscription-Id": subID,
	}
}

// verifyCallback is the spec's signed challenge: the callback must answer 2xx
// with the same challenge string in a JSON body.
func (e *stageMCPEvents) verifyCallback(ctx context.Context, callback, secret, subID string) *stageEventsError {
	u, perr := stageEventsParseCallback(callback)
	if perr != nil {
		return perr
	}
	key, kerr := stageEventsSecretKey(secret)
	if kerr != nil {
		return kerr
	}
	challenge := stageEventsRandHex(24)
	body, _ := json.Marshal(map[string]string{"challenge": challenge, "type": "verification"})
	msgID := "msg_verification_" + stageEventsRandHex(8)
	status, resp, err := e.post(ctx, u, stageEventsWebhookHeaders(key, msgID, subID, e.cfg.now(), body), body)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return stageEventsErr(stageEventsErrCallback, "callback verification failed", "challenge_failed")
	}
	var echoed struct {
		Challenge *string `json:"challenge"`
	}
	if json.Unmarshal(resp, &echoed) != nil {
		return stageEventsErr(stageEventsErrCallback, "callback verification response was not JSON", "challenge_failed")
	}
	if echoed.Challenge == nil || subtle.ConstantTimeCompare([]byte(*echoed.Challenge), []byte(challenge)) != 1 {
		return stageEventsErr(stageEventsErrCallback, "callback verification challenge mismatch", "challenge_failed")
	}
	return nil
}

// stageEventsDeliveryResult is one delivery's outcome, for the log.
type stageEventsDeliveryResult struct {
	Accepted bool
	Status   int
	Retry    bool
	Reason   string
}

// deliver sends one event to one subscription: same event id on every
// attempt, a fresh signature each time. 3xx, 410, 413 and other 4xx (but 408
// and 429) are not retried.
func (e *stageMCPEvents) deliver(ctx context.Context, sub *stageEventsSub, eventID string, body []byte) stageEventsDeliveryResult {
	if len(body) > stageEventsMaxBody {
		return stageEventsDeliveryResult{Reason: "payload_too_large"}
	}
	u, perr := stageEventsParseCallback(sub.URL)
	if perr != nil {
		return stageEventsDeliveryResult{Reason: perr.reason}
	}
	key, kerr := stageEventsSecretKey(sub.Secret)
	if kerr != nil {
		return stageEventsDeliveryResult{Reason: kerr.reason}
	}
	var last stageEventsDeliveryResult
	for i := 0; i < stageEventsAttempts; i++ {
		status, _, err := e.post(ctx, u, stageEventsWebhookHeaders(key, eventID, sub.ID, e.cfg.now(), body), body)
		if err != nil {
			if err.reason == "callback_url_blocked" || err.reason == "invalid_callback_url" {
				return stageEventsDeliveryResult{Reason: err.reason}
			}
			last = stageEventsDeliveryResult{Retry: true, Reason: err.reason}
		} else {
			if status >= 200 && status < 300 {
				return stageEventsDeliveryResult{Accepted: true, Status: status}
			}
			if (status >= 300 && status < 400) || status == 410 || status == 413 ||
				(status >= 400 && status < 500 && status != 408 && status != 429) {
				return stageEventsDeliveryResult{Status: status}
			}
			last = stageEventsDeliveryResult{Status: status, Retry: true}
		}
		if i+1 < stageEventsAttempts {
			backoff := time.Duration(1<<i) * time.Second
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			e.cfg.sleep(ctx, backoff)
		}
	}
	return last
}

// ---------------------------------------------------------------- reply hook

// capAllowLocked records one delivery against every key iff all are under the
// cap in the window; otherwise records nothing. e.mu must be held.
func (e *stageMCPEvents) capAllowLocked(now time.Time, keys ...string) bool {
	for k, v := range e.deliveries {
		if len(v) == 0 || now.Sub(v[len(v)-1]) >= stageEventsSubWindow {
			delete(e.deliveries, k)
		}
	}
	wins := make(map[string][]time.Time, len(keys))
	ok := true
	for _, k := range keys {
		var w []time.Time
		for _, t := range e.deliveries[k] {
			if now.Sub(t) < stageEventsSubWindow {
				w = append(w, t)
			}
		}
		wins[k] = w
		if len(w) >= stageEventsSubCap {
			ok = false
		}
	}
	for k, w := range wins {
		if ok {
			w = append(w, now)
		}
		if len(w) > 0 {
			e.deliveries[k] = w
		} else {
			delete(e.deliveries, k)
		}
	}
	return ok
}

// matching returns the active subscriptions a finished reply in pythonRoom
// wakes, each re-checked (the store file is trusted for nothing): the event
// name, the room, a recipient that is the subscription's own client, reach
// now (a binding lapses, a room can be archived or made private), and the caps.
func (e *stageMCPEvents) matching(pythonRoom string) []*stageEventsSub {
	now := e.cfg.now()
	e.mu.Lock()
	cands := e.activeLocked(now.UnixMilli())
	e.mu.Unlock()
	var out []*stageEventsSub
	for _, s := range cands {
		if s.Name != stageEventRoomCogMessage || s.Room != pythonRoom || s.Origin == "" || s.Recipient != s.Origin {
			continue
		}
		if !e.reach(s.Origin, pythonRoom) {
			continue
		}
		e.mu.Lock()
		ok := e.capAllowLocked(now, "sub:"+s.ID, "room:"+s.Origin+":"+pythonRoom)
		e.mu.Unlock()
		if ok {
			cp := *s
			out = append(out, &cp)
		}
	}
	return out
}

// OnReply is the front turner's hook: once per finished reply in kernelRoom,
// with the source of the turn it answered. It never blocks the turn: matching
// is in memory and every delivery runs on its own goroutine.
func (e *stageMCPEvents) OnReply(kernelRoom, text, source string) {
	if e == nil || strings.TrimSpace(text) == "" || !stageEventsPersonSources[source] || e.cfg.PythonRoomOf == nil {
		return
	}
	pythonRoom, ok := e.cfg.PythonRoomOf(kernelRoom)
	if !ok {
		return
	}
	subs := e.matching(pythonRoom)
	if len(subs) == 0 {
		return
	}
	if r := []rune(text); len(r) > stageEventsTextCap {
		text = string(r[:stageEventsTextCap])
	}
	for _, sub := range subs {
		sub := sub
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("stage events: delivery panicked", "sub", sub.ID[:20], "panic", fmt.Sprint(r))
				}
			}()
			e.notify(context.Background(), sub, pythonRoom, text)
		}()
	}
}

func (e *stageMCPEvents) notify(ctx context.Context, sub *stageEventsSub, pythonRoom, text string) {
	when := e.cfg.now().UTC()
	ts := when.Format("2006-01-02T15:04:05Z")
	eventID := "evt-" + stageEventsRandHex(8)
	ev := map[string]any{
		"eventId":   eventID,
		"name":      sub.Name,
		"timestamp": ts,
		"data": map[string]any{
			"event_id": eventID, "room": pythonRoom, "recipient": sub.Recipient, "text": text,
			"correlation_id": "corr-" + stageEventsRandHex(6), "timestamp": ts,
		},
		"cursor": nil,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(ev)
	body := bytes.TrimRight(buf.Bytes(), "\n")
	res := e.deliver(ctx, sub, eventID, body)
	host := ""
	if u, err := url.Parse(sub.URL); err == nil {
		host = u.Hostname()
	}
	// Ids, the callback HOST and the outcome only: never the path (it can
	// carry a token), the secret or the text.
	slog.Info("stage events: delivery", "room", pythonRoom, "sub", sub.ID[:20], "name", sub.Name, "event", eventID,
		"host", host, "accepted", res.Accepted, "status", res.Status, "retry", res.Retry, "reason", res.Reason)
}

// wait blocks until every spawned delivery has finished (tests, shutdown).
func (e *stageMCPEvents) wait() { e.wg.Wait() }

// ---------------------------------------------------------------- the door

type stageEventsRPC struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// serve is the OAuth door's last step: an events/* call is answered here, an
// initialize response gets capabilities.events, and every other request goes
// to next with its body replayed untouched. r already carries the door's
// context (tool set, attribution, grant); p is the admitted principal.
func (e *stageMCPEvents) serve(w http.ResponseWriter, r *http.Request, p stageOAuthPrincipal, next http.Handler) {
	if e == nil || r.Method != http.MethodPost || r.Body == nil {
		next.ServeHTTP(w, r)
		return
	}
	peek, err := io.ReadAll(io.LimitReader(r.Body, stageEventsPeekCap+1))
	if err != nil {
		// A broken body: let the SDK see what arrived and answer it.
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(peek), r.Body))
		next.ServeHTTP(w, r)
		return
	}
	orig := r.Body
	if len(peek) > stageEventsPeekCap {
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(peek), orig), orig}
		next.ServeHTTP(w, r)
		return
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{bytes.NewReader(peek), orig}
	var req stageEventsRPC
	trimmed := bytes.TrimSpace(peek)
	if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &req) != nil {
		next.ServeHTTP(w, r)
		return
	}
	switch {
	case strings.HasPrefix(req.Method, "events/"):
		e.answer(w, r, p, req, len(peek))
	case req.Method == "initialize" && stageEventsCheckPrincipal(p) == nil:
		cw := &stageEventsCapsWriter{inner: w}
		next.ServeHTTP(cw, r)
		cw.finish()
	default:
		next.ServeHTTP(w, r)
	}
}

func (e *stageMCPEvents) answer(w http.ResponseWriter, r *http.Request, p stageOAuthPrincipal, req stageEventsRPC, size int) {
	id := req.ID
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	write := func(status int, obj map[string]any) {
		data, _ := json.Marshal(obj)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_, _ = w.Write(data)
	}
	if size > stageEventsMaxBody {
		write(http.StatusRequestEntityTooLarge, map[string]any{"jsonrpc": "2.0", "id": id,
			"error": map[string]any{"code": stageEventsErrTooLarge, "message": "request body too large"}})
		return
	}
	var res any
	var rerr *stageEventsError
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("stage events: handler panicked", "method", req.Method, "panic", fmt.Sprint(rec))
				rerr = stageEventsErr(stageEventsErrInternal, "internal error", "")
			}
		}()
		res, rerr = e.dispatch(r.Context(), p, req.Method, req.Params)
	}()
	if rerr != nil {
		write(http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "error": rerr.payload()})
		return
	}
	write(http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
}

// stageEventsCapsWriter buffers the SDK's initialize response and adds
// capabilities.events before it leaves. Headers go straight to the inner
// writer, so the session binder still sees Mcp-Session-Id when the status is
// finally written.
type stageEventsCapsWriter struct {
	inner  http.ResponseWriter
	status int
	buf    bytes.Buffer
}

func (c *stageEventsCapsWriter) Header() http.Header { return c.inner.Header() }

func (c *stageEventsCapsWriter) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *stageEventsCapsWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.buf.Write(b)
}

// Flush is a no-op: the response is held until finish.
func (c *stageEventsCapsWriter) Flush() {}

func (c *stageEventsCapsWriter) finish() {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	body := c.buf.Bytes()
	if c.status == http.StatusOK {
		body = stageEventsAddCaps(body, c.inner.Header().Get("Content-Type"))
	}
	if c.inner.Header().Get("Content-Length") != "" {
		c.inner.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	c.inner.WriteHeader(c.status)
	_, _ = c.inner.Write(body)
	if f, ok := c.inner.(http.Flusher); ok {
		f.Flush()
	}
}

// stageEventsAddCaps sets result.capabilities.events = {} in an initialize
// response, whether it came as application/json or as one or more SSE data
// lines. Anything it cannot parse is returned unchanged.
func stageEventsAddCaps(body []byte, contentType string) []byte {
	amend := func(msg []byte) ([]byte, bool) {
		var obj map[string]any
		if json.Unmarshal(msg, &obj) != nil {
			return nil, false
		}
		res, ok := obj["result"].(map[string]any)
		if !ok {
			return nil, false
		}
		caps, ok := res["capabilities"].(map[string]any)
		if !ok {
			caps = map[string]any{}
			res["capabilities"] = caps
		}
		if _, has := caps["events"]; has {
			return nil, false
		}
		caps["events"] = map[string]any{}
		out, err := json.Marshal(obj)
		if err != nil {
			return nil, false
		}
		return out, true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/event-stream") {
		lines := strings.Split(string(body), "\n")
		changed := false
		for i, ln := range lines {
			rest, ok := strings.CutPrefix(ln, "data:")
			if !ok {
				continue
			}
			payload := strings.TrimPrefix(strings.TrimSuffix(rest, "\r"), " ")
			if out, ok := amend([]byte(payload)); ok {
				lines[i] = "data: " + string(out)
				changed = true
			}
		}
		if changed {
			return []byte(strings.Join(lines, "\n"))
		}
		return body
	}
	if out, ok := amend(body); ok {
		return out
	}
	return body
}

// ---------------------------------------------------------------- server wiring

// stageEventsReach is _default_reach on the kernel's records: Home; a room
// this client opened (its created_by mark); or a non-private room it holds a
// live minted binding for. A room the map does not name, or an archived one,
// is unreachable.
func stageEventsReach(rm *StageRoomMap, bindings *ConnectorBindingStore, origin, room string) bool {
	if origin == "" {
		return false
	}
	if _, ok := rm.Lookup(room); !ok {
		return false
	}
	if room == stageEventsHomeRoom {
		return true
	}
	acc, known := rm.Access(room)
	if !known || acc.Archived {
		return false
	}
	mark := origin
	caller := ConnectorBindingCaller{Seat: "client:" + origin, ClientID: origin}
	if origin == stageOAuthClaudeAIClient {
		// claude.ai rides the legacy claude-web attribution (stageSeatOf).
		mark = stageClaudeWeb
		caller = ConnectorBindingCaller{Seat: "oauth:" + stageClaudeWeb}
	}
	if acc.CreatedBy != "" && acc.CreatedBy == mark {
		return true
	}
	if acc.Private {
		return false
	}
	return bindings.LiveMintedRooms(caller)[room]
}

// stageMCPEventsFor returns the server's events service, building it on
// first use. Every native door and the front turner share it.
func (s *Server) stageMCPEventsFor() *stageMCPEvents {
	s.stageEventsMu.Lock()
	defer s.stageEventsMu.Unlock()
	if s.stageEvents != nil {
		return s.stageEvents
	}
	path := ""
	if s.cfg != nil && s.cfg.WorkspaceRoot != "" {
		path = filepath.Join(s.cfg.WorkspaceRoot, ".cog", "var", "stage", "mcp_events.json")
	}
	s.stageEvents = newStageMCPEvents(stageMCPEventsConfig{
		Path: path,
		Reach: func(origin, room string) bool {
			return stageEventsReach(s.StageRoomMap(), s.ConnectorBindings(), origin, room)
		},
		PythonRoomOf: func(kernelRoom string) (string, bool) {
			rm := s.StageRoomMap()
			for _, id := range rm.PythonRoomIDs() {
				if k, ok := rm.Lookup(id); ok && k == kernelRoom {
					return id, true
				}
			}
			return "", false
		},
	})
	return s.stageEvents
}
