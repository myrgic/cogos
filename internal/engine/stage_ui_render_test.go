package engine

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myrgic/cogos/internal/nodedecl"
)

// Tests for stage_ui_render.go. The four Dot review requirements (m-01ff62cc)
// map to:
//   1 two-layer fixture ........ TestStageUIRender_TwoLayerFixture
//   2 validate before compare .. TestStageUIRender_ValidatesBothSidesBeforeComparing
//   3 empty vs inherited owned . TestStageUIRender_EmptyOwnedPrefixesVsInherited
//   4 supervise {} vs absent ... TestStageUIRender_SuperviseEmptyVsAbsent

const renderLiveHead = `# head comment, kept byte for byte
identity_naked_default: true
enable_service_control: false   # trailing comment
# BEGIN stage_ui (deploy-stage-ui; delete through END to revert)
`
const renderLiveTail = `# END stage_ui

oauth:
  enabled: true
  issuer: https://stage.example
# END oauth
`

const renderLiveBlock = `stage_ui:
  addr: 127.0.0.1:7873
  upstream: http://127.0.0.1:7872
  public_host: stage.myrgic.com
  keys: enforce   # comment inside the block
`

func liveWith(block string) string { return renderLiveHead + block + renderLiveTail }

// declWith returns a node declaration whose stage_ui body is body, belonging
// to a kernel whose workspace is ws.
func declWith(ws, body string) string {
	return `node "node-a" {
  environment "wsl" {
    kernel "wsl" {
      workspace = "` + ws + `"
      port      = 6932
    }
    stage_ui "wsl" {
      kernel = "wsl"
` + body + `
    }
  }
}
`
}

const declMatching = `
      state       = "declared"
      addr        = "127.0.0.1:7873"
      upstream    = "http://127.0.0.1:7872"
      public_host = "stage.myrgic.com"
      keys        = "enforce"
      owned_prefixes = []
      tunnel {
        hostname   = "stage.myrgic.com"
        target     = "127.0.0.1:7873"
        managed_by = "x"
      }
      upstream_service "stage-python" {
        port = 7872
        bind = "127.0.0.1"
        workdir = "/w"
        fate = "retire"
      }
      restarters {
        observed = ["a", "b"]
        kernel_supervise_block = "absent"
        decision = "open"
      }`

func render(t *testing.T, live, decl string) (*stageUIRenderResult, error) {
	t.Helper()
	f, err := nodedecl.Parse([]byte(decl), "node-a.node.hcl")
	if err != nil {
		t.Fatalf("parse decl: %v", err)
	}
	return renderStageUI([]byte(live), f, "node-a", "/ws")
}

func mustRefuse(t *testing.T, live, decl, want string) {
	t.Helper()
	res, err := render(t, live, decl)
	if err == nil {
		t.Fatalf("not refused; in_sync=%v diffs=%v", res.InSync, res.Diffs)
	}
	if _, ok := err.(*stageUIRenderRefusal); !ok {
		t.Fatalf("error is not a refusal: %T %v", err, err)
	}
	if want != "" && !strings.Contains(err.Error(), want) {
		t.Fatalf("refusal %q does not mention %q", err, want)
	}
	t.Logf("refused: %v", err)
}

func TestStageUIRender_InSyncIsByteIdentical(t *testing.T) {
	live := liveWith(renderLiveBlock)
	res, err := render(t, live, declWith("/ws", declMatching))
	if err != nil {
		t.Fatal(err)
	}
	if !res.InSync || !bytes.Equal(res.Candidate, []byte(live)) {
		t.Fatalf("in_sync=%v diffs=%v", res.InSync, res.Diffs)
	}
}

