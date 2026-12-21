package engine

import (
	"fmt"
	"io"
	"net/http"
)

const stageAppPrivatePage = stageAppPagePrefix + `<main><h1>MYRGIC Stage</h1><h2>Apps</h2><p><a href="/irc">IRC</a></p></main></html>`

func (a *stageIRCBrowser) page(w http.ResponseWriter, r *http.Request, key ircBrowserKey, access ircBrowserAccess) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.URL.EscapedPath() == "/" {
		_, _ = io.WriteString(w, stageAppPrivatePage)
		return
	}
	nonce, err := randomURLToken(18)
	action := "revoke"
	if access.until.IsZero() {
		action = "approve"
	}
	proof := a.proof(key, action)
	if err != nil || proof == "" {
		http.Error(w, "IRC unavailable; try again", http.StatusServiceUnavailable)
		return
	}
	oauthPageHeaders(w, nonce)
	_, _ = io.WriteString(w, stageAppPagePrefix+`<main><p><a href="/">Stage</a></p><h1>IRC</h1><p id="status" role="status"></p>`)
	if action == "approve" {
		_, _ = io.WriteString(w, `<h2>Approve IRC for this paired screen?</h2><p>Read #myrgic as Chaz. This permission lasts up to one hour and ends if the browser pilot restarts. It does not change Stage access.</p><p><label><input type="checkbox" id="grant-post"> Also allow posting as Chaz</label></p><button id="consent">Approve IRC</button>`)
	} else {
		_, _ = io.WriteString(w, `<h2>#myrgic</h2><p>Signed in as Chaz. Access is temporary. <button id="consent">Disconnect this screen</button></p><ol id="history"></ol>`)
		if access.post {
			_, _ = io.WriteString(w, `<p><label for="text">Message</label> <input id="text" maxlength="320" autocomplete="off"> <button disabled id="send">Send</button></p>`)
		}
	}
	// proof, action, and nonce are all server-generated. IRC content is
	// never concatenated into HTML; the browser inserts display text only.
	fmt.Fprintf(w, `</main><script nonce="%s">const proof=%q,action=%q;`+ircBrowserClient+`</script></html>`, nonce, proof, action)
}

const ircBrowserClient = `
const get = id => document.getElementById(id);
const say = msg => {get('status').textContent=msg;};
const post = (path,body) => fetch(path,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body),cache:'no-store',credentials:'same-origin'});
get('consent').onclick = async () => {
  get('consent').disabled=true;
  try{
    const r=await post('/irc/'+action,{proof,post:!!get('grant-post')?.checked});
    if(r.status===204){location.replace('/irc');return;}
  }catch{}
  say('The change was not confirmed. Reload before trying again.');
};
const history=get('history'),button=get('send');
let busy=false,connected=false;
async function update(){
  if(!history)return;
  try{
    const r=await fetch('/irc/sync',{cache:'no-store',credentials:'same-origin'});
    if(r.status===404){location.replace('/irc');return;}
    if(!r.ok)throw new Error();
    const {messages}=await r.json();
    history.replaceChildren();
    for(const m of messages||[]){
      const row=document.createElement('li');
      row.textContent=(m.account||m.nick||'')+': '+m.text;
      history.append(row);
    }
    if(!connected&&!busy)say('');
    connected=true;
  }catch{
    connected=false;
    if(!busy)say('IRC history unavailable.');
  }
  if(button)button.disabled=busy||!connected;
  setTimeout(update,3500);
}
if(button)button.onclick=async()=>{
  if(busy||!connected)return;
  const text=get('text').value;
  if(!text.trim())return;
  busy=true;button.disabled=true;
  try{
    const p=await fetch('/irc/send-proof',{cache:'no-store',credentials:'same-origin'});
    if(!p.ok){say('Posting is not available. Reload to check access.');return;}
    const {proof}=await p.json();
    const r=await post('/irc/send',{proof,request_id:crypto.randomUUID(),text});
    if(r.status===400){say('Message not accepted. Use plain text up to 320 UTF-8 bytes.');return;}
    if(r.status===403||r.status===404){say('Posting is not available. Reload to check access.');return;}
    if(!r.ok)throw new Error();
    const receipt=await r.json();
    if(receipt.state==='observed'&&receipt.irc_message_id){get('text').value='';say('Observed by IRC.');}
    else{say('Send not verified. Check history before sending again.');}
  }catch{say('Send not verified. Check history before sending again.');}
  finally{busy=false;button.disabled=!connected;}
};
update();
`
