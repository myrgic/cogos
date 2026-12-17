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
	l, p, ok := s.approvalPublicDeviceForPage(w, r)
	if !ok {
		return
	}
	st := s.approvalState()
	if !s.approvalOwnerView(w, st.broker, p) {
		return
	}
	body := s.approvalPendingBody(st, l)
	w.Header().Set("Cache-Control", "no-store")
	if approvalPublicWantsJSON(r) {
		writeJSONResp(w, http.StatusOK, body)
		return
	}
	cards, _ := body["holds"].([]approvalCard)
	nonce, _ := randomURLToken(12)
	var buf bytes.Buffer
	if err := approvalPublicListTmpl.Execute(&buf, struct {
		Holds []approvalCard
		Style template.HTML
		Nonce string
		Now   int64
	}{cards, template.HTML(oauthPageStyle + approvalLiveStyle), nonce, body["now_unix"].(int64)}); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "the page could not be rendered")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	oauthPageHeaders(w, nonce) // the live script is the only one, nonce'd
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
	c := s.approvalCardFor(h)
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


// approvalLiveStyle is the live list's own layout, on top of oauthPageStyle.
const approvalLiveStyle = `<style>` +
	`.hold{border:1px solid #ddd;border-radius:.75rem;padding:.9rem 1rem;margin:1rem 0}` +
	`.hold h2{font-size:1.05rem;margin:0 0 .3rem}` +
	`.who{color:#555;font-size:.9rem;margin:0 0 .5rem}` +
	`.hold pre{white-space:pre-wrap;word-break:break-word;background:#f6f6f6;padding:.5rem .6rem;border-radius:.4rem;font-size:.85rem;max-height:12rem;overflow:auto;margin:.4rem 0}` +
	`.row{display:flex;gap:.6rem;margin-top:.7rem;flex-wrap:wrap}` +
	`.row button{font:600 1rem system-ui,sans-serif;padding:.7rem 1.3rem;border-radius:.6rem;border:0;cursor:pointer;min-width:7rem}` +
	`.ok{background:#1a7f37;color:#fff}.no{background:#cf222e;color:#fff}` +
	`.alt{background:#eee;color:#222;font-weight:500!important;min-width:0!important}` +
	`button:disabled{opacity:.5;cursor:default}` +
	`.left{font-variant-numeric:tabular-nums}.soon{color:#cf222e;font-weight:600}` +
	`.line{font-size:.9rem;margin:.4rem 0 0}.bar{display:flex;justify-content:space-between;align-items:center;gap:1rem}` +
	`#alerts{font-size:.85rem;padding:.35rem .7rem;border-radius:.5rem;border:1px solid #bbb;background:#fff;cursor:pointer}` +
	`</style>`