func TestStageUIRender_DriftReplacesOnlyBetweenMarkers(t *testing.T) {
	live := liveWith(renderLiveBlock)
	decl := strings.Replace(declWith("/ws", declMatching), `keys        = "enforce"`, `keys        = "shadow"`, 1)
	decl = strings.Replace(decl, `owned_prefixes = []`, `owned_prefixes = ["/app.webmanifest", "/start"]`, 1)
	res, err := render(t, live, decl)
	if err != nil {
		t.Fatal(err)
	}
	if res.InSync || len(res.Diffs) != 2 {
		t.Fatalf("want 2 diffs, got in_sync=%v %v", res.InSync, res.Diffs)
	}
	c := string(res.Candidate)
	if !strings.HasPrefix(c, renderLiveHead) || !strings.HasSuffix(c, renderLiveTail) {
		t.Fatalf("bytes outside the markers changed:\n%s", c)
	}
	want := "stage_ui:\n  addr: 127.0.0.1:7873\n  upstream: http://127.0.0.1:7872\n  owned_prefixes: [/app.webmanifest, /start]\n  public_host: stage.myrgic.com\n  keys: shadow\n"
	if got := c[len(renderLiveHead) : len(c)-len(renderLiveTail)]; got != want {
		t.Fatalf("block:\n%s\nwant:\n%s", got, want)
	}
}

func TestStageUIRender_Idempotent(t *testing.T) {
	live := liveWith(renderLiveBlock)
	decl := strings.Replace(declWith("/ws", declMatching), `keys        = "enforce"`, `keys        = "shadow"`, 1)
	first, err := render(t, live, decl)
	if err != nil || first.InSync {
		t.Fatalf("first render: %v in_sync=%v", err, first != nil && first.InSync)
	}
	second, err := render(t, string(first.Candidate), decl)
	if err != nil {
		t.Fatal(err)
	}
	if !second.InSync || !bytes.Equal(second.Candidate, first.Candidate) {
		t.Fatalf("second render not in sync / not identical: %v", second.Diffs)
	}
}

func TestStageUIRender_AllFieldsRoundTrip(t *testing.T) {
	decl := declWith("/ws", `
      addr            = "127.0.0.1:7873"
      upstream        = "http://127.0.0.1:7872"
      static_dir      = "/srv/static"
      static_prefixes = ["/app-icons/", "/fonts/"]
      owned_prefixes  = ["/r/*/board.json"]
      public_host     = "stage.myrgic.com"
      keys            = "shadow"
      local_auth      = "enforce"
      local_actor     = "cog"
      connector_auth  = "shadow"
      connector_actor = "claude-web"
      supervise {
        cmd        = ["/usr/bin/python3", "stage.py"]
        cwd        = "/w"
        env_file   = "/w/.env"
        health_url = "http://127.0.0.1:7872/healthz"
        pidfile    = "/run/stage.pid"
        log_file   = "/var/log/stage.log"
      }`)
	res, err := render(t, liveWith(renderLiveBlock), decl)
	if err != nil {
		t.Fatal(err)
	}
	// renderStageUI already verified the candidate through LoadConfig; check
	// the fields here too so the test names what it holds.
	f, _ := nodedecl.Parse([]byte(decl), "d")
	sec, err := readStageUIDecl(f, "node-a", "/ws")
	if err != nil {
		t.Fatal(err)
	}
	cfg := loadCandidate(t, res.Candidate)
	if want := effectiveStageUIOf(sec); !equalStageUI(cfg.StageUI, want) {
		t.Fatalf("LoadConfig: %+v\nwant %+v", cfg.StageUI, want)
	}
	if !cfg.StageUI.Supervise.Present || cfg.StageUI.Supervise.LogFile != "/var/log/stage.log" ||
		cfg.StageUI.ConnectorActor != "claude-web" || len(cfg.StageUI.StaticPrefixes) != 2 {
		t.Fatalf("fields lost: %+v", cfg.StageUI)
	}
	again, err := render(t, string(res.Candidate), decl)
	if err != nil || !again.InSync {
		t.Fatalf("re-render: %v %v", err, again)
	}
}

func equalStageUI(a, b StageUIConfig) bool {
	return len(diffStageUI(a, b)) == 0
}

