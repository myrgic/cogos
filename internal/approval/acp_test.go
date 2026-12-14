package approval

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/acprpc"
	"github.com/myrgic/cogos/internal/acprpc/acpfake"
)

// updates records the agent's session/update notifications.
type updates struct {
	mu    sync.Mutex
	texts []string
}

func (u *updates) HandleRequest(method string, _ json.RawMessage) (any, error) {
	return nil, &acprpc.Error{Code: acprpc.CodeMethodNotFound, Message: method}
}

func (u *updates) HandleNotification(method string, params json.RawMessage) {
	var p struct {
		Update struct {
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	_ = json.Unmarshal(params, &p)
	u.mu.Lock()
	u.texts = append(u.texts, p.Update.Content.Text)
	u.mu.Unlock()
}

func (u *updates) all() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return strings.Join(u.texts, "\n")
}

// connectFake wires an in-process acpfake agent to an acprpc client whose
// handler is h.
func connectFake(t *testing.T, h acprpc.Handler) *acprpc.Conn {
	t.Helper()
	toAgentR, toAgentW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	acpfake.Serve(toAgentR, toClientW, false)
	conn := acprpc.NewConn(toClientR, toAgentW, h)
	t.Cleanup(func() { _ = toAgentW.Close(); _ = toClientW.Close() })
	return conn
}

func prompt(t *testing.T, conn *acprpc.Conn, sid, text string) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- conn.Call(context.Background(), "session/prompt", map[string]any{
			"sessionId": sid, "prompt": []map[string]any{{"type": "text", "text": text}},
		}, nil)
	}()
	return done
}

func waitPending(t *testing.T, b *Broker) Hold {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p := b.Pending(); len(p) == 1 {
			return p[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the fake agent's permission request was never held")
	return Hold{}
}

// The ACP agent asks session/request_permission; the request is held; the
// owner's typed Response resolves it, and the agent receives
// {outcome: selected, optionId} with exactly the chosen option.
func TestACPHandlerResolvesFakeAgentWithTypedResponse(t *testing.T) {
	b, rec, _ := newTestBroker(t)
	ups := &updates{}
	conn := connectFake(t, &ACPHandler{Broker: b, Next: ups})
	var ns struct {
		SessionID string `json:"sessionId"`
	}
	if err := conn.Call(context.Background(), "session/new", map[string]any{"cwd": "/tmp", "mcpServers": []any{}}, &ns); err != nil {
		t.Fatal(err)
	}
	done := prompt(t, conn, ns.SessionID, "permission please")
	h := waitPending(t, b)
	if h.SessionID != ns.SessionID || h.Title != "write file" || len(h.Options) != 2 {
		t.Fatalf("held = %+v", h)
	}
	// The content hash is the hash of what the agent sent, canonicalized.
	if _, sum, _ := CanonicalRequest(h.Request); sum != h.ContentHash {
		t.Fatalf("hash %s does not bind the held request (%s)", h.ContentHash, sum)
	}

	// A wrong answer first: refused, the agent is still waiting.
	bad := ownerAnswer(h, "allow")
	bad.Source = SourceConnectorText
	if _, err := b.Answer(bad); err == nil {
		t.Fatal("connector text answered a hold")
	}
	select {
	case err := <-done:
		t.Fatalf("turn ended on a refused answer: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	if _, err := b.Answer(ownerAnswer(h, "deny")); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := ups.all(); !strings.Contains(got, "permission:selected:deny") {
		t.Fatalf("agent saw %q, want permission:selected:deny", got)
	}
	if ev := rec.last(); ev.Outcome != OutcomeSelected || ev.OptionID != "deny" {
		t.Fatalf("ledger = %+v", ev)
	}
}

func TestACPHandlerExpiryAnswersCancelled(t *testing.T) {
	b := NewBroker(Config{Owner: owner, TTL: 30 * time.Millisecond})
	ups := &updates{}
	conn := connectFake(t, &ACPHandler{Broker: b, Next: ups})
	if err := <-prompt(t, conn, "sess-x", "permission please"); err != nil {
		t.Fatal(err)
	}
	if got := ups.all(); !strings.Contains(got, "permission:cancelled:") {
		t.Fatalf("agent saw %q, want cancelled", got)
	}
}
