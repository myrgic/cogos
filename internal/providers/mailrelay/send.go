package mailrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

// SendRequest is one outbound mail. Each To entry is a declared short name or
// a declared address.
type SendRequest struct {
	To      []string `json:"to"`
	Subject string   `json:"subject"`
	Body    string   `json:"body"`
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
)

// maxRecipients bounds one message; the plane is for waking seats, not lists.
const maxRecipients = 5

// Send records the mail in the ledger, then sends it. If the record write
// fails, nothing is sent.
func (p *Provider) Send(ctx context.Context, req SendRequest) (SendResult, error) {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.Enabled {
		return SendResult{}, ErrDisabled
	}
	p.sec.load()
	if p.sec.password == "" {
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
	if !p.sends.allow(p.now(), cfg.sendsPerHour()) {
		return SendResult{}, ErrRateLimited
	}
	id := "mail-" + uuid.NewString()
	record := map[string]interface{}{
		"id":       id,
		"from":     cfg.From,
		"to":       to,
		"to_names": names,
		"subject":  subject,
		"body":     req.Body,
	}
	if err := p.emit(EventMessageSending, record); err != nil {
		return SendResult{}, fmt.Errorf("record before send failed, not sent: %w", err)
	}
	msg := buildMessage(cfg.From, cfg.FromName, to, subject, req.Body, id, p.now())
	err := p.sender.send(ctx, outbound{
		host: cfg.host(), port: cfg.port(),
		user: cfg.From, password: p.sec.password,
		from: cfg.From, to: to, data: msg,
	})
	if err != nil {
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
		res, err := p.Send(r.Context(), req)
		switch {
		case err == nil:
			writeJSON(w, http.StatusOK, res)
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