func loadCandidate(t *testing.T, cand []byte) *Config {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".cog", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".cog", "config", "kernel.yaml"), cand, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// Requirement 1. LoadConfig (config.go:437-445) decodes the whole file and,
// on ANY decode error, silently skips it: no stage_ui at all. On success it
// overlays v3 on the root. The fixture shows both behaviours of the real
// loader, then that the renderer refuses each case instead of comparing.
func TestStageUIRender_TwoLayerFixture(t *testing.T) {
	// Layer 1: a decode error OUTSIDE stage_ui.
	broken := strings.Replace(liveWith(renderLiveBlock), "identity_naked_default: true", "identity_naked_default: true\nport: not-a-number", 1)
	if cfg := loadCandidate(t, []byte(broken)); cfg.StageUI.Addr != "" || cfg.IdentityNakedDefault {
		t.Fatalf("premise: expected LoadConfig to silently drop the whole file, got stage_ui %+v", cfg.StageUI)
	}
	mustRefuse(t, broken, declWith("/ws", declMatching), "kernel ignores the whole file")

	// Layer 2: v3.stage_ui overlays the root block.
	layered := liveWith(renderLiveBlock) + "v3:\n  stage_ui:\n    owned_prefixes: [/start]\n    keys: shadow\n"
	cfg := loadCandidate(t, []byte(layered))
	if cfg.StageUI.Keys != "shadow" || len(cfg.StageUI.OwnedPrefixes) != 1 || cfg.StageUI.Addr != "127.0.0.1:7873" {
		t.Fatalf("premise: expected v3 overlaid on root, got %+v", cfg.StageUI)
	}
	mustRefuse(t, layered, declWith("/ws", declMatching), "v3.stage_ui")

	// An empty v3.stage_ui ({}) is still refused: it is a second layer.
	mustRefuse(t, liveWith(renderLiveBlock)+"v3:\n  stage_ui: {}\n", declWith("/ws", declMatching), "v3.stage_ui")
	// A v3 section WITHOUT stage_ui is fine (it cannot change stage_ui).
	if res, err := render(t, liveWith(renderLiveBlock)+"v3:\n  port: 6932\n", declWith("/ws", declMatching)); err != nil || !res.InSync {
		t.Fatalf("v3 without stage_ui: %v", err)
	}
}

// Requirement 2: both sides are strictly validated before any comparison, so
// an invalid side is refused even when the effective configs would compare
// equal (or the bad value would otherwise be ignored by the overlay).
func TestStageUIRender_ValidatesBothSidesBeforeComparing(t *testing.T) {
	decl := declWith("/ws", declMatching)
	liveCases := map[string]string{
		"unknown key":           renderLiveBlock + "  bogus: x\n",
		"unknown supervise key": renderLiveBlock + "  supervise:\n    cmd: [a]\n    pidfile: /p\n    log_file: /l\n    bogus: x\n",
		"non-string addr":       strings.Replace(renderLiveBlock, "addr: 127.0.0.1:7873", "addr: 7873", 1),
		"empty string ignored":  renderLiveBlock + "  static_dir: \"\"\n",
		"null value":            renderLiveBlock + "  static_dir: ~\n",
		"bad keys mode":         strings.Replace(renderLiveBlock, "keys: enforce", "keys: enforced", 1),
		"bad owned prefix":      renderLiveBlock + "  owned_prefixes: [start]\n",
		"empty static_prefixes": renderLiveBlock + "  static_prefixes: []\n",
		"non-loopback addr":     strings.Replace(renderLiveBlock, "127.0.0.1:7873", "0.0.0.0:7873", 1),
		"anchor":                renderLiveBlock + "  owned_prefixes: &o [/start]\n",
		"merge key":             renderLiveBlock + "  <<: {keys: off}\n",
		"list of numbers":       renderLiveBlock + "  owned_prefixes: [/a, 2]\n",
		"stray key in markers":  renderLiveBlock + "other: 1\n",
	}
	for name, blk := range liveCases {
		t.Run("live/"+name, func(t *testing.T) { mustRefuse(t, liveWith(blk), decl, "") })
	}

	declCases := map[string][2]string{
		"unknown attr":      {`keys        = "enforce"`, `keys        = "enforce"` + "\n      bogus = 1"},
		"unknown block":     {`restarters {`, "mystery {}\n      restarters {"},
		"number for string": {`addr        = "127.0.0.1:7873"`, `addr        = 7873`},
		"empty string":      {`public_host = "stage.myrgic.com"`, `public_host = ""`},
		"bad mode":          {`keys        = "enforce"`, `keys        = "on"`},
		"bad owned":         {`owned_prefixes = []`, `owned_prefixes = ["start"]`},
		"variable":          {`addr        = "127.0.0.1:7873"`, `addr        = var.addr`},
		"unknown in tunnel": {`managed_by = "x"`, `managed_by = "x"` + "\n        extra = 1"},
		"non-loopback":      {`addr        = "127.0.0.1:7873"`, `addr        = "0.0.0.0:7873"`},
	}
	for name, c := range declCases {
		t.Run("decl/"+name, func(t *testing.T) {
			d := strings.Replace(decl, c[0], c[1], 1)
			if d == decl {
				t.Fatalf("fixture replace %q did not apply", c[0])
			}
			mustRefuse(t, liveWith(renderLiveBlock), d, "")
		})
	}
}

