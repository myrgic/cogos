package engine

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/myrgic/cogos/internal/providers/ircrelay"
)

const (
	ircBrowserTTL      = time.Hour
	ircProofTTL        = 5 * time.Minute
	ircBrowserCapacity = 32
)

type ircBrowserKey struct{ deviceID, grantID string }
type ircBrowserAccess struct {
	until time.Time
	post  bool
}
type ircBrowserProofKey struct {
	ircBrowserKey
	action string
}
type ircBrowserProof struct {
	value string
	until time.Time
}
type stageIRCBrowser struct {
	server     *Server
	host       string
	now        func() time.Time
	mu         sync.Mutex
	admissions map[ircBrowserKey]ircBrowserAccess
	proofs     map[ircBrowserProofKey]ircBrowserProof
}

func isStageAppPath(path string, irc bool) bool {
	switch path {
	case "/", "/irc":
		return true
	case "/irc/approve", "/irc/revoke", "/irc/sync", "/irc/send-proof", "/irc/send":
		return irc
	}
	return false
}

func (s *Server) stageAppHandler(c StageUIConfig) http.Handler {
	fallback := http.HandlerFunc(s.serveStageAppFrontDoor)
	if !c.IRCBrowser || !c.AppLanding || !c.NativeDoors || !isStageUIUpstreamNone(c.Upstream) {
		return fallback
	}
	host := normalizeStagePublicHost(c.PublicHost)
	u, err := url.Parse("https://" + host)
	if err != nil || u.Host != host || u.User != nil || u.Path != "" ||
		u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" ||
		u.Port() != "" || stageGuardLoopbackHosts[stageGuardHostOnly(host)] || u.Hostname() == "::1" {
		return fallback
	}
	return &stageIRCBrowser{server: s, host: strings.ToLower(u.Hostname()), now: time.Now,
		admissions: map[ircBrowserKey]ircBrowserAccess{}, proofs: map[ircBrowserProofKey]ircBrowserProof{}}
}

// binding resolves both independently issued authorities. This does not
// reinterpret the browser as the MCP OAuth principal or issue any bearer.
func (a *stageIRCBrowser) binding(r *http.Request) (ircBrowserKey, *stageIRC, stageIRCSeat, bool) {
	denied := func() (ircBrowserKey, *stageIRC, stageIRCSeat, bool) {
		return ircBrowserKey{}, nil, stageIRCSeat{}, false
	}
	s := a.server
	c, err := r.Cookie(oauthDeviceCookie)
	if err != nil || s.mcpServer == nil || s.oauth == nil {
		return denied()
	}
	dev, ok := s.oauthConsentDeviceFor(&oauthRefusalProbe{}, c.Value)
	if !ok {
		return denied()
	}
	p := s.mcpServer.stageIRC
	// #842's explicitly configured owner-only mode is the only loader path
	// that can publish this single-seat shape. Never borrow the two-seat pilot.
	if p == nil || p.journal == nil || len(p.seats) != 1 {
		return denied()
	}
	seat, ok := p.seats[stageOAuthStageWebClient]
	if !ok || seat.client == nil || seat.name != "Chaz" {
		return denied()
	}
	g, ok := s.oauth.Grant(seat.grantID)
	// The client id says which seat this is. The sign-in door records every
	// seat's grant with the one delegate oauthDelegate, never the seat's name.
	if !ok || g.ClientID != stageOAuthStageWebClient || g.Actor != oauthActor || g.Delegate != oauthDelegate ||
		g.Consent.ApprovedVia != OAuthApprovedViaPairedDevice ||
		!g.HasScope(OAuthScopeMCPConnector) {
		return denied()
	}
	resource := s.oauthSettings().Resource
	if resource == "" || strings.TrimRight(g.Resource, "/") != strings.TrimRight(resource, "/") {
		return denied()
	}
	approver, ok := s.shareLinks.ResolveHash(g.Consent.ApproverDevice)
	if !ok || !oauthConsentDeviceLive(approver) || !s.ownerDeviceTrusted(approver) {
		return denied()
	}
	return ircBrowserKey{dev.LinkID, g.GrantID}, p, seat, true
}

func (a *stageIRCBrowser) accessLocked(key ircBrowserKey) ircBrowserAccess {
	x := a.admissions[key]
	if !a.now().Before(x.until) {
		delete(a.admissions, key)
		delete(a.proofs, ircBrowserProofKey{key, "send"})
		delete(a.proofs, ircBrowserProofKey{key, "revoke"})
		return ircBrowserAccess{}
	}
	return x
}

func (a *stageIRCBrowser) access(key ircBrowserKey) ircBrowserAccess {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.accessLocked(key)
}

