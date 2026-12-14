// serve_oauth_consent_public.go — the paired screen's consent page, served by
// the kernel on a stage_ui listener (oauth.native_consent; amendment
// two-tracks §5.10 B9 "Chaz answers the consent card on the kernel's
// surface").
//
// With the Python Stage stopped, nothing shows Chaz the "Waiting on you" card
// that oauth_consent.py raised from the stage_notify_url notice. The kernel
// already holds the pending request (native consent delivers it in process)
// and already has an answer route, but that route is on the loopback API mux
// (serve_oauth_consent_native.go), which a phone cannot reach. This file is the
// same answer surface on the public listener, for the screen that is already
// paired:
//
//	GET  /oauth/consent               the page (HTML), or with
//	                                  Accept: application/json the card list
//	POST /oauth/consent/{id}/answer   {"user_code", "decision"}, JSON only
//
// Authority: exactly the native surface's, re-used, not re-implemented. The
// credential is the paired screen's own device credential: the Stage's
// HttpOnly, SameSite=Strict `stage_dev` cookie (devices.py COOKIE, whose
// sha256 is the device link's hash in the share-link store), or the same
// value in the headers every kernel credential travels in. It must resolve,
// live, to a "device" link of the grant's actor with the owner role
// (oauthConsentDeviceFor); the answer runs oauthConsentAnswerAs, so the
// per-device limit, the re-check under the lock, the F3 code rule (approve
// without this request's code is a deny) and the approver hash taken from the
// presented credential are the same code path.
//
// Cross-site requests. The cookie is SameSite=Strict, so a cross-site page
// never sends it. The answer route also requires Content-Type
// application/json (a cross-origin fetch with that type needs a CORS
// preflight, which this listener never grants), requires Origin or
// Sec-Fetch-Site, refuses an Origin that is not this host, and refuses
// Sec-Fetch-Site other than same-origin or none. A refusal is logged and
// records nothing.
//
// Off (oauth.native_consent false, or oauth disabled) both paths answer 404,
// exactly what they answered before this file. They are served only where the
// listener serves the OAuth paths natively (serve_stage_ui_oauth_door.go):
// upstream: none, or an owned prefix covering /oauth/consent.
package engine

import (
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

const (
	oauthConsentPublicPath   = "/oauth/consent"
	oauthConsentPublicPrefix = "/oauth/consent/"
	// oauthDeviceCookie is the Stage's paired-screen cookie (devices.py COOKIE).
	oauthDeviceCookie = "stage_dev"
)

// isOAuthConsentPublicPath reports whether p (as received) is one of the two
// public consent paths. The {id} segment must match the request id pattern.
func isOAuthConsentPublicPath(p string) bool {
	if p == oauthConsentPublicPath {
		return true
	}
	rest, ok := strings.CutPrefix(p, oauthConsentPublicPrefix)
	if !ok {
		return false
	}
	id, ok := strings.CutSuffix(rest, oauthConsentAnswerSuffix)
	return ok && id != "" && oauthRequestIDRe.MatchString(id)
}

// oauthConsentPublicCredential is the device credential a paired screen
// presents: a header credential first (the same places as everywhere), else
// the Stage's device cookie.
func oauthConsentPublicCredential(r *http.Request) string {
	if t := grantTokenFromRequest(r); t != "" {
		return t
	}
	if c, err := r.Cookie(oauthDeviceCookie); err == nil {
		return strings.TrimSpace(c.Value)
	}
	return ""
}

// handleOAuthConsentPublicPage serves GET /oauth/consent.
func (s *Server) handleOAuthConsentPublicPage(w http.ResponseWriter, r *http.Request) {
	if !s.nativeConsentOn() {
		http.NotFound(w, r)
		return
	}
	wantJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	if !wantJSON {
		// An HTML refusal is a page, not a JSON body: a phone opening the link
		// without its cookie should read why.
		probe := &oauthRefusalProbe{}
		dev, ok := s.oauthConsentDeviceFor(probe, oauthConsentPublicCredential(r))
		if !ok || dev == nil {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			oauthPageHeaders(w, "")
			w.WriteHeader(probe.status())
			fmt.Fprint(w, oauthConsentRefusedPage)
			return
		}
		nonce, _ := randomURLToken(12)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		oauthPageHeaders(w, nonce)
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, oauthConsentListPage, nonce)
		return
	}
	if _, ok := s.oauthConsentDeviceFor(w, oauthConsentPublicCredential(r)); !ok {
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"requests": s.oauthConsentCards()})
}

// handleOAuthConsentPublicAnswer serves POST /oauth/consent/{id}/answer.
func (s *Server) handleOAuthConsentPublicAnswer(w http.ResponseWriter, r *http.Request) {
	if !s.nativeConsentOn() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if reason := oauthConsentCrossSite(r); reason != "" {
		// Refused before the credential is read or any request is touched:
		// nothing is recorded. Path and reason only, never a header value.
		slog.Warn("oauth: consent answer refused as cross-site", "path", r.URL.Path, "reason", reason)
		writeJSONError(w, http.StatusForbidden, "cross_site_refused", reason)
		return
	}
	dev, ok := s.oauthConsentDeviceFor(w, oauthConsentPublicCredential(r))
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !oauthRequestIDRe.MatchString(id) || id == "" {
		writeJSONError(w, http.StatusNotFound, "not_found", "unknown request")
		return
	}
	s.oauthConsentAnswerAs(w, r, dev, id)
}