// Requirement 3: an explicit owned_prefixes = [] is not "no change". When the
// live (effective) config owns routes, it is drift, reported as clearing them,
// and the candidate says owned_prefixes: [] explicitly. A v3 layer that the
// routes might be inherited from is refused outright (TwoLayerFixture).
func TestStageUIRender_EmptyOwnedPrefixesVsInherited(t *testing.T) {
	live := liveWith(renderLiveBlock + "  owned_prefixes: [/app.webmanifest, /start]\n")
	res, err := render(t, live, declWith("/ws", declMatching)) // declMatching has owned_prefixes = []
	if err != nil {
		t.Fatal(err)
	}
	if res.InSync {
		t.Fatal("explicit [] against live owned routes read as in sync")
	}
	if len(res.Diffs) != 1 || !strings.Contains(res.Diffs[0], "clears every owned prefix") {
		t.Fatalf("diffs: %v", res.Diffs)
	}
	if !strings.Contains(res.Block, "owned_prefixes: []\n") {
		t.Fatalf("block does not say owned_prefixes: [] explicitly:\n%s", res.Block)
	}
	if cfg := loadCandidate(t, res.Candidate); len(cfg.StageUI.OwnedPrefixes) != 0 {
		t.Fatalf("candidate still owns %v", cfg.StageUI.OwnedPrefixes)
	}

	// Live with no owned_prefixes key at all against a declared []: both
	// effective sets are empty, so it is in sync and the live bytes are kept
	// (the candidate does not gain an owned_prefixes line).
	bare := liveWith(renderLiveBlock)
	if strings.Contains(renderLiveBlock, "owned_prefixes") {
		t.Fatal("fixture: renderLiveBlock must not set owned_prefixes")
	}
	res, err = render(t, bare, declWith("/ws", declMatching))
	if err != nil || !res.InSync || !bytes.Equal(res.Candidate, []byte(bare)) {
		t.Fatalf("absent vs []: err=%v in_sync=%v diffs=%v", err, res != nil && res.InSync, res.Diffs)
	}

	// Inherited through v3: refused, never compared as "both empty".
	inherited := liveWith(renderLiveBlock) + "v3:\n  stage_ui:\n    owned_prefixes: [/start]\n"
	mustRefuse(t, inherited, declWith("/ws", declMatching), "v3.stage_ui")

	// Omitted owned_prefixes in the declaration against live owned routes is
	// drift too (the declaration is what was decided), and the block omits it.
	omitted := strings.Replace(declWith("/ws", declMatching), "owned_prefixes = []", "", 1)
	res, err = render(t, live, omitted)
	if err != nil || res.InSync || strings.Contains(res.Block, "owned_prefixes") {
		t.Fatalf("omitted owned_prefixes: err=%v in_sync=%v block=%q", err, res != nil && res.InSync, res.Block)
	}
}

