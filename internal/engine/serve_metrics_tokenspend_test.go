package engine

import (
	"strings"
	"sync"
	"testing"
)

// TestRecordTurnRollsUpTokenSpendMetric drives RecordTurn with a known usage and asserts the rendered /metrics
// text carries the rolled-up cogos_tokens_spent_total series. The model label here is a bounded metric label
// (TokenSpendModel), set directly the way the HTTP call sites do after the router check, so the test exercises
// the accumulator and renderer without a live router.
func TestRecordTurnRollsUpTokenSpendMetric(t *testing.T) {
	const provider = "test-spend-provider"
	const model = "test-spend-model"
	t.Cleanup(func() { resetTokenSpendForTests() })
	resetTokenSpendForTests()

	p, _, sessionID := newTestProcessForTurns(t)
	turn := &TurnRecord{
		TurnID:          "tokenspend-turn-1",
		TurnIndex:       1,
		SessionID:       sessionID,
		Prompt:          "hi",
		Response:        "hello",
		Provider:        provider,
		Model:           model,
		TokenSpendModel: model,
		Usage:           newTurnUsage(24, 452, 14944, 278906),
	}
	if err := p.RecordTurn(turn); err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}

	out := renderTokenSpendMetrics()
	for _, want := range []string{
		"# TYPE cogos_tokens_spent_total counter",
		`cogos_tokens_spent_total{provider="test-spend-provider",model="test-spend-model",kind="input"} 24`,
		`cogos_tokens_spent_total{provider="test-spend-provider",model="test-spend-model",kind="output"} 452`,
		`cogos_tokens_spent_total{provider="test-spend-provider",model="test-spend-model",kind="cache_read"} 14944`,
		`cogos_tokens_spent_total{provider="test-spend-provider",model="test-spend-model",kind="cache_write"} 278906`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered token-spend output missing %q\n--- got ---\n%s", want, out)
		}
	}

	// Counters accumulate across turns: a second turn adds, not replaces.
	turn2 := *turn
	turn2.TurnID = "tokenspend-turn-2"
	turn2.TurnIndex = 2
	turn2.Usage = newTurnUsage(1, 2, 3, 4)
	if err := p.RecordTurn(&turn2); err != nil {
		t.Fatalf("RecordTurn turn2: %v", err)
	}
	out = renderTokenSpendMetrics()
	if !strings.Contains(out, `cogos_tokens_spent_total{provider="test-spend-provider",model="test-spend-model",kind="input"} 25`) {
		t.Errorf("expected accumulated input=25 after two turns\n--- got ---\n%s", out)
	}
}

// TestRecordTurnZeroUsageAddsNoSeries verifies an errored turn with no provider usage does not fabricate a series.
func TestRecordTurnZeroUsageAddsNoSeries(t *testing.T) {
	const provider = "test-zero-provider"
	t.Cleanup(func() { resetTokenSpendForTests() })
	resetTokenSpendForTests()

	p, _, sessionID := newTestProcessForTurns(t)
	turn := &TurnRecord{
		TurnID:          "tokenspend-zero-1",
		TurnIndex:       1,
		SessionID:       sessionID,
		Prompt:          "hi",
		Provider:        provider,
		Model:           "m",
		TokenSpendModel: "m",
		Status:          "error",
		Error:           "boom",
	}
	if err := p.RecordTurn(turn); err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}
	if strings.Contains(renderTokenSpendMetrics(), provider) {
		t.Errorf("zero-usage errored turn must not create a series for provider %q", provider)
	}
}

// TestTokenSpendModelLabelFoldsUnknownToOther is the cardinality guard for the review's first finding: a
// client-supplied model string the router does not recognise must never become its own metric label. Every
// unknown id lands in the single "other" bucket, so N distinct junk model strings add exactly one series.
func TestTokenSpendModelLabelFoldsUnknownToOther(t *testing.T) {
	t.Cleanup(func() { resetTokenSpendForTests() })
	resetTokenSpendForTests()

	// nil router: only the static alias table is knowable, so every ad-hoc id is unknown.
	for i := 0; i < 50; i++ {
		label := tokenSpendModelLabel(nil, "attacker-model-"+strings.Repeat("x", i+1))
		if label != tokenSpendOtherModel {
			t.Fatalf("unknown model mapped to %q; want %q", label, tokenSpendOtherModel)
		}
		recordTokenSpend("anthropic", label, newTurnUsage(1, 1, 0, 0))
	}
	out := renderTokenSpendMetrics()
	if got := strings.Count(out, `kind="input"`); got != 1 {
		t.Fatalf("50 distinct unknown models produced %d input series; want 1 (the other bucket)\n%s", got, out)
	}
	if strings.Contains(out, "attacker-model") {
		t.Fatalf("a raw client model string leaked into /metrics\n%s", out)
	}
}

