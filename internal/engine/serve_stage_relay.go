// serve_stage_relay.go — the opt-in way from this node to another node's Stage
// connector.
//
// Rooms live on one node. A client on a second node (the desktop app on a
// laptop, say) reaches them through its own kernel instead of dialling the
// other node itself:
//
//	client -> 127.0.0.1:7875/mcp (this kernel) -> https://stage.example.com/mcp
//
// Opt-in. kernel.yaml:
//
//	stage_relay:
//	  addr: 127.0.0.1:7875                 # empty (default) = no listener
//	  upstream: https://stage.example.com  # an https origin; no path
//
// It carries one path, /mcp, and holds no credential. The caller signs in with
// the other node and sends its own bearer; the relay passes it on and never
// stores or logs it. The other node decides who the caller is and what it may
// do, exactly as if it had been called directly, so this file grants nothing.
//
// It is a listener of its own, not a path on the main port, because the main
// port's grant middleware reads a bearer as one of THIS kernel's grants and
// refuses an OAuth token by name (oauth_token_not_grant). It is not a
// stage_ui_listeners entry, because those forward the client's Host, answer
// the OAuth paths themselves and proxy every path.
//
// Refused before anything is sent on:
//   - a non-loopback bind address, or a request whose Host is not loopback
//     (DNS rebinding);
//   - a request that a web page made (Origin or a cross-site Sec-Fetch-Site);
//   - any path but /mcp (404) and any method but GET, POST and DELETE (405).
//
// Only the headers MCP needs go on; cookies and client-supplied forwarding
// headers do not. A redirect from the upstream is answered 502: a client that
// followed it would take its bearer to another host.
//
// GET /v1/stage-relay on the main port says whether the relay is on, and how
// the last call went, so that a client can tell "not configured" from "down".
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	stageRelayStatusPath = "/v1/stage-relay"
	stageRelayPath       = "/mcp"
	// stageRelayMaxBody leaves room for the connector's largest call: a 1 MiB
	// upload_file as base64 inside JSON.
	stageRelayMaxBody = 4 << 20
)

// StageRelayConfig is the resolved `stage_relay:` block. The zero value is off.
type StageRelayConfig struct {
	Addr     string `yaml:"addr"`
	Upstream string `yaml:"upstream"`
}

// target checks the block and returns the upstream origin.
func (c StageRelayConfig) target() (*url.URL, error) {
	host, _, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return nil, fmt.Errorf("stage_relay.addr %q: %w", c.Addr, err)
	}
	if !stageRelayLoopback(host) {
		return nil, fmt.Errorf("stage_relay.addr %q: host must be loopback", c.Addr)
	}
	u, err := url.Parse(c.Upstream)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("stage_relay.upstream: want an https origin such as https://stage.example.com, with no path or credentials")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

func stageRelayLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// stageRelayStatus is the body of GET /v1/stage-relay.
type stageRelayStatus struct {
	Enabled    bool   `json:"enabled"`
	Addr       string `json:"addr,omitempty"`
	Upstream   string `json:"upstream,omitempty"`
	Error      string `json:"error,omitempty"`
	Forwarded  uint64 `json:"forwarded"`
	Failed     uint64 `json:"failed"`
	LastStatus int    `json:"last_status,omitempty"`
	LastAt     string `json:"last_at,omitempty"`
}

// stageRelay is the running relay and what it has seen.
type stageRelay struct {
	mu     sync.Mutex
	srv    *http.Server
	status stageRelayStatus
}

func (r *stageRelay) snapshot() stageRelayStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

func (r *stageRelay) saw(code int, failed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.Forwarded++
	if failed {
		r.status.Failed++
	}
	r.status.LastStatus = code
	r.status.LastAt = time.Now().UTC().Format(time.RFC3339)
}