// Requirement 4: supervise absent and supervise {} are different and stay
// different (serve_stage_ui.go:221 Present, :254-256 pointer section). The
// kernel treats a present-but-empty block as a config error, so neither side
// may have one: it is refused, never read as "absent". A complete block
// present on one side only is drift, and the candidate keeps it present.
func TestStageUIRender_SuperviseEmptyVsAbsent(t *testing.T) {
	// Premise, at this head: the loader keeps them apart.
	absent := loadCandidate(t, []byte(liveWith(renderLiveBlock)))
	empty := loadCandidate(t, []byte(liveWith(renderLiveBlock+"  supervise: {}\n")))
	if absent.StageUI.Supervise.enabled() || !empty.StageUI.Supervise.enabled() {
		t.Fatalf("premise: absent enabled=%v, {} enabled=%v", absent.StageUI.Supervise.enabled(), empty.StageUI.Supervise.enabled())
	}

	decl := declWith("/ws", declMatching)
	// Live supervise: {} (and `supervise:` null, which a lenient read would
	// see as absent) against a declaration with no supervise: refused.
	mustRefuse(t, liveWith(renderLiveBlock+"  supervise: {}\n"), decl, "supervise")
	mustRefuse(t, liveWith(renderLiveBlock+"  supervise:\n"), decl, "supervise")
	// Declared supervise {} against live absent: refused, not "in sync".
	mustRefuse(t, liveWith(renderLiveBlock), strings.Replace(decl, "owned_prefixes = []", "owned_prefixes = []\n      supervise {}", 1), "supervise")

	// Complete block declared, absent live: drift, rendered present.
	full := strings.Replace(decl, "owned_prefixes = []", `owned_prefixes = []
      supervise {
        cmd      = ["python3", "stage.py"]
        pidfile  = "/run/s.pid"
        log_file = "/run/s.log"
      }`, 1)
	res, err := render(t, liveWith(renderLiveBlock), full)
	if err != nil || res.InSync {
		t.Fatalf("present vs absent: err=%v in_sync=%v", err, res != nil && res.InSync)
	}
	if !strings.Contains(strings.Join(res.Diffs, "\n"), "supervise: live absent -> declared present") {
		t.Fatalf("diffs: %v", res.Diffs)
	}
	if !loadCandidate(t, res.Candidate).StageUI.Supervise.Present {
		t.Fatal("candidate lost the supervise block")
	}
	// And the reverse: present live, absent declared is drift to absent.
	back, err := render(t, string(res.Candidate), decl)
	if err != nil || back.InSync || strings.Contains(back.Block, "supervise") {
		t.Fatalf("absent vs present: err=%v block=%q", err, back.Block)
	}
	if loadCandidate(t, back.Candidate).StageUI.Supervise.enabled() {
		t.Fatal("candidate still supervises")
	}
}

func TestStageUIRender_FailClosedOnMarkersAndDecl(t *testing.T) {
	decl := declWith("/ws", declMatching)
	block := liveWith(renderLiveBlock)
	mustRefuse(t, strings.Replace(block, "# BEGIN stage_ui", "# BEGN stage_ui", 1), decl, "marker")
	mustRefuse(t, strings.Replace(block, "# END stage_ui\n", "", 1), decl, "marker")
	mustRefuse(t, block+"# BEGIN stage_ui again\n", decl, "more than one")
	mustRefuse(t, block+"# END stage_ui again\n", decl, "more than one")
	mustRefuse(t, "# END stage_ui\n# BEGIN stage_ui\n"+renderLiveBlock, decl, "before")
	// stage_ui outside the markers (markers empty, block below them).
	mustRefuse(t, renderLiveHead+renderLiveTail+renderLiveBlock, decl, "outside")
	mustRefuse(t, block+renderLiveBlock, decl, "")

	// Declaration shape.
	mustRefuse(t, block, strings.Replace(decl, `node "node-a"`, `node "node-b"`, 1), "no node")
	mustRefuse(t, block, decl+decl, "declared 2 times")
	two := strings.Replace(decl, `    stage_ui "wsl" {`, `    stage_ui "other" {
      kernel = "wsl"
    }
    stage_ui "wsl" {`, 1)
	mustRefuse(t, block, two, "2 stage_ui blocks")
	none := `node "node-a" {
  environment "wsl" {
    kernel "wsl" { workspace = "/ws" }
  }
}`
	mustRefuse(t, block, none, "0 stage_ui blocks")
	mustRefuse(t, block, strings.Replace(decl, `kernel = "wsl"`, `kernel = "windows"`, 1), "kernel blocks")
	f, _ := nodedecl.Parse([]byte(decl), "d")
	if _, err := renderStageUI([]byte(block), f, "node-a", "/elsewhere"); err == nil || !strings.Contains(err.Error(), "not the workspace") {
		t.Fatalf("other workspace: %v", err)
	}
}

