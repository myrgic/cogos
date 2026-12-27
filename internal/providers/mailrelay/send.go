package mailrelay

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// SendRequest is one outbound mail. Each To entry is a declared short name or
// a declared address.
type SendRequest struct {
	To      []string `json:"to"`
	Subject string   `json:"subject"`
	Body    string   `json:"body"`

	// caller is filled by SendHandler from the verified grant, never from
	// the request body.
	caller map[string]string
}

// SendResult names the record entry.
type SendResult struct {
	ID string   `json:"id"`
	To []string `json:"to"`
}

// Errors a caller can tell apart.
var (
	ErrDisabled    = errors.New("mail-relay is not configured")
	ErrNoPassword  = errors.New(PasswordEnv + " is not set")
	ErrRateLimited = errors.New("mail-relay outbound rate limit reached")
	// ErrNotRecorded means the kernel record could not be written, so
	// nothing was sent. It is a server fault and worth retrying.
	ErrNotRecorded = errors.New("record before send failed, not sent")
)

// maxRecipients bounds one message; the plane is for waking seats, not lists.
const maxRecipients = 5

// Send records the mail in the ledger, then sends it. If the record write
// fails, nothing is sent.
func (p *Provider) Send(ctx context.Context, req SendRequest) (res SendResult, err error) {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.Enabled {
		return SendResult{}, ErrDisabled
	}
	p.sec.load()
	p.fillFromVault(ctx, cfg)
	password := p.sec.get()
	if password == "" {
		return SendResult{}, ErrNoPassword
	}
	if len(req.To) == 0 || len(req.To) > maxRecipients {
		return SendResult{}, fmt.Errorf("need 1 to %d recipients, got %d", maxRecipients, len(req.To))
	}
	to := make([]string, 0, len(req.To))
	names := make([]string, 0, len(req.To))
	seen := map[string]bool{}
	for _, ref := range req.To {
		addr, name, err := cfg.resolveRecipient(ref)
		if err != nil {
			return SendResult{}, err
		}
		if !seen[strings.ToLower(addr)] {
			seen[strings.ToLower(addr)] = true
			to = append(to, addr)
			names = append(names, name)
		}
	}
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		return SendResult{}, fmt.Errorf("subject is empty")
	}
	if strings.ContainsAny(subject, "\r\n") {
		return SendResult{}, fmt.Errorf("subject has a line break")
	}
	if strings.TrimSpace(req.Body) == "" {
		return SendResult{}, fmt.Errorf("body is empty")
	}
	if len(req.Body) > cfg.maxBodyBytes() {
		return SendResult{}, fmt.Errorf("body is %d bytes, limit %d", len(req.Body), cfg.maxBodyBytes())
	}
	slot, ok := p.sends.allow(p.now(), cfg.sendsPerHour())
	if !ok {
		return SendResult{}, ErrRateLimited
	}
	// The slot counts only once the send reaches SMTP; a send stopped
	// before that (the record failed) hands it back.
	reachedSMTP := false
	defer func() {
		if !reachedSMTP {
			p.sends.release(slot)
		}
	}()
	id := "mail-" + uuid.NewString()
	record := map[string]interface{}{
		"id":       id,
		"from":     cfg.From,
		"to":       to,
		"to_names": names,
		"subject":  subject,
		"body":     req.Body,
	}
	// The HTTP route always has a resolved caller (it refuses otherwise),
	// so a record without one came from code inside the kernel.
	if req.caller != nil {
		record["caller"] = req.caller
	} else {
		record["caller"] = map[string]string{"kind": "in-process"}
	}
	if err := p.emit(EventMessageSending, record); err != nil {
		return SendResult{}, fmt.Errorf("%w: %w", ErrNotRecorded, err)
	}
	msg := buildMessage(cfg.From, cfg.FromName, to, subject, req.Body, id, p.now())
	reachedSMTP = true
	err = p.sender.send(ctx, outbound{
		host: cfg.host(), port: cfg.port(),
		user: cfg.From, password: password,
		from: cfg.From, to: to, data: msg,
	})
	if err != nil {
		err = scrubSecret(err, cfg.From, password)
		if rerr := p.emit(EventMessageFailed, map[string]interface{}{"id": id, "error": err.Error()}); rerr != nil {
			slog.Warn("mail-relay: record failed send", "id", id, "err", rerr)
		}
		return SendResult{ID: id, To: to}, err
	}
	if rerr := p.emit(EventMessageSent, map[string]interface{}{"id": id}); rerr != nil {
		slog.Warn("mail-relay: record sent message", "id", id, "err", rerr)
	}
	return SendResult{ID: id, To: to}, nil
}

// SendRoute is the HTTP route the kernel mounts for outbound mail. The
// kernel's write-route gate requires a grant with the relay:send scope.
const SendRoute = "POST /v1/relay/mail/send"

// SendHandler serves SendRoute.
func (p *Provider) SendHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req SendRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request: " + err.Error()})
			return
		}
		p.mu.Lock()
		resolve := p.caller
		p.mu.Unlock()
		if resolve == nil {
			// Without attribution a send over HTTP could not say who asked
			// for it, so the route refuses rather than send unattributed.
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "mail-relay: caller attribution is not installed"})
			return
		}
		req.caller = resolve(r)
		if req.caller == nil {
			// The route sits behind the grant gate, so a request with no
			// verified grant should never get here; if one does, it is not
			// sent, rather than recorded as if it came from inside.
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "mail-relay: no verified grant on the request"})
			return
		}
		res, err := p.Send(r.Context(), req)
		switch {
		case err == nil:
			writeJSON(w, http.StatusOK, res)
		case errors.Is(err, ErrNotRecorded):
			// The wrapped ledger error stays in the kernel log; the caller
			// gets only the fixed message.
			slog.Warn("mail-relay: send not recorded", "err", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": ErrNotRecorded.Error()})
		case errors.Is(err, ErrDisabled), errors.Is(err, ErrNoPassword):
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		case errors.Is(err, ErrRateLimited):
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
		case res.ID != "":
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error(), "id": res.ID})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// scrubSecret takes the password, and the AUTH PLAIN payload that carries
// it, out of an error's text before the error is recorded or returned. A
// server may echo what it was sent.
func scrubSecret(err error, user, password string) error {
	if err == nil || password == "" {
		return err
	}
	msg := err.Error()
	plain := "\x00" + user + "\x00" + password
	var forms []string
	for _, v := range [][]byte{[]byte(plain), []byte(password)} {
		forms = append(forms,
			base64.StdEncoding.EncodeToString(v),
			base64.RawStdEncoding.EncodeToString(v),
			base64.URLEncoding.EncodeToString(v),
			base64.RawURLEncoding.EncodeToString(v),
			hex.EncodeToString(v),
			strings.ToUpper(hex.EncodeToString(v)),
		)
	}
	forms = append(forms, url.QueryEscape(password), url.PathEscape(password), password)
	for _, s := range forms {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "<redacted>")
		}
	}
	if msg == err.Error() {
		return err
	}
	return errors.New(msg)
}