func (a *stageIRCBrowser) proof(key ircBrowserKey, action string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for k, v := range a.proofs {
		if !now.Before(v.until) {
			delete(a.proofs, k)
		}
	}
	k := ircBrowserProofKey{key, action}
	if _, found := a.proofs[k]; !found && len(a.proofs) >= ircBrowserCapacity*3 {
		return ""
	}
	token, err := randomURLToken(24)
	if err != nil {
		return ""
	}
	a.proofs[k] = ircBrowserProof{token, now.Add(ircProofTTL)}
	return token
}

// For consent, revoke and send, possession of a same-origin page proof and
// the device must coincide. Each proof is consumed once, on this listener.
func (a *stageIRCBrowser) apply(r *http.Request, key ircBrowserKey, action, token string, post bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	current, _, _, ok := a.binding(r)
	if !ok || current != key {
		return false
	}
	k := ircBrowserProofKey{key, action}
	p, found := a.proofs[k]
	now := a.now()
	if !found || !now.Before(p.until) || subtle.ConstantTimeCompare([]byte(p.value), []byte(token)) != 1 {
		return false
	}
	delete(a.proofs, k)
	switch action {
	case "approve":
		if !a.accessLocked(key).until.IsZero() {
			return false
		}
		for k, v := range a.admissions {
			if !now.Before(v.until) {
				delete(a.admissions, k)
			}
		}
		if len(a.admissions) >= ircBrowserCapacity {
			return false
		}
		a.admissions[key] = ircBrowserAccess{now.Add(ircBrowserTTL), post}
	case "revoke":
		delete(a.admissions, key)
		delete(a.proofs, ircBrowserProofKey{key, "send"})
		delete(a.proofs, ircBrowserProofKey{key, "approve"})
	case "send":
		return a.accessLocked(key).post
	default:
		return false
	}
	return true
}

func (a *stageIRCBrowser) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")
	oauthPageHeaders(w, "")
	path := r.URL.EscapedPath()
	if !isStageAppPath(path, true) || !strings.EqualFold(r.Host, a.host) {
		http.NotFound(w, r)
		return
	}
	key, p, seat, ok := a.binding(r)
	access := ircBrowserAccess{}
	if ok {
		access = a.access(key)
	}
	switch path {
	case "/", "/irc":
		if !ok || (path == "/" && access.until.IsZero()) {
			a.server.serveStageAppFrontDoor(w, r)
			return
		}
		a.page(w, r, key, access)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch path {
	case "/irc/sync", "/irc/send-proof":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if access.until.IsZero() {
			http.NotFound(w, r)
			return
		}
		if path == "/irc/send-proof" {
			if !access.post {
				http.NotFound(w, r)
				return
			}
			token := a.proof(key, "send")
			if token == "" {
				http.Error(w, "Try again", http.StatusServiceUnavailable)
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]string{"proof": token})
			return
		}
		_, out, err := p.syncSeat(r.Context(), seat, ircSyncInput{Channel: stageIRCChannel, Cursor: r.URL.Query().Get("cursor")})
		if err != nil {
			http.Error(w, "IRC history unavailable", http.StatusServiceUnavailable)
			return
		}
		writeJSONResp(w, http.StatusOK, out)
	case "/irc/approve", "/irc/revoke", "/irc/send":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		site := r.Header.Get("Sec-Fetch-Site")
		if r.Header.Get("Origin") != "https://"+a.host || (site != "" && site != "same-origin") || oauthConsentCrossSite(r) != "" {
			http.Error(w, "Not permitted", http.StatusForbidden)
			return
		}
		var body struct {
			Proof     string `json:"proof"`
			Post      bool   `json:"post"`
			Text      string `json:"text"`
			RequestID string `json:"request_id"`
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		d.DisallowUnknownFields()
		if err := d.Decode(&body); err != nil || d.Decode(new(any)) != io.EOF {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
		action := strings.TrimPrefix(path, "/irc/")
		if !a.apply(r, key, action, body.Proof, body.Post) {
			http.Error(w, "Not permitted", http.StatusForbidden)
			return
		}
		if action != "send" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, out, err := p.sendSeat(r.Context(), seat, ircSendInput{Channel: stageIRCChannel, Text: body.Text, RequestID: body.RequestID}, func() bool {
			k, current, _, ok := a.binding(r)
			return ok && k == key && current == p && a.access(k).post
		})
		if errors.Is(err, ircrelay.ErrInvalid) || errors.Is(err, ircrelay.ErrConflict) {
			http.Error(w, "Invalid or conflicting message", http.StatusBadRequest)
			return
		}
		if errors.Is(err, ircrelay.ErrDenied) {
			http.Error(w, "Not permitted", http.StatusForbidden)
			return
		}
		if err != nil {
			http.Error(w, "Send not verified; check history before sending again", http.StatusServiceUnavailable)
			return
		}
		writeJSONResp(w, http.StatusOK, out)
	}
}

func (a *stageIRCBrowser) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.serve(w, r) }