// The CLI writes the candidate on 0 and 3, nothing on 2, and never the live file.
func TestStageUIRender_CLIExitCodesAndWrites(t *testing.T) {
	ws := t.TempDir()
	kdir := filepath.Join(ws, ".cog", "config")
	ndir := filepath.Join(kdir, "node", "nodes")
	if err := os.MkdirAll(ndir, 0o755); err != nil {
		t.Fatal(err)
	}
	kf := filepath.Join(kdir, "kernel.yaml")
	live := []byte(liveWith(renderLiveBlock))
	if err := os.WriteFile(kf, live, 0o644); err != nil {
		t.Fatal(err)
	}
	df := filepath.Join(ndir, "node-a.node.hcl")
	out := filepath.Join(ws, ".cog", "run", "stage-ui-render", "kernel.yaml.candidate")
	run := func(decl string) int {
		if err := os.WriteFile(df, []byte(decl), 0o644); err != nil {
			t.Fatal(err)
		}
		os.Remove(out)
		return runNodeRender([]string{"stage-ui", "--node", "node-a", "--workspace", ws}, "")
	}
	if code := run(declWith(ws, declMatching)); code != stageUIRenderInSync {
		t.Fatalf("in sync: exit %d", code)
	}
	if got, _ := os.ReadFile(out); !bytes.Equal(got, live) {
		t.Fatal("in-sync candidate not byte-identical")
	}
	if code := run(strings.Replace(declWith(ws, declMatching), `"enforce"`, `"shadow"`, 1)); code != stageUIRenderDrift {
		t.Fatalf("drift: exit %d", code)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("drift wrote no candidate: %v", err)
	}
	if code := run(strings.Replace(declWith(ws, declMatching), `"enforce"`, `"enforce"`+"\n bogus = 1", 1)); code != stageUIRenderRefuse {
		t.Fatalf("refusal: exit %d", code)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("refusal wrote a candidate")
	}
	if code := runNodeRender([]string{"stage-ui", "--node", "node-a", "--workspace", ws, "--out", kf}, ""); code != stageUIRenderRefuse {
		t.Fatalf("--out kernel.yaml: exit %d", code)
	}
	if got, _ := os.ReadFile(kf); !bytes.Equal(got, live) {
		t.Fatal("live kernel.yaml was modified")
	}
}