// approvalPublicListTmpl is the live approval list. The server renders the
// holds once (plain links, so the page is usable without its script); the
// nonce'd script then polls /approvals as JSON every few seconds, shows each
// held request with who asks, the exact command or files, a countdown and
// inline Approve and Deny buttons, and posts the owner's tap to
// /approvals/{id}/answer with that hold's own token. Every value the script
// shows goes in as text (textContent), never as markup.
var approvalPublicListTmpl = template.Must(template.New("approvals").Parse(`<!doctype html><meta charset="utf-8">` +
	`<meta name="viewport" content="width=device-width,initial-scale=1"><title>Approvals</title>{{.Style}}` +
	`<div class="bar"><h1 id="head">Waiting on you</h1><button id="alerts" hidden>Turn on alerts</button></div>` +
	`<p id="status" class="dim">Checking for new requests…</p>` +
	`<div id="list">{{if .Holds}}{{range .Holds}}<p><a href="/approvals/{{.HoldID}}">{{.Title}}</a><br>` +
	`<span class="dim">{{.HoldID}}, session {{.SessionID}}, expires {{.ExpiresAt}}</span></p>{{end}}` +
	`{{else}}<p class="dim">Nothing is waiting.</p>{{end}}</div>` +
	`<script nonce="{{.Nonce}}">
"use strict";
const list=document.getElementById("list"),status=document.getElementById("status"),head=document.getElementById("head"),alertsBtn=document.getElementById("alerts");
const cards=new Map(); let skew=0, first=true, stopped=false, failures=0, timer=0, busy=false;
function el(tag,cls,text){const e=document.createElement(tag); if(cls)e.className=cls; if(text!==undefined)e.textContent=text; return e;}
function pick(opts,kinds){for(const k of kinds){const o=opts.find(x=>x.kind===k); if(o)return o;} return null;}
function left(c){return Math.max(0,Math.round(c.expires_unix-(Date.now()/1000+skew)));}
function fmt(s){const m=Math.floor(s/60),r=s%60; return m+":"+String(r).padStart(2,"0");}
function whoLine(h){const a=h.asker||{}; const parts=[]; if(a.profile)parts.push(a.profile); if(a.room)parts.push("room "+a.room); if(a.class)parts.push(a.class);
  return (parts.length?parts.join(" · "):"session "+h.session_id)+(h.summary&&h.summary.kind?" · "+h.summary.kind:"");}
async function answer(entry,opt,label){
  for(const b of entry.el.querySelectorAll("button"))b.disabled=true;
  entry.line.textContent="Sending…"; let r,j={};
  try{ r=await fetch("/approvals/"+encodeURIComponent(entry.h.hold_id)+"/answer",{method:"POST",headers:{"Content-Type":"application/json"},credentials:"same-origin",cache:"no-store",
    body:JSON.stringify({content_hash:entry.h.content_hash,option_id:opt.option_id,csrf:entry.h.csrf})}); }
  catch(e){ entry.line.textContent="Could not reach the kernel. Try again."; for(const b of entry.el.querySelectorAll("button"))b.disabled=false; return; }
  try{ j=await r.json(); }catch(e){}
  if(r.status===200){ entry.done=true; entry.line.textContent=label+". The agent has its answer."; setTimeout(()=>{entry.el.remove(); cards.delete(entry.h.hold_id); render();},2500); return; }
  entry.line.textContent=(j.error&&j.error.message)||("Refused ("+r.status+").");
  if(r.status!==409&&r.status!==410) for(const b of entry.el.querySelectorAll("button"))b.disabled=false;
}
function build(h){
  const box=el("div","hold"), entry={h:h,el:box,done:false};
  box.append(el("h2","",h.title||"An agent asks for permission"), el("p","who",whoLine(h)));
  const s=h.summary||{};
  if(s.command){ box.append(el("pre","",s.command)); }
  if(s.paths&&s.paths.length){ box.append(el("pre","",s.paths.join("\n"))); }
  if(s.preview&&!s.command){ box.append(el("pre","",s.preview)); }
  const t=el("p","line"); entry.timer=el("span","left",""); t.append("Expires in ",entry.timer," · ");
  const more=el("a","dim","full request"); more.href="/approvals/"+encodeURIComponent(h.hold_id); t.append(more); box.append(t);
  const row=el("div","row"), ok=pick(h.options,["allow_once"]), no=pick(h.options,["reject_once","reject_always"]);
  if(ok){ const b=el("button","ok","Approve"); b.onclick=()=>answer(entry,ok,"Approved"); row.append(b); }
  if(no){ const b=el("button","no","Deny"); b.onclick=()=>answer(entry,no,"Denied"); row.append(b); }
  for(const o of h.options){ if(o===ok||o===no)continue; const b=el("button","alt",o.name||o.option_id); b.onclick=()=>answer(entry,o,o.name||o.option_id); row.append(b); }
  box.append(row); entry.line=el("p","line dim",""); box.append(entry.line);
  return entry;
}
function tick(){ for(const e of cards.values()){ if(e.done)continue; const s=left(e.h); e.timer.textContent=fmt(s); e.timer.className=s<60?"left soon":"left";
  if(s===0){ e.done=true; e.line.textContent="Timed out. The agent was told no."; for(const b of e.el.querySelectorAll("button"))b.disabled=true; } } }
function render(){ const n=[...cards.values()].filter(e=>!e.done).length; head.textContent=n?n+" waiting on you":"Waiting on you"; document.title=n?"("+n+") Approvals":"Approvals";
  if(!cards.size&&!list.querySelector(".empty")){ list.replaceChildren(el("p","dim empty","Nothing is waiting.")); } }
function alertNew(h){
  try{ if(navigator.vibrate)navigator.vibrate([200,100,200]); }catch(e){}
  try{ const a=new (window.AudioContext||window.webkitAudioContext)(), o=a.createOscillator(), g=a.createGain(); o.frequency.value=880; g.gain.value=0.08; o.connect(g); g.connect(a.destination); o.start(); o.stop(a.currentTime+0.25); }catch(e){}
  try{ if(window.Notification&&Notification.permission==="granted"){ const s=h.summary||{};
    const n=new Notification("Waiting on you: "+(h.title||"permission request"),{body:whoLine(h)+(s.command?"\n"+s.command.slice(0,140):""),tag:h.hold_id});
    n.onclick=()=>{window.focus(); n.close();}; } }catch(e){}
}
async function poll(){
  if(stopped||busy)return; busy=true; clearTimeout(timer);
  try{ await pollOnce(); } finally { busy=false; if(!stopped) schedule(); }
}
async function pollOnce(){
  let r,j;
  try{ r=await fetch("/approvals",{headers:{"Accept":"application/json"},credentials:"same-origin",cache:"no-store"}); j=await r.json(); }
  catch(e){ failures++; status.textContent="Can't reach the kernel right now. Still trying."; return; }
  if(r.status===401||r.status===403){ stopped=true; status.textContent="This screen isn't signed in for approvals any more. Pair it again to answer here."; return; }
  if(r.status!==200||!j||!Array.isArray(j.holds)){ failures++; status.textContent="The kernel refused the list ("+r.status+"). Still trying."; return; }
  failures=0; if(typeof j.now_unix==="number") skew=j.now_unix-Date.now()/1000;
  const seen=new Set();
  if(first){ list.replaceChildren(); }
  for(const h of j.holds){ seen.add(h.hold_id); const e=cards.get(h.hold_id);
    if(e){ e.h.csrf=h.csrf; e.h.expires_unix=h.expires_unix; continue; }
    const n=build(h); cards.set(h.hold_id,n); list.querySelector(".empty")?.remove(); list.append(n.el); if(!first) alertNew(h); }
  for(const [id,e] of cards){ if(!seen.has(id)&&!e.done){ e.done=true; e.line.textContent="No longer waiting: answered elsewhere, or the agent stopped asking.";
      for(const b of e.el.querySelectorAll("button"))b.disabled=true; setTimeout(()=>{e.el.remove(); cards.delete(id); render();},4000); } }
  first=false; render(); tick();
  status.textContent="Live. Checked "+new Date().toLocaleTimeString([], {hour:"numeric",minute:"2-digit",second:"2-digit"})+".";
}
function schedule(){ clearTimeout(timer); timer=setTimeout(poll, document.hidden?15000:(failures?Math.min(30000,3000*failures):3000)); }
document.addEventListener("visibilitychange",()=>{ if(!document.hidden&&!stopped) poll(); });
if(window.Notification&&Notification.permission==="default"){ alertsBtn.hidden=false;
  alertsBtn.onclick=async()=>{ try{ await Notification.requestPermission(); }catch(e){} alertsBtn.hidden=Notification.permission!=="default"; }; }
setInterval(tick,1000); poll();
</script>`))