// stageRelayHeader reports whether a request header goes on to the upstream.
func stageRelayHeader(name string) bool {
	switch name {
	case "Authorization", "Accept", "Content-Type", "Last-Event-Id", "User-Agent":
		return true
	}
	return strings.HasPrefix(name, "Mcp-")
}

var errStageRelayRedirect = errors.New("the upstream answered with a redirect")

// newStageRelayHandler builds the relay's whole HTTP surface. transport is nil
// outside tests.
func newStageRelayHandler(target *url.URL, r *stageRelay, transport http.RoundTripper) http.Handler {
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL = &url.URL{Scheme: target.Scheme, Host: target.Host, Path: stageRelayPath, RawQuery: p.In.URL.RawQuery}
			p.Out.Host = target.Host
			for name := range p.Out.Header {
				if !stageRelayHeader(name) {
					p.Out.Header.Del(name)
				}
			}
		},
		ModifyResponse: func(res *http.Response) error {
			if res.StatusCode >= 300 && res.StatusCode < 400 {
				return errStageRelayRedirect
			}
			res.Header.Del("Set-Cookie")
			r.saw(res.StatusCode, false)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			if req.Context().Err() != nil {
				return // the caller hung up
			}
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "stage relay: the request is too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.saw(http.StatusBadGateway, true)
			slog.Warn("stage-relay: upstream failed", "upstream", target.Host, "err", err)
			http.Error(w, "stage relay: "+target.Host+" could not be reached", http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		host := req.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !stageRelayLoopback(strings.Trim(host, "[]")) {
			http.Error(w, "stage relay: loopback only", http.StatusForbidden)
			return
		}
		if site := req.Header.Get("Sec-Fetch-Site"); req.Header.Get("Origin") != "" || (site != "" && site != "none") {
			http.Error(w, "stage relay: not for web pages", http.StatusForbidden)
			return
		}
		if req.URL.Path != stageRelayPath {
			http.NotFound(w, req)
			return
		}
		switch req.Method {
		case http.MethodGet, http.MethodPost, http.MethodDelete:
		default:
			w.Header().Set("Allow", "GET, POST, DELETE")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		req.Body = http.MaxBytesReader(w, req.Body, stageRelayMaxBody)
		proxy.ServeHTTP(w, req)
	})
}

// startStageRelay starts the relay when kernel.yaml asks for it. A bad block is
// logged and shown in the status; it never stops the kernel.
func (s *Server) startStageRelay() {
	c := s.cfg.StageRelay
	if c == (StageRelayConfig{}) {
		return
	}
	r := &s.stageRelay
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.srv != nil {
		return
	}
	fail := func(err error) {
		slog.Error("stage-relay: disabled", "err", err)
		r.status = stageRelayStatus{Error: err.Error()}
	}
	target, err := c.target()
	if err != nil {
		fail(err)
		return
	}
	ln, err := net.Listen("tcp", c.Addr)
	if err != nil {
		fail(err)
		return
	}
	r.status = stageRelayStatus{Enabled: true, Addr: ln.Addr().String(), Upstream: target.String()}
	srv := &http.Server{Handler: newStageRelayHandler(target, r, nil), ReadHeaderTimeout: 10 * time.Second}
	r.srv = srv
	slog.Info("stage-relay: listening", "addr", ln.Addr().String(), "upstream", target.String())
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("stage-relay: stopped", "err", err)
			r.mu.Lock()
			r.status.Enabled, r.status.Error = false, err.Error()
			r.mu.Unlock()
		}
	}()
}

func (s *Server) stopStageRelay() {
	r := &s.stageRelay
	r.mu.Lock()
	srv := r.srv
	r.srv = nil
	r.status.Enabled = false
	r.mu.Unlock()
	if srv == nil {
		return
	}
	// A client can hold an event stream open for as long as it likes.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
}

func (s *Server) registerStageRelayRoutes(mux *http.ServeMux) {
	s.route(mux, "GET "+stageRelayStatusPath, func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, s.stageRelay.snapshot())
	})
}