// --out aliasing --decl must be refused on a VALID, DRIFTING declaration (one
// that would otherwise write a candidate and exit 3), and neither kernel.yaml
// nor the declaration may change.
func TestStageUIRender_CLIRefusesOutAliasingDecl(t *testing.T) {
	setup := func(t *testing.T) (ws, kf, df string, live, decl []byte) {
		ws = t.TempDir()
		kdir := filepath.Join(ws, ".cog", "config")
		ndir := filepath.Join(kdir, "node", "nodes")
		if err := os.MkdirAll(ndir, 0o755); err != nil {
			t.Fatal(err)
		}
		kf = filepath.Join(kdir, "kernel.yaml")
		live = []byte(liveWith(renderLiveBlock))
		if err := os.WriteFile(kf, live, 0o644); err != nil {
			t.Fatal(err)
		}
		df = filepath.Join(ndir, "node-a.node.hcl")
		decl = []byte(strings.Replace(declWith(ws, declMatching), `"enforce"`, `"shadow"`, 1))
		if err := os.WriteFile(df, decl, 0o644); err != nil {
			t.Fatal(err)
		}
		// Control: the same input with a distinct --out drifts (exit 3).
		ctl := filepath.Join(t.TempDir(), "candidate")
		if code := runNodeRender([]string{"stage-ui", "--node", "node-a", "--workspace", ws, "--decl", df, "--out", ctl}, ""); code != stageUIRenderDrift {
			t.Fatalf("control: want drift exit %d, got %d", stageUIRenderDrift, code)
		}
		return ws, kf, df, live, decl
	}
	check := func(t *testing.T, code int, kf, df string, live, decl []byte) {
		t.Helper()
		if code != stageUIRenderRefuse {
			t.Fatalf("want refusal exit %d, got %d", stageUIRenderRefuse, code)
		}
		if got, _ := os.ReadFile(kf); !bytes.Equal(got, live) {
			t.Fatal("kernel.yaml was modified")
		}
		if got, _ := os.ReadFile(df); !bytes.Equal(got, decl) {
			t.Fatal("declaration file was modified")
		}
	}

	t.Run("SameAbsolutePath", func(t *testing.T) {
		ws, kf, df, live, decl := setup(t)
		code := runNodeRender([]string{"stage-ui", "--node", "node-a", "--workspace", ws, "--decl", df, "--out", df}, "")
		check(t, code, kf, df, live, decl)
	})

	t.Run("DifferentRelativeSpellings", func(t *testing.T) {
		ws, kf, df, live, decl := setup(t)
		t.Chdir(filepath.Dir(df))
		relDecl := "node-a.node.hcl"
		relOut := filepath.Join("..", "nodes", ".", "node-a.node.hcl")
		if relDecl == relOut {
			t.Fatal("test bug: spellings must differ")
		}
		code := runNodeRender([]string{"stage-ui", "--node", "node-a", "--workspace", ws, "--decl", relDecl, "--out", relOut}, "")
		check(t, code, kf, df, live, decl)
	})

	t.Run("OutIsSymlinkToDecl", func(t *testing.T) {
		ws, kf, df, live, decl := setup(t)
		link := filepath.Join(t.TempDir(), "candidate.link")
		if err := os.Symlink(df, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		code := runNodeRender([]string{"stage-ui", "--node", "node-a", "--workspace", ws, "--decl", df, "--out", link}, "")
		check(t, code, kf, df, live, decl)
		// writeFileAtomic renames over the link rather than through it, so the
		// link surviving as a link is the other half of "nothing was written".
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("--out symlink was replaced (err %v)", err)
		}
	})
}

// A dry run against a real node's files, when they are present (read-only;
// the candidate goes to a temp dir). Skipped unless both env vars are set.
func TestStageUIRender_LiveDryRun(t *testing.T) {
	ws, node := os.Getenv("COGOS_RENDER_LIVE_WS"), os.Getenv("COGOS_RENDER_LIVE_NODE")
	if ws == "" || node == "" {
		t.Skip("set COGOS_RENDER_LIVE_WS=<workspace> and COGOS_RENDER_LIVE_NODE=<node> to dry-run against the live files")
	}
	live, err := os.ReadFile(filepath.Join(ws, ".cog", "config", "kernel.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := nodedecl.Load(filepath.Join(ws, ".cog", "config", "node", "nodes", node+".node.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := renderStageUI(live, f, node, ws)
	if err != nil {
		t.Fatal(err)
	}
	if !res.InSync || !bytes.Equal(res.Candidate, live) {
		t.Fatalf("live drift: %v", res.Diffs)
	}
	after, _ := os.ReadFile(filepath.Join(ws, ".cog", "config", "kernel.yaml"))
	if !bytes.Equal(after, live) {
		t.Fatal("live kernel.yaml changed during the dry run")
	}
}