// oauthConsentCrossSite returns why r looks like a cross-site write ("" when
// it does not): a body type a form can send, an Origin of another host, or a
// fetch the browser marks cross-site, or a request that carries neither
// Origin nor Sec-Fetch-Site (every browser sends at least one on a fetch POST,
// so a request without both cannot show it came from this page).
func oauthConsentCrossSite(r *http.Request) string {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt != "application/json" {
		return "the answer must be sent as application/json"
	}
	if r.Header.Get("Origin") == "" && r.Header.Get("Sec-Fetch-Site") == "" {
		return "the answer must carry Origin or Sec-Fetch-Site from this page's own origin"
	}
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
			return "the answer must come from this page's own origin"
		}
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return "the answer must come from this page's own origin"
	}
	return ""
}

// oauthRefusalProbe is a ResponseWriter that keeps only the status of the
// device check's JSON refusal, so the HTML page can answer with the same status
// and a page body.
type oauthRefusalProbe struct {
	code int
	h    http.Header
}

func (p *oauthRefusalProbe) Header() http.Header {
	if p.h == nil {
		p.h = http.Header{}
	}
	return p.h
}
func (p *oauthRefusalProbe) Write(b []byte) (int, error) { return len(b), nil }
func (p *oauthRefusalProbe) WriteHeader(code int)        { p.code = code }

func (p *oauthRefusalProbe) status() int {
	if p.code == 0 {
		return http.StatusUnauthorized
	}
	return p.code
}

const oauthConsentRefusedPage = `<!doctype html><meta charset="utf-8"><title>Not a paired screen</title>` + oauthPageStyle +
	`<h1>Not a paired screen</h1><p>Sign-in requests can only be answered from a screen paired as yours.</p>` +
	`<p class="dim">Nothing was approved.</p>`

// oauthConsentListPage lists the pending requests. Every value shown comes
// from the JSON list and is set with textContent, never as markup. The approve
// button names the request's code (oauth_consent.py labels: "It shows CODE"),
// and sends that code; the deny button sends no code.
const oauthConsentListPage = `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
	`<title>Sign-in requests</title>` + oauthPageStyle +
	`<h1>Sign-in requests</h1><div id="list" class="dim">Loading&hellip;</div>` +
	`<script nonce="%s">
const list=document.getElementById("list");
function el(t,c,x){const e=document.createElement(t);if(c)e.className=c;if(x!==undefined)e.textContent=x;return e;}
async function answer(id,code,decision,line){
  line.textContent="Sending…";
  let r;
  try{ r=await fetch("/oauth/consent/"+encodeURIComponent(id)+"/answer",{method:"POST",headers:{"Content-Type":"application/json"},credentials:"same-origin",cache:"no-store",body:JSON.stringify({user_code:code,decision:decision})}); }
  catch(e){ line.textContent="Could not reach the kernel. Try again."; return; }
  let j={}; try{ j=await r.json(); }catch(e){}
  if(r.status===200){ line.textContent=j.status==="approved"?"Approved. The client can finish connecting.":"Not approved."; }
  else { line.textContent=(j.error&&j.error.message)||j.message||("Refused ("+r.status+")."); }
  setTimeout(load,1500);
}
async function load(){
  let r;
  try{ r=await fetch("/oauth/consent",{headers:{"Accept":"application/json"},credentials:"same-origin",cache:"no-store"}); }
  catch(e){ list.textContent="Could not reach the kernel."; return; }
  if(r.status!==200){ list.textContent="This screen may not answer sign-in requests."; return; }
  const j=await r.json();
  list.textContent="";
  if(!j.requests||!j.requests.length){ list.appendChild(el("p","dim","Nothing is waiting.")); return; }
  for(const c of j.requests){
    const box=el("div");
    box.appendChild(el("p",null,"Sign-in code"));
    box.appendChild(el("p","code",c.user_code));
    box.appendChild(el("p",null,"Match it to the code your client shows."));
    box.appendChild(el("p","dim","Client host: "+c.client_host+". Calls itself: "+c.client_name_claim+" ("+c.client_name_note+")."));
    const line=el("p","dim","");
    const ok=el("button",null,"✓ It shows "+c.user_code);
    ok.onclick=()=>answer(c.request_id,c.user_code,"approve",line);
    const no=el("button",null,"✗ No match: deny");
    no.onclick=()=>answer(c.request_id,"","deny",line);
    box.appendChild(ok); box.appendChild(document.createTextNode(" ")); box.appendChild(no); box.appendChild(line);
    list.appendChild(box);
  }
}
load();
</script>`
