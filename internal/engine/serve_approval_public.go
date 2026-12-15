// serve_approval_public.go — the owner's approval page on the public stage_ui
// listener (stage.myrgic.com), so a managed-session permission can be answered
// from the owner's own paired screen, not only from loopback.
//
//	GET  /approvals                 the held requests (HTML list; JSON with
//	                                Accept: application/json)
//	GET  /approvals/{id}            one hold: the request exactly as sent, its
//	                                options and its content hash, with one button
//	                                per option (HTML; JSON with Accept: application/json)
//	POST /approvals/{id}/answer     {"content_hash", "option_id", "csrf"}, JSON only
//
// Off (approval.native false) the handler is nil and the listener serves none
// of these paths (they answer as any unknown path: 404). On, they are served
// only by a listener with native_doors and upstream: none, or one that owns
// the path (serve_stage_ui.go), after the listener's guard.
//
// It mirrors the public consent page (serve_oauth_consent_public.go) and adds
// nothing new to trust:
//
//   - Credential: the paired screen's `stage_dev` cookie (HttpOnly,
//     SameSite=Strict), or the same value in X-Cogos-Grant. Never a grant or a
//     bearer: a request carrying Authorization or x-api-key is refused before
//     anything is resolved, and a value that resolves as an identity grant is
//     refused by name. The credential must be an approval-capable device
//     (approvalDeviceFor, approval_device_trust.go): the owner's device whose
//     pairing chain reaches approval.root_devices, carrying
//     stage:approval:answer or itself a root. The answer re-checks it.
//   - The answer: JSON only, with an Origin of this host or Sec-Fetch-Site
//     same-origin (oauthConsentCrossSite), and the page's CSRF token, bound to
//     the hold id, the hold's content hash and the device, five minutes. Then
//     approvalAnswerAs, the same code the loopback route runs, and
//     Broker.Answer with the paired-device page source: there is no second answer
//     implementation.
//   - Pages: html/template escaping, a nonce CSP with frame-ancestors 'none',
//     X-Frame-Options DENY, no-store. Refusals are typed and logged by path
//     and reason only, never a credential.
package engine

import (
	"bytes"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"

	"github.com/myrgic/cogos/internal/approval"
)

const (
	approvalPublicListPath = "/approvals"
	approvalPublicPrefix   = "/approvals/"
)

// isApprovalPublicPath reports whether p (as received) is one of the three
// public approval paths. The {id} segment must be a hold id.
func isApprovalPublicPath(p string) bool {
	if p == approvalPublicListPath {
		return true
	}
	rest, ok := strings.CutPrefix(p, approvalPublicPrefix)
	if !ok {
		return false
	}
	if id, ok := strings.CutSuffix(rest, approvalAnswerSuffix); ok {
		return approvalHoldIDRe.MatchString(id)
	}
	return approvalHoldIDRe.MatchString(rest)
}

// approvalPublicHandler is the listener's handler for those paths, or nil when
// approval.native is off.
func (s *Server) approvalPublicHandler() http.Handler {
	if !s.approvalNativeOn() {
		return nil
	}
	mux := http.NewServeMux()
	reg := func(pattern string, h http.HandlerFunc) {
		method, p := splitRoutePattern(pattern)
		mux.HandleFunc(pattern, withSpan(method+" "+p, h, s.spanEmitter))
	}
	reg("GET "+approvalPublicListPath, s.handleApprovalPublicList)
	reg("GET "+approvalPublicPrefix+"{id}", s.handleApprovalPublicCard)
	reg("POST "+approvalPublicPrefix+"{id}"+approvalAnswerSuffix, s.handleApprovalPublicAnswer)
	return mux
}

// approvalPublicCredential is the credential the public page accepts, or the
// refusal code when the request carries a kind it never accepts.
func approvalPublicCredential(r *http.Request) (token, refusal string) {
	if r.Header.Get("Authorization") != "" {
		return "", "bearer_not_accepted"
	}
	if r.Header.Get("x-api-key") != "" {
		return "", "api_key_not_accepted"
	}
	if t := strings.TrimSpace(r.Header.Get(GrantHeaderName)); t != "" {
		return t, ""
	}
	if c, err := r.Cookie(oauthDeviceCookie); err == nil {
		return strings.TrimSpace(c.Value), ""
	}
	return "", ""
}

