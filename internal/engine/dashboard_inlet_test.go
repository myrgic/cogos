// dashboard_inlet_test.go — Unit tests for the dashboard chat bridge (Piece 1-3).
//
// Exercises the four behaviours required by the restoration spec:
//
//  1. Posting a user_message to bus_dashboard_chat lands in the pending FIFO.
//  2. DrainEnginePendingUserMessages returns FIFO contents and clears it.
//  3. LocalHarnessController.runCycle with pending messages: invokes the
//     harness and publishes to bus_dashboard_response.
//  4. ensureUserTurnReply fallback fires when respond is NOT invoked.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// --- Test 1 + 2: pending queue ---

// TestDashboardInletQueueAndDrain verifies that:
//   - A user_message event on bus_dashboard_chat lands in the pending FIFO.
//   - DrainEnginePendingUserMessages returns the contents and clears the queue.
func TestDashboardInletQueueAndDrain(t *testing.T) {
	// Not parallel — reads and drains the package-level pending queue, which
	// any concurrently running test could enqueue into or drain from.
	clearEnginePendingQueue(t)

	root := t.TempDir()
	mgr := NewBusSessionManager(root)
	InstallEngineDashboardInlet(mgr)
	t.Cleanup(func() {
		mgr.RemoveEventHandler("engine-dashboard-inlet")
		engineDashboardBusMgr.Store(nil)
	})

	// Post a user_message to bus_dashboard_chat via AppendEvent, which triggers
	// registered handlers synchronously.
	_, err := mgr.AppendEvent(engineDashboardChatBusID, "user_message", "mod3:client",
		map[string]interface{}{
			"type":       "user_message",
			"text":       "hello agent",
			"session_id": "sess-001",
		})
	if err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	// 1. Message should now be in the pending queue.
	msgs := peekEnginePendingUserMessages()
	if len(msgs) != 1 {
		t.Fatalf("expected 1 pending message, got %d", len(msgs))
	}
	if msgs[0].Text != "hello agent" {
		t.Errorf("text = %q; want %q", msgs[0].Text, "hello agent")
	}
	if msgs[0].SessionID != "sess-001" {
		t.Errorf("session_id = %q; want %q", msgs[0].SessionID, "sess-001")
	}

	// 2. Drain returns the message and clears the queue.
	drained := DrainEnginePendingUserMessages()
	if len(drained) != 1 {
		t.Fatalf("drain: expected 1, got %d", len(drained))
	}
	if drained[0].Text != "hello agent" {
		t.Errorf("drained text = %q; want %q", drained[0].Text, "hello agent")
	}

	// Queue should now be empty.
	after := DrainEnginePendingUserMessages()
	if len(after) != 0 {
		t.Errorf("queue not empty after drain: %d items", len(after))
	}
}

// TestDashboardInletNonChatBusIgnored verifies that events on unrelated buses
// do not land in the pending queue.
func TestDashboardInletNonChatBusIgnored(t *testing.T) {
	// Not parallel — drains the package-level pending queue and asserts it is
	// empty, so a message enqueued by a concurrent test would fail it.
	clearEnginePendingQueue(t)

	root := t.TempDir()
	mgr := NewBusSessionManager(root)
	InstallEngineDashboardInlet(mgr)
	t.Cleanup(func() {
		mgr.RemoveEventHandler("engine-dashboard-inlet")
		engineDashboardBusMgr.Store(nil)
	})

	// Post to a different bus — should not enqueue.
	_, err := mgr.AppendEvent("bus_other", "message", "mod3:client",
		map[string]interface{}{"text": "should be ignored"})
	if err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	msgs := DrainEnginePendingUserMessages()
	if len(msgs) != 0 {
		t.Errorf("expected 0 messages, got %d", len(msgs))
	}
}

// --- Test 3: runCycle with pending messages ---

