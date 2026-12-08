package broker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	uservault "github.com/myrgic/cogos/internal/plugins/bitwarden"
)

// ServeSocket answers protocol requests on a Unix socket until ctx ends.
func (b *Broker) ServeSocket(ctx context.Context, path, mode string) error {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return errors.New("socket path exists and is not a socket; refusing to remove it")
		}
		_ = os.Remove(path)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	m, err := strconv.ParseUint(mode, 8, 32)
	if err != nil {
		ln.Close()
		return errors.New("socket_mode must be octal, e.g. 0600")
	}
	if err := os.Chmod(path, os.FileMode(m)); err != nil {
		ln.Close()
		return err
	}
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go b.serveConn(ctx, c)
	}
}

const maxRequest = 64 << 10

// requestBudget bounds one request end to end; the kernel client waits a
// little longer so it never gives up on a request that then completes.
const requestBudget = 3 * time.Minute

func (b *Broker) serveConn(ctx context.Context, c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(requestBudget))
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	var req uservault.Request
	line, err := bufio.NewReader(io.LimitReader(c, maxRequest)).ReadBytes('\n')
	var resp uservault.Response
	if err != nil && len(line) == 0 {
		resp = uservault.Response{Error: "empty request"}
	} else if err := json.Unmarshal(line, &req); err != nil {
		resp = uservault.Response{Error: "request is not JSON"}
	} else {
		resp = b.Handle(ctx, req)
	}
	out, _ := json.Marshal(resp)
	_, _ = c.Write(append(out, '\n'))
}

// UnlockHandler serves the one-time unlock and approval pages. Mount it on
// the LAN listener only (never behind a TLS-terminating tunnel: the master
// password crosses it).
func (b *Broker) UnlockHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/unlock/", b.handleUnlock)
	mux.HandleFunc("/approve/", b.handleApprove)
	return securityHeaders(mux)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
		h.ServeHTTP(w, r)
	})
}

var page = template.Must(template.New("p").Parse(`<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Title}}</title>
<style>body{font:16px system-ui,sans-serif;max-width:28rem;margin:3rem auto;padding:0 1rem;color:#222}
input,button{font:inherit;padding:.5rem .75rem;margin:.25rem 0}input{width:100%;box-sizing:border-box}
.muted{color:#666;font-size:.9rem}dt{font-weight:600}dd{margin:0 0 .5rem}</style></head><body>
<h1>{{.Title}}</h1>{{if .Msg}}<p>{{.Msg}}</p>{{end}}
{{if eq .Form "unlock"}}<form method="post" autocomplete="off">
<label>Master password for {{.Vault}}<input type="password" name="password" autofocus required></label>
<button type="submit">Unlock</button></form>
<p class="muted">The password goes to this vault's broker only. Cog sees "unlocked" or "failed".</p>{{end}}
{{if eq .Form "approve"}}<dl><dt>What</dt><dd>{{.A.Op}}{{if .A.Field}}: {{.A.Field}} of{{end}} "{{.A.Item}}"</dd>
<dt>Item</dt><dd>{{.A.ItemIDHash}}</dd>{{if .A.Detail}}<dt>Details</dt><dd>{{.A.Detail}}</dd>{{end}}
{{if .A.Sink}}<dt>Into sink</dt><dd>{{.A.Sink}}</dd>{{end}}<dt>Vault</dt><dd>{{.Vault}}</dd>
{{if .A.Caller}}<dt>Caller's note (not verified)</dt><dd>{{.A.Caller}}</dd>{{end}}</dl>
<form method="post" autocomplete="off"><label>Master password, to approve<input type="password" name="password"></label>
<button name="decision" value="approve">Approve once</button>
<button name="decision" value="deny">Deny</button></form>
<p class="muted">Approving needs your master password so that nothing else that can reach this page can approve for you.</p>{{end}}
</body></html>`))

type pageData struct {
	Title, Msg, Form, Vault string
	A                       uservault.Approval
}

func render(w http.ResponseWriter, code int, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_ = page.Execute(w, d)
}

func (b *Broker) handleUnlock(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.URL.Path, "/unlock/")
	d := pageData{Title: "Unlock vault", Vault: b.cfg.Vault}
	switch r.Method {
	case http.MethodGet:
		if !b.ValidUnlockToken(tok) {
			d.Msg = "This unlock link has expired or was already used. Ask Cog for a new one."
			render(w, http.StatusGone, d)
			return
		}
		d.Form = "unlock"
		render(w, http.StatusOK, d)
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := r.ParseForm(); err != nil {
			render(w, http.StatusBadRequest, pageData{Title: "Unlock vault", Msg: "Bad request."})
			return
		}
		pw := r.PostForm.Get("password")
		if err := b.UnlockWithToken(r.Context(), tok, pw); err != nil {
			d.Msg = "Not unlocked: " + err.Error() + ". Ask Cog for a new link to try again."
			render(w, http.StatusForbidden, d)
			return
		}
		d.Title, d.Msg = "Unlocked", b.cfg.Vault+" is unlocked. It locks itself after "+b.cfg.idle.String()+" idle. You can close this page."
		render(w, http.StatusOK, d)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (b *Broker) handleApprove(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.URL.Path, "/approve/")
	d := pageData{Title: "Approve vault use", Vault: b.cfg.Vault}
	a, ok := b.PendingApproval(tok)
	if !ok {
		d.Msg = "This request has expired or was already answered."
		render(w, http.StatusGone, d)
		return
	}
	switch r.Method {
	case http.MethodGet:
		d.Form, d.A = "approve", a
		render(w, http.StatusOK, d)
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		_ = r.ParseForm()
		approve := r.PostForm.Get("decision") == "approve"
		if err := b.Decide(r.Context(), tok, approve, r.PostForm.Get("password")); err != nil {
			d.Msg = err.Error()
			render(w, http.StatusGone, d)
			return
		}
		if approve {
			d.Title, d.Msg = "Approved", "Approved once. Cog can retry the request now."
		} else {
			d.Title, d.Msg = "Denied", "Denied. Nothing was delivered."
		}
		render(w, http.StatusOK, d)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