// approvalPublicDevice authenticates the caller for the public page, writing
// the refusal (JSON) itself.
func (s *Server) approvalPublicDevice(w http.ResponseWriter, r *http.Request) (*ShareLink, approval.Principal, bool) {
	tok, refusal := approvalPublicCredential(r)
	if refusal != "" {
		slog.Warn("approval: public page refused a credential kind", "path", r.URL.Path, "reason", refusal)
		w.Header().Set("Cache-Control", "no-store")
		writeJSONError(w, http.StatusUnauthorized, refusal,
			"this page takes only the paired screen's own device credential, never a grant, bearer token or API key")
		return nil, approval.Principal{}, false
	}
	if tok != "" && s.identityGrants != nil {
		if _, isGrant := s.identityGrants.VerifyAny(tok); isGrant {
			slog.Warn("approval: public page refused a grant", "path", r.URL.Path)
			w.Header().Set("Cache-Control", "no-store")
			writeJSONError(w, http.StatusUnauthorized, "grant_not_accepted",
				"this page takes only the paired screen's own device credential, never a grant")
			return nil, approval.Principal{}, false
		}
	}
	return s.approvalDeviceFor(w, tok)
}

// approvalPublicWantsJSON reports whether a GET asked for the JSON form.
func approvalPublicWantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

// approvalPublicDeviceForPage authenticates a GET. For the HTML form a
// refusal is a page with the same status, not a JSON body.
func (s *Server) approvalPublicDeviceForPage(w http.ResponseWriter, r *http.Request) (*ShareLink, approval.Principal, bool) {
	if approvalPublicWantsJSON(r) {
		return s.approvalPublicDevice(w, r)
	}
	probe := &oauthRefusalProbe{}
	l, p, ok := s.approvalPublicDevice(probe, r)
	if !ok {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		oauthPageHeaders(w, "")
		w.WriteHeader(probe.status())
		fmt.Fprint(w, approvalPublicRefusedPage)
		return nil, approval.Principal{}, false
	}
	return l, p, true
}

func (s *Server) handleApprovalPublicList(w http.ResponseWriter, r *http.Request) {
	_, p, ok := s.approvalPublicDeviceForPage(w, r)
	if !ok {
		return
	}
	st := s.approvalState()
	if !s.approvalOwnerView(w, st.broker, p) {
		return
	}
	cards := []approvalCard{}
	for _, h := range st.broker.Pending() {
		cards = append(cards, approvalCardOf(h))
	}
	if approvalPublicWantsJSON(r) {
		writeJSONResp(w, http.StatusOK, map[string]any{"holds": cards})
		return
	}
	var buf bytes.Buffer
	if err := approvalPublicListTmpl.Execute(&buf, struct {
		Holds []approvalCard
		Style template.HTML
	}{cards, template.HTML(oauthPageStyle)}); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "the page could not be rendered")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	oauthPageHeaders(w, "") // no script on the list
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleApprovalPublicCard(w http.ResponseWriter, r *http.Request) {
	l, p, ok := s.approvalPublicDeviceForPage(w, r)
	if !ok {
		return
	}
	st := s.approvalState()
	if !s.approvalOwnerView(w, st.broker, p) {
		return
	}
	id := approval.HoldID(r.PathValue("id"))
	h, found := st.broker.Get(id)
	if !found || h.Imported {
		writeJSONError(w, http.StatusNotFound, string(approval.CodeUnknownHold), "no such request")
		return
	}
	c := approvalCardOf(h)
	if h.State == approval.StateHeld {
		c.CSRF = st.csrf(h.ID, h.ContentHash, l.LinkID, st.now().Add(approvalCSRFTTL))
	}
	if approvalPublicWantsJSON(r) {
		writeJSONResp(w, http.StatusOK, c)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeApprovalPage(w, c, approvalPublicPrefix)
}

func (s *Server) handleApprovalPublicAnswer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if reason := oauthConsentCrossSite(r); reason != "" {
		// Refused before the credential is read: nothing is recorded.
		slog.Warn("approval: public answer refused as cross-site", "path", r.URL.Path, "reason", reason)
		writeJSONError(w, http.StatusForbidden, "cross_site_refused", reason)
		return
	}
	l, p, ok := s.approvalPublicDevice(w, r)
	if !ok {
		return
	}
	s.approvalAnswerAs(w, r, l, p)
}

const approvalPublicRefusedPage = `<!doctype html><meta charset="utf-8"><title>Not your approval screen</title>` + oauthPageStyle +
	`<h1>Not your approval screen</h1><p>Approvals can only be answered from a screen paired as yours for approvals.</p>` +
	`<p class="dim">Nothing was approved.</p>`

var approvalPublicListTmpl = template.Must(template.New("approvals").Parse(`<!doctype html><meta charset="utf-8">` +
	`<meta name="viewport" content="width=device-width,initial-scale=1"><title>Approvals</title>{{.Style}}` +
	`<h1>Waiting on you</h1>` +
	`{{if .Holds}}{{range .Holds}}<p><a href="/approvals/{{.HoldID}}">{{.Title}}</a><br>` +
	`<span class="dim">{{.HoldID}}, session {{.SessionID}}, expires {{.ExpiresAt}}</span></p>{{end}}` +
	`{{else}}<p class="dim">Nothing is waiting.</p>{{end}}`))