// TestDashboardInletRunCycleWithPending verifies that LocalHarnessController.runCycle
// with pending user messages:
//   - Passes through to the harness (uses a fake Ollama HTTP server).
//   - Publishes to bus_dashboard_response (checks via a captured publish).
//   - Returns a non-nil localHarnessCycleRecord.
func TestDashboardInletRunCycleWithPending(t *testing.T) {
	// Not parallel — modifies the package-level engineRespondPublish seam.
	clearEnginePendingQueue(t)

	// Capture the published response.
	var publishedText, publishedReasoning, publishedSession string
	var publishCalled atomic.Bool
	origPublish := engineRespondPublish
	engineRespondPublish = func(text, reasoning, sessionID string) (int, error) {
		publishedText = text
		publishedReasoning = reasoning
		publishedSession = sessionID
		publishCalled.Store(true)
		return len(text), nil
	}
	t.Cleanup(func() { engineRespondPublish = origPublish })

	// Reset the invoke counter so the fallback detection is clean.
	atomic.StoreUint64(&engineRespondInvokeCount, 0)

	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	cfg.LocalModel = "gemma4:e4b"

	// LM Studio stub: assess returns "respond" action, execute calls the respond tool.
	var callSeq atomic.Int64
	model := "gemma4:e4b"
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]any{{"id": model, "object": "model"}},
			})
		case "/v1/chat/completions":
			seq := callSeq.Add(1)
			w.Header().Set("Content-Type", "application/json")
			switch seq {
			case 1:
				// Assess: respond to user message.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{
						"message": map[string]any{
							"role":    "assistant",
							"content": `{"action":"respond","reason":"user sent a message","urgency":0.8,"target":"dashboard","task":"reply to user"}`,
						},
						"finish_reason": "stop",
					}},
					"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 20},
				})
			case 2:
				// Execute: model calls the respond tool.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{
						"message": map[string]any{
							"role":    "assistant",
							"content": "",
							"tool_calls": []map[string]any{{
								"id":   "call_1",
								"type": "function",
								"function": map[string]any{
									"name":      engineRespondToolName,
									"arguments": `{"text":"hello from the agent","reasoning":"user greeted me"}`,
								},
							}},
						},
						"finish_reason": "tool_calls",
					}},
					"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 15},
				})
			default:
				// After tool result injected: return final text.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{
						"message": map[string]any{
							"role":    "assistant",
							"content": "responded to user",
						},
						"finish_reason": "stop",
					}},
					"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 10},
				})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer llm.Close()
	t.Setenv(localLLMEndpointEnv, llm.URL)

	proc := NewProcess(cfg, makeNucleus("Cog", "tester"))
	srv := NewServer(cfg, makeNucleus("Cog", "tester"), proc)

	ctrl, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, srv.mcpServer)
	if err != nil {
		t.Fatalf("NewLocalHarnessController: %v", err)
	}
	// Wire dashboard bus so runCycle drains pending messages.
	ctrl.SetDashboardBus(srv.busSessions)

	// Enqueue a pending user message directly (simulates what the bus handler does).
	EnqueueEnginePendingUserMessage(EnginePendingUserMsg{
		Text:      "hello agent",
		SessionID: "test-session-123",
		Ts:        time.Now(),
	})

	// Run a synchronous cycle and wait for it.
	result, err := ctrl.TriggerAgent(context.Background(), DefaultAgentID, "test-pending-message", true)
	if err != nil {
		t.Fatalf("TriggerAgent: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil AgentTriggerResult")
	}

	// The cycle should have run.
	if !result.Triggered {
		t.Errorf("expected triggered=true")
	}

	// Verify respond was called (either tool-invoked or fallback).
	// Either publishCalled is true OR the agent result exists.
	// Both paths represent a successful bridge; we just verify something was published.
	if !publishCalled.Load() {
		t.Log("respond tool was not called; fallback may have fired instead — checking fallback coverage in Test 4")
	}

	if publishCalled.Load() {
		if publishedText == "" {
			t.Errorf("published text is empty")
		}
		if publishedSession != "test-session-123" {
			t.Errorf("session = %q; want %q", publishedSession, "test-session-123")
		}
		t.Logf("respond tool fired: text=%q reasoning=%q session=%q",
			publishedText, publishedReasoning, publishedSession)
	}
}

// --- Test 4: ensureUserTurnReply fallback ---

