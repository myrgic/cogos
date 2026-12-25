package engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func maintenanceRun(t *testing.T, root string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := runMaintenanceCmd(args, root, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestMaintenanceCLILifecycle(t *testing.T) {
	root := makeWorkspace(t)
	code, out, errOut := maintenanceRun(t, root, "declare", "db-move", "--scope", "constellation:example",
		"--for", "4h", "--allow", "restart any service", "--allow", "restart the kernel",
		"--ask", "rebooting a machine", "--by", "sam")
	if code != 0 || errOut != "" || !strings.Contains(out, "### ACTIVE: db-move (constellation:example)") {
		t.Fatalf("declare = %d\n%s\n%s", code, out, errOut)
	}

	_, out, _ = maintenanceRun(t, root, "list", "--json")
	var report struct {
		Windows []struct {
			Name, State string
			Allows      []string
		}
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Windows) != 1 || report.Windows[0].State != "active" || len(report.Windows[0].Allows) != 2 {
		t.Errorf("list --json = %s", out)
	}

	if code, _, errOut := maintenanceRun(t, root, "clear", "db-move"); code != 0 || errOut != "" {
		t.Fatalf("clear = %d %s", code, errOut)
	}
	ledger, err := os.ReadFile(filepath.Join(root, ".cog", "ledger", maintenanceLedgerSession, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"maintenance.declared", "maintenance.cleared"} {
		if !strings.Contains(string(ledger), want) {
			t.Errorf("ledger lacks %s", want)
		}
	}
}

func TestMaintenanceDeclareRefusals(t *testing.T) {
	root := makeWorkspace(t)
	ok := []string{"declare", "w", "--by", "sam", "--allow", "x"}
	for name, extra := range map[string][]string{
		"no scope":       {"--for", "1h"},
		"unknown scope":  {"--scope", "node:a", "--for", "1h"},
		"no end":         {"--scope", "org:example"},
		"two ends":       {"--scope", "org:example", "--for", "1h", "--until", "2099-01-01T00:00:00Z"},
		"already over":   {"--scope", "org:example", "--until", "2020-01-01T00:00:00Z", "--starts", "2019-12-31T00:00:00Z"},
		"no offset":      {"--scope", "org:example", "--until", "2099-01-01T00:00:00"},
		"too long":       {"--scope", "org:example", "--for", "1000h"},
		"stray argument": {"--scope", "org:example", "--for", "1h", "extra"},
	} {
		if code, _, _ := maintenanceRun(t, root, append(append([]string{}, ok...), extra...)...); code == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
	if code, _, _ := maintenanceRun(t, root, "declare", "w", "--by", "sam", "--scope", "org:example", "--for", "1h"); code == 0 {
		t.Error("nothing allowed: accepted")
	}
}

func TestMaintenanceBlockSurvivesBudgetAndExpires(t *testing.T) {
	root := makeWorkspace(t)
	if blk := buildMaintenanceBlock(root, time.Now()); blk != nil {
		t.Fatalf("block without windows: %+v", blk)
	}
	if code, _, errOut := maintenanceRun(t, root, "declare", "w", "--by", "sam", "--scope", "org:example",
		"--for", "1h", "--allow", "restart any service"); code != 0 {
		t.Fatal(errOut)
	}
	blk := buildMaintenanceBlock(root, time.Now())
	if blk == nil {
		t.Fatal("no block for a declared window")
	}
	frame := &ContextFrame{Blocks: []ContextBlock{*blk, NewBlock(BlockKnowledge, strings.Repeat("k", 4000))}}
	frame.FitBudget(10)
	if len(frame.Blocks) != 1 || frame.Blocks[0].Name != BlockMaintenance {
		t.Errorf("after FitBudget: %+v", frame.Blocks)
	}
	later := buildMaintenanceBlock(root, time.Now().Add(2*time.Hour))
	if later == nil || !strings.Contains(later.Content, "STALE") || strings.Contains(later.Content, "restart any service") {
		t.Errorf("after the end: %+v", later)
	}
}

func TestMaintenanceReachesFoveatedContextAndMCP(t *testing.T) {
	root := makeWorkspace(t)
	if code, _, errOut := maintenanceRun(t, root, "declare", "w", "--by", "sam", "--scope", "org:example",
		"--for", "1h", "--allow", "restart any service"); code != 0 {
		t.Fatal(errOut)
	}
	cfg := makeConfig(t, root)
	process := NewProcess(cfg, makeNucleus("Cog", "tester"))
	srv := NewServer(cfg, makeNucleus("Cog", "tester"), process)
	rec := httptest.NewRecorder()
	srv.handleFoveatedContext(rec, httptest.NewRequest(http.MethodPost, "/v1/context/foveated",
		strings.NewReader(`{"prompt":"restart it"}`)))
	if !strings.Contains(rec.Body.String(), "ACTIVE: w (org:example)") {
		t.Errorf("foveated context lacks the window: %s", rec.Body.String())
	}

	m := NewMCPServer(cfg, makeNucleus("Cog", "tester"), process)
	res, _, err := m.toolReadMaintenance(t.Context(), &mcp.CallToolRequest{}, readMaintenanceInput{})
	if err != nil {
		t.Fatal(err)
	}
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, `"state": "active"`) && !strings.Contains(text, `"state":"active"`) {
		t.Errorf("MCP result: %s", text)
	}
	if _, ok := m.deferredHandlers["cog_read_maintenance_windows"]; !ok {
		t.Error("tool is not in the deferred catalog")
	}
}
