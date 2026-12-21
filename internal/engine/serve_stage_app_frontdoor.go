package engine

import (
	"io"
	"net/http"
)

// Public, static by design. No inventory, actor data, environment-derived
// links, credentials, scripts or subresources; no application is announced
// until that browser is actually admitted. In particular a paired owner
// device is an identity, not an IRC entitlement.
const stageAppPagePrefix = `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MYRGIC Stage</title>` + oauthPageStyle
const stageAppPublicPage = stageAppPagePrefix + `<main><h1>MYRGIC Stage</h1><p>Stage is a private workspace. To join, open the link you were given.</p><p><a href="https://myrgic.com/">About MYRGIC</a></p></main></html>`
const stageAppIRCUnavailable = stageAppPagePrefix + `<main><h1>IRC is not available on this screen yet</h1><p>Your owner device is recognized. The IRC app cannot accept channel approvals here yet. Nothing was granted and no connection was opened.</p><p><a href="/">Back to Stage</a></p></main></html>`

func (s *Server) serveStageAppFrontDoor(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")
	oauthPageHeaders(w, "")
	p := r.URL.EscapedPath()
	if p != "/" && p != "/irc" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	page, status := stageAppPublicPage, http.StatusOK
	if p == "/irc" {
		// Do not accept header tokens or query parameters in place of
		// this browser's cookie. Use the native owner-device check, live
		// on every visit (including revocation and pairing ancestry).
		// A refusal's details must not become public app discovery.
		if c, err := r.Cookie(oauthDeviceCookie); err == nil {
			if _, ok := s.oauthConsentDeviceFor(&oauthRefusalProbe{}, c.Value); ok {
				page, status = stageAppIRCUnavailable, http.StatusServiceUnavailable
			}
		}
		if status == http.StatusOK {
			status = http.StatusNotFound
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, page)
	}
}