// TestTokenSpendModelLabelKeepsKnownAndEmpty: a model the router knows keeps its own label; an empty model
// (provider-default routing) stays empty rather than becoming a fabricated name.
func TestTokenSpendModelLabelKeepsKnownAndEmpty(t *testing.T) {
	if got := tokenSpendModelLabel(nil, ""); got != "" {
		t.Fatalf("empty model labelled %q; want empty", got)
	}
	// "foreground" is a static intent alias, known without a live router.
	if got := tokenSpendModelLabel(nil, "foreground"); got != "foreground" {
		t.Fatalf("known alias labelled %q; want foreground", got)
	}
}

// TestTokenSpendSeriesCeilingFoldsOverflow: even past the router bound, the accumulator holds at most
// tokenSpendMaxSeries keys; overflow folds into the provider's "other" bucket, so memory stays bounded.
func TestTokenSpendSeriesCeilingFoldsOverflow(t *testing.T) {
	t.Cleanup(func() { resetTokenSpendForTests() })
	resetTokenSpendForTests()

	for i := 0; i < tokenSpendMaxSeries+100; i++ {
		recordTokenSpend("p", "m"+strings.Repeat("y", i%7)+string(rune('a'+i%26))+itoaForTest(i), newTurnUsage(1, 0, 0, 0))
	}
	tokenSpendMu.Lock()
	n := len(tokenSpend)
	tokenSpendMu.Unlock()
	if n > tokenSpendMaxSeries+1 {
		t.Fatalf("accumulator holds %d keys; want <= %d (ceiling + one other bucket)", n, tokenSpendMaxSeries+1)
	}
}

// TestRenderEscapesLabelValuesPerPrometheusSpec: a control character or a quote/backslash in a model label must be
// escaped with the exposition-format rules (\\, \", \n), never Go's %q (\x01, \u....), which a strict scraper rejects.
func TestRenderEscapesLabelValuesPerPrometheusSpec(t *testing.T) {
	t.Cleanup(func() { resetTokenSpendForTests() })
	resetTokenSpendForTests()

	recordTokenSpend("prov", "a\x01b", newTurnUsage(1, 0, 0, 0))
	recordTokenSpend("prov", "q\"x\\y\nz", newTurnUsage(1, 0, 0, 0))
	out := renderTokenSpendMetrics()

	if strings.Contains(out, `\x01`) || strings.Contains(out, `\u`) {
		t.Fatalf("output used Go %%q escapes, which are invalid Prometheus:\n%s", out)
	}
	// Spec escapes present: the quote, the backslash and the newline become \", \\ and \n.
	for _, want := range []string{`model="q\"x\\y\nz"`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing spec-escaped label %q in:\n%s", want, out)
		}
	}
	// No raw newline may split a sample line: every non-comment line must be a complete sample ending in a value.
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		if !strings.HasPrefix(line, "cogos_tokens_spent_total{") || !strings.Contains(line, "} ") {
			t.Fatalf("raw newline split a sample line: %q\n%s", line, out)
		}
	}
}

// TestTokenSpendConcurrentRecordAndRender: RecordTurn-side writes and /metrics renders run concurrently. Under
// -race this fails if the mutex is removed; it also checks the totals are exact (no lost updates).
func TestTokenSpendConcurrentRecordAndRender(t *testing.T) {
	t.Cleanup(func() { resetTokenSpendForTests() })
	resetTokenSpendForTests()

	const writers = 8
	const perWriter = 200
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				recordTokenSpend("conc", "known", newTurnUsage(1, 0, 0, 0))
				_ = renderTokenSpendMetrics()
			}
		}()
	}
	wg.Wait()
	out := renderTokenSpendMetrics()
	want := `cogos_tokens_spent_total{provider="conc",model="known",kind="input"} 1600`
	if !strings.Contains(out, want) {
		t.Fatalf("lost updates under concurrency; want %q in:\n%s", want, out)
	}
}

// TestRenderDeterministicOrder: series are rendered in sorted (provider, model) order, so the scrape body is stable.
func TestRenderDeterministicOrder(t *testing.T) {
	t.Cleanup(func() { resetTokenSpendForTests() })
	resetTokenSpendForTests()

	recordTokenSpend("zeta", "m1", newTurnUsage(1, 0, 0, 0))
	recordTokenSpend("alpha", "m2", newTurnUsage(1, 0, 0, 0))
	recordTokenSpend("alpha", "m1", newTurnUsage(1, 0, 0, 0))
	out := renderTokenSpendMetrics()
	iA1 := strings.Index(out, `provider="alpha",model="m1"`)
	iA2 := strings.Index(out, `provider="alpha",model="m2"`)
	iZ := strings.Index(out, `provider="zeta",model="m1"`)
	if !(iA1 >= 0 && iA1 < iA2 && iA2 < iZ) {
		t.Fatalf("series not in sorted (provider,model) order: %d %d %d\n%s", iA1, iA2, iZ, out)
	}
}

// resetTokenSpendForTests clears the process-global accumulator so tests are isolated and order-independent.
func resetTokenSpendForTests() {
	tokenSpendMu.Lock()
	defer tokenSpendMu.Unlock()
	tokenSpend = map[tokenSpendKey]*TurnUsage{}
}

func itoaForTest(i int) string {
	const digits = "0123456789"
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{digits[i%10]}, b...)
		i /= 10
	}
	return string(b)
}