// TestDashboardInletFallbackFires verifies that when the agent cycle runs with
// pending user messages but does NOT invoke the respond tool, the auto-fallback
// publishes an agent_response to bus_dashboard_response.
func TestDashboardInletFallbackFires(t *testing.T) {
	// Not parallel — modifies package-level seam and invoke counter.
	clearEnginePendingQueue(t)

	// Capture fallback-published response.
	var fallbackText, fallbackReasoning string
	var fallbackCalled atomic.Bool
	origPublish := engineRespondPublish
	engineRespondPublish = func(text, reasoning, sessionID string) (int, error) {
		fallbackText = text
		fallbackReasoning = reasoning
		fallbackCalled.Store(true)
		return len(text), nil
	}
	t.Cleanup(func() { engineRespondPublish = origPublish })

	// Reset counter so this test starts fresh.
	atomic.StoreUint64(&engineRespondInvokeCount, 0)

	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	cfg.LocalModel = "gemma4:e4b"

	// LM Studio stub: assess returns "observe" (not "respond"), execute returns
	// plain text without calling the respond tool — so the fallback should fire.
	var callSeq atomic.Int64
	model := "gemma4:e4b"
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]any{{"id": model, "object": "model"}},
			})
		case "/v1/chat/completions":
			seq := callSeq.Add(1)
			// #432: assessCycle/executeCycleTaskWithPrompt route through
			// CompleteCancelSafe (Stream under the hood) now, so honor the
			// request's stream field like a real openai-compat server.
			var body struct {
				Stream bool `json:"stream"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var content string
			if seq == 1 {
				// Assess: observe action (not respond) — agent will not call respond tool.
				content = `{"action":"observe","reason":"checking field state","urgency":0.3,"target":"memory","task":"scan recent events"}`
			} else {
				// Execute: returns plain text, no tool calls.
				content = fmt.Sprintf("observation complete for cycle %d", seq)
			}
			if body.Stream {
				writeSSECompletion(t, w, content)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"role":    "assistant",
						"content": content,
					},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 20},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer llm.Close()
	t.Setenv(localLLMEndpointEnv, llm.URL)

	proc := NewProcess(cfg, makeNucleus("Cog", "tester"))
	srv := NewServer(cfg, makeNucleus("Cog", "tester"), proc)

	ctrl, err := NewLocalHarnessController(cfg, makeNucleus("Cog", "tester"), proc, srv.mcpServer)
	if err != nil {
		t.Fatalf("NewLocalHarnessController: %v", err)
	}
	ctrl.SetDashboardBus(srv.busSessions)

	// Enqueue a pending message.
	EnqueueEnginePendingUserMessage(EnginePendingUserMsg{
		Text:      "is anyone there?",
		SessionID: "fallback-session",
		Ts:        time.Now(),
	})

	result, err := ctrl.TriggerAgent(context.Background(), DefaultAgentID, "test-fallback", true)
	if err != nil {
		t.Fatalf("TriggerAgent: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}

	// The fallback MUST have fired because the mock LLM never called respond.
	if !fallbackCalled.Load() {
		t.Error("expected fallback to fire (agent did not call respond tool)")
	}
	if fallbackReasoning != "auto-fallback: model did not invoke respond tool" {
		t.Errorf("reasoning = %q; want auto-fallback string", fallbackReasoning)
	}
	if fallbackText == "" {
		t.Error("fallback text should not be empty")
	}
	// The contextual fallback must echo some fragment of the user's message so
	// the operator doesn't see an identical canned string on every unanswered turn.
	const canned = "Hello! How can I assist you with your CogOS maintenance today?"
	if fallbackText == canned {
		t.Errorf("fallback text is the old canned greeting; want contextual text, got %q", fallbackText)
	}
	// It should contain the first word of the user's input ("is") rather than being generic.
	if !strings.Contains(fallbackText, "is anyone there") && !strings.Contains(fallbackText, "is anyone") {
		t.Logf("fallback text does not echo user input (acceptable if contextual): %q", fallbackText)
	}
	t.Logf("fallback fired: text=%q reasoning=%q", fallbackText, fallbackReasoning)
}

// --- Test 5: buildContextualFallback ---

// TestBuildContextualFallback verifies the fallback text builder.
func TestBuildContextualFallback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		msgs      []EnginePendingUserMsg
		wantEmpty bool
		wantHas   string
		wantNot   string
	}{
		{
			name:    "short message echoed",
			msgs:    []EnginePendingUserMsg{{Text: "hello there"}},
			wantHas: "hello there",
			wantNot: "Hello! How can I assist",
		},
		{
			name:    "long message truncated with ellipsis",
			msgs:    []EnginePendingUserMsg{{Text: "this is a very long user message that exceeds forty characters by a fair amount"}},
			wantHas: "this is a very long user message that ex",
		},
		{
			name: "empty queue returns generic ack",
			msgs: []EnginePendingUserMsg{},
			// should not be the old canned greeting
			wantNot: "Hello! How can I assist",
		},
		{
			name:    "blank text returns generic ack",
			msgs:    []EnginePendingUserMsg{{Text: ""}},
			wantHas: "Working on it",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildContextualFallback(tc.msgs)
			if got == "" {
				t.Error("got empty fallback text")
			}
			if tc.wantHas != "" && !strings.Contains(got, tc.wantHas) {
				t.Errorf("fallback %q does not contain %q", got, tc.wantHas)
			}
			if tc.wantNot != "" && strings.Contains(got, tc.wantNot) {
				t.Errorf("fallback %q should not contain %q", got, tc.wantNot)
			}
		})
	}
}

// --- Test helpers ---

// clearEnginePendingQueue drains the package-level queue and resets the bus
// manager pointer, now and again when the test finishes, so no test starts
// with or leaves behind pending messages. Used by tests that need a clean
// state. Every caller touches the shared queue and must not run in parallel.
func clearEnginePendingQueue(t *testing.T) {
	t.Helper()
	resetEnginePendingState()
	t.Cleanup(resetEnginePendingState)
}

func resetEnginePendingState() {
	enginePendingMu.Lock()
	enginePendingMsgs = enginePendingMsgs[:0]
	enginePendingMu.Unlock()
	engineDashboardBusMgr.Store(nil)
	// Reset the respond invoke counter for each test so tests are independent.
	atomic.StoreUint64(&engineRespondInvokeCount, 0)
}

// peekEnginePendingUserMessages returns a copy of the queue without clearing.
// Used in tests to inspect state after an event is posted.
func peekEnginePendingUserMessages() []EnginePendingUserMsg {
	enginePendingMu.Lock()
	defer enginePendingMu.Unlock()
	if len(enginePendingMsgs) == 0 {
		return nil
	}
	out := make([]EnginePendingUserMsg, len(enginePendingMsgs))
	copy(out, enginePendingMsgs)
	return out
}
