package engine

// stage_ui_render.go renders the stage_ui block of kernel.yaml from a node
// declaration (.cog/config/node/nodes/<node>.node.hcl), as a CANDIDATE only.
//
// It is the first consumer of internal/nodedecl, the general declaration
// reader; nothing Stage-specific lives in that package. Seam change #3 of
// rfc-stage-into-the-kernel ("declared, not hand-written"), slice 0.1.
//
// What it does, in this order (validation always comes before comparison):
//
//  1. Reads the declaration: exactly one stage_ui block, a direct child of an
//     environment block under node "<name>", decoded strictly into
//     stageUIDecl (an attribute or block it does not name is refused; no
//     catch-all). Its kernel = "<k>" must name a kernel block in the same
//     environment whose workspace is the workspace being rendered.
//  2. Reads the live kernel.yaml strictly: exactly one "# BEGIN stage_ui" and
//     one "# END stage_ui" line; the whole file must decode (LoadConfig,
//     config.go:437-445, silently ignores the WHOLE file on any decode error,
//     so a file it would ignore is refused here, never compared); no
//     v3.stage_ui (LoadConfig overlays v3 on the root, so a v3 block would
//     make the root block this renderer owns not the effective one); the one
//     top-level stage_ui key lies between the markers, is the only thing
//     there, and holds only known keys with plain string / string-list
//     values (no null, no "", no non-string scalars, no anchors).
//  3. Validates both sections' values the way the listener would
//     (loopback addr, upstream URL, owned prefixes, mode names, a supervise
//     block complete enough to start), refusing anything incomplete.
//  4. Only then compares the EFFECTIVE config each side produces, through the
//     same overlay LoadConfig uses (applyKernelSection on root, then v3).
//     In sync: the candidate is the live file, byte for byte. Drift: the
//     candidate is the live file with only the text between the markers
//     replaced by the declared block.
//  5. Verifies the candidate by loading it with the real LoadConfig in a
//     scratch workspace: its stage_ui must equal what was declared, and every
//     byte outside the markers must equal the live file.
//
// Presence is kept, never collapsed: supervise absent (nil) and supervise {}
// stay different (serve_stage_ui.go:221, 254-256); owned_prefixes = [] renders
// as an explicit `owned_prefixes: []`. Values the overlay cannot express are
// refused rather than rendered into something that means otherwise:
// static_prefixes = [] (an empty list falls back to the default) and any
// explicit "" (an empty string means "unset" to applyStageUISection).
//
// Out of scope here: applying. There is no --apply; the candidate is never
// copied over kernel.yaml by this code. Rollback of any later, manual apply
// does not depend on this code: `cp -p kernel.yaml kernel.yaml.bak-<ts>`
// before, `cp -p` the backup back to revert.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/myrgic/cogos/internal/nodedecl"
	"gopkg.in/yaml.v3"
)

// stageUIRenderRefusal is a refusal: the renderer writes nothing.
type stageUIRenderRefusal struct{ msg string }

func (e *stageUIRenderRefusal) Error() string { return e.msg }

func refuse(format string, a ...any) error {
	return &stageUIRenderRefusal{msg: fmt.Sprintf(format, a...)}
}

// stageUIDecl is the declaration's stage_ui block. Every attribute and block
// the kernel acts on maps 1:1 to stageUISection (serve_stage_ui.go:238-263);
// the rest is declaration-only metadata, named here so the decode stays
// strict, and never rendered.
type stageUIDecl struct {
	// Kernel-facing: rendered into kernel.yaml stage_ui.
	Addr           string                `hcl:"addr,optional"`
	Upstream       string                `hcl:"upstream,optional"`
	StaticDir      string                `hcl:"static_dir,optional"`
	StaticPrefixes []string              `hcl:"static_prefixes,optional"`
	OwnedPrefixes  []string              `hcl:"owned_prefixes,optional"`
	PublicHost     string                `hcl:"public_host,optional"`
	Keys           string                `hcl:"keys,optional"`
	LocalAuth      string                `hcl:"local_auth,optional"`
	LocalActor     string                `hcl:"local_actor,optional"`
	ConnectorAuth  string                `hcl:"connector_auth,optional"`
	ConnectorActor string                `hcl:"connector_actor,optional"`
	Supervise      *stageUISuperviseDecl `hcl:"supervise,block"`

	// Declaration metadata: not rendered.
	State           string                   `hcl:"state,optional"`
	Kernel          string                   `hcl:"kernel"`
	Tunnel          *stageUITunnelDecl       `hcl:"tunnel,block"`
	UpstreamService []stageUIUpstreamSvcDecl `hcl:"upstream_service,block"`
	Restarters      *stageUIRestartersDecl   `hcl:"restarters,block"`
}

type stageUISuperviseDecl struct {
	Cmd       []string `hcl:"cmd,optional"`
	Cwd       string   `hcl:"cwd,optional"`
	EnvFile   string   `hcl:"env_file,optional"`
	HealthURL string   `hcl:"health_url,optional"`
	PidFile   string   `hcl:"pidfile,optional"`
	LogFile   string   `hcl:"log_file,optional"`
}

type stageUITunnelDecl struct {
	Hostname  string `hcl:"hostname,optional"`
	Target    string `hcl:"target,optional"`
	ManagedBy string `hcl:"managed_by,optional"`
}

type stageUIUpstreamSvcDecl struct {
	Name    string `hcl:"name,label"`
	Port    int    `hcl:"port,optional"`
	Bind    string `hcl:"bind,optional"`
	Workdir string `hcl:"workdir,optional"`
	Fate    string `hcl:"fate,optional"`
}

type stageUIRestartersDecl struct {
	Observed             []string `hcl:"observed,optional"`
	KernelSuperviseBlock string   `hcl:"kernel_supervise_block,optional"`
	Decision             string   `hcl:"decision,optional"`
}

// kernelDeclRef is the part of a kernel block the renderer checks.
type kernelDeclRef struct {
	Workspace string `hcl:"workspace,optional"`
}

// toSection converts the declaration into the engine's own section type,
// keeping presence: a nil Supervise stays nil, an empty one stays non-nil,
// and an explicit empty owned_prefixes stays a non-nil empty slice.
func (d *stageUIDecl) toSection() *stageUISection {
	s := &stageUISection{
		Addr:           d.Addr,
		Upstream:       d.Upstream,
		StaticDir:      d.StaticDir,
		StaticPrefixes: d.StaticPrefixes,
		OwnedPrefixes:  d.OwnedPrefixes,
		PublicHost:     d.PublicHost,
		Keys:           d.Keys,
		LocalAuth:      d.LocalAuth,
		LocalActor:     d.LocalActor,
		ConnectorAuth:  d.ConnectorAuth,
		ConnectorActor: d.ConnectorActor,
	}
	if sp := d.Supervise; sp != nil {
		s.Supervise = &stageUISupervisorSection{
			Cmd:       sp.Cmd,
			Cwd:       sp.Cwd,
			EnvFile:   sp.EnvFile,
			HealthURL: sp.HealthURL,
			PidFile:   sp.PidFile,
			LogFile:   sp.LogFile,
		}
	}
	return s
}

// stageUIRenderResult is a successful render (in sync or drift).
type stageUIRenderResult struct {
	Candidate []byte
	InSync    bool
	Diffs     []string // field-level differences, live -> declared
	BaseSHA12 string   // first 12 hex of sha256(live kernel.yaml)
	Block     string   // the declared block text (between the markers) on drift
}

const (
	stageUIBeginMarker = "# BEGIN stage_ui"
	stageUIEndMarker   = "# END stage_ui"
)

// renderStageUI is the whole render, pure except for the LoadConfig check in
// a scratch directory. An error is a refusal (*stageUIRenderRefusal) or an
// I/O failure; either way nothing is to be written.
func renderStageUI(live []byte, decl *nodedecl.File, node, workspace string) (*stageUIRenderResult, error) {
	// 1. The declaration, strictly.
	declSec, err := readStageUIDecl(decl, node, workspace)
	if err != nil {
		return nil, err
	}
	if err := validateStageUISection(declSec, "declaration"); err != nil {
		return nil, err
	}

	// 2. The live file, strictly.
	lv, err := readLiveStageUI(live)
	if err != nil {
		return nil, err
	}
	if lv.root.StageUI != nil {
		if err := validateStageUISection(lv.root.StageUI, "kernel.yaml"); err != nil {
			return nil, err
		}
	}

	// 3. Compare the effective config, both sides through LoadConfig's overlay.
	liveEff := effectiveStageUI(lv.root)
	declEff := effectiveStageUIOf(declSec)
	res := &stageUIRenderResult{BaseSHA12: sha12(live)}
	if reflect.DeepEqual(liveEff, declEff) {
		res.InSync = true
		res.Candidate = append([]byte(nil), live...)
	} else {
		res.Diffs = diffStageUI(liveEff, declEff)
		block, err := renderStageUIBlock(declSec)
		if err != nil {
			return nil, err
		}
		res.Block = block
		var buf bytes.Buffer
		buf.Write(live[:lv.innerStart])
		buf.WriteString(block)
		buf.Write(live[lv.innerEnd:])
		res.Candidate = buf.Bytes()
	}

	// 4. Verify the candidate with the real loader.
	if err := verifyStageUICandidate(live, res.Candidate, lv, declEff); err != nil {
		return nil, err
	}
	return res, nil
}

func sha12(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])[:12]
}

// readStageUIDecl finds and strictly decodes the node's one stage_ui block.
func readStageUIDecl(f *nodedecl.File, node, workspace string) (*stageUISection, error) {
	n, err := f.Node(node)
	if err != nil {
		return nil, refuse("declaration: %v", err)
	}
	all := n.Find("stage_ui")
	type hit struct{ env, s *nodedecl.Block }
	var hits []hit
	for _, env := range n.Blocks("environment") {
		for _, s := range env.Blocks("stage_ui") {
			hits = append(hits, hit{env, s})
		}
	}
	if len(all) != len(hits) {
		return nil, refuse("declaration: node %q has a stage_ui block outside an environment block (%d found, %d under environments)", node, len(all), len(hits))
	}
	if len(hits) != 1 {
		return nil, refuse("declaration: node %q has %d stage_ui blocks; want exactly 1", node, len(hits))
	}
	env, blk := hits[0].env, hits[0].s
	if err := refuseEmptyStrings(blk); err != nil {
		return nil, err
	}
	var d stageUIDecl
	if err := blk.Decode(&d); err != nil {
		return nil, refuse("declaration: %v", err)
	}
	if sp := blk.Blocks("supervise"); len(sp) == 1 {
		if err := refuseEmptyStrings(sp[0]); err != nil {
			return nil, err
		}
	}

	// The stage_ui block must belong to the kernel whose kernel.yaml this is.
	var kernels []*nodedecl.Block
	for _, k := range env.Blocks("kernel") {
		if len(k.Labels) == 1 && k.Labels[0] == d.Kernel {
			kernels = append(kernels, k)
		}
	}
	if len(kernels) != 1 {
		return nil, refuse("declaration: stage_ui kernel = %q names %d kernel blocks in environment %q; want exactly 1", d.Kernel, len(kernels), strings.Join(env.Labels, " "))
	}
	ws, ok, err := kernels[0].Attr("workspace")
	if err != nil {
		return nil, refuse("declaration: kernel %q workspace: %v", d.Kernel, err)
	}
	if !ok || ws.Type().FriendlyName() != "string" {
		return nil, refuse("declaration: kernel %q has no string workspace; cannot tell which kernel.yaml it declares", d.Kernel)
	}
	if !samePath(ws.AsString(), workspace) {
		return nil, refuse("declaration: kernel %q workspace is %q, not the workspace being rendered (%q)", d.Kernel, ws.AsString(), workspace)
	}
	return d.toSection(), nil
}

// refuseEmptyStrings refuses an attribute written as "": the overlay reads ""
// as "unset", so rendering it would not say what the declaration says.
func refuseEmptyStrings(b *nodedecl.Block) error {
	for _, name := range b.AttrNames() {
		v, _, err := b.Attr(name)
		if err != nil {
			return refuse("declaration: %s.%s: %v", b.Type, name, err)
		}
		if v.IsKnown() && !v.IsNull() && v.Type().FriendlyName() == "string" && v.AsString() == "" {
			return refuse(`declaration: %s.%s = "": an empty string means unset; omit the attribute instead`, b.Type, name)
		}
	}
	return nil
}

func samePath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ra, ea := filepath.EvalSymlinks(ca)
	rb, eb := filepath.EvalSymlinks(cb)
	return ea == nil && eb == nil && ra == rb
}

// liveStageUI is what the strict read of kernel.yaml found.
type liveStageUI struct {
	kc                   kernelConfig
	root                 kernelConfigSection
	beginLine, endLine   int // 0-based line indexes of the markers
	innerStart, innerEnd int // byte range strictly between the marker lines
}

func readLiveStageUI(live []byte) (*liveStageUI, error) {
	lv := &liveStageUI{beginLine: -1, endLine: -1}

	// Markers: exactly one of each, BEGIN before END, located by line.
	off := 0
	lines := bytes.SplitAfter(live, []byte("\n"))
	for i, ln := range lines {
		t := strings.TrimRight(string(ln), "\r\n")
		switch {
		case strings.HasPrefix(t, stageUIBeginMarker):
			if lv.beginLine >= 0 {
				return nil, refuse("kernel.yaml: more than one %q line (lines %d and %d)", stageUIBeginMarker, lv.beginLine+1, i+1)
			}
			lv.beginLine, lv.innerStart = i, off+len(ln)
		case strings.HasPrefix(t, stageUIEndMarker):
			if lv.endLine >= 0 {
				return nil, refuse("kernel.yaml: more than one %q line (lines %d and %d)", stageUIEndMarker, lv.endLine+1, i+1)
			}
			lv.endLine, lv.innerEnd = i, off
		}
		off += len(ln)
	}
	if lv.beginLine < 0 || lv.endLine < 0 {
		return nil, refuse("kernel.yaml: missing %q / %q marker lines", stageUIBeginMarker, stageUIEndMarker)
	}
	if lv.endLine < lv.beginLine {
		return nil, refuse("kernel.yaml: %q (line %d) comes before %q (line %d)", stageUIEndMarker, lv.endLine+1, stageUIBeginMarker, lv.beginLine+1)
	}

	// The whole file must decode: LoadConfig drops ALL of it on any error.
	if err := yaml.Unmarshal(live, &lv.kc); err != nil {
		return nil, refuse("kernel.yaml does not decode, so the kernel ignores the whole file (config.go LoadConfig): %v", err)
	}
	if lv.kc.V3.StageUI != nil {
		return nil, refuse("kernel.yaml has v3.stage_ui; LoadConfig overlays it on the root block, so the root block this renderer owns is not the effective one")
	}
	lv.root = lv.kc.kernelConfigSection

	// The one top-level stage_ui key lies between the markers.
	var doc yaml.Node
	if err := yaml.Unmarshal(live, &doc); err != nil {
		return nil, refuse("kernel.yaml: %v", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, refuse("kernel.yaml: top level is not a mapping")
	}
	top := doc.Content[0]
	var stageKeys []*yaml.Node
	for i := 0; i+1 < len(top.Content); i += 2 {
		if top.Content[i].Value == "stage_ui" {
			stageKeys = append(stageKeys, top.Content[i])
		}
	}
	if len(stageKeys) > 1 {
		return nil, refuse("kernel.yaml: %d top-level stage_ui keys", len(stageKeys))
	}
	for _, k := range stageKeys {
		if l := k.Line - 1; l <= lv.beginLine || l >= lv.endLine {
			return nil, refuse("kernel.yaml: stage_ui (line %d) is outside the %q..%q markers (lines %d-%d)", k.Line, stageUIBeginMarker, stageUIEndMarker, lv.beginLine+1, lv.endLine+1)
		}
	}

	// Between the markers: nothing but the stage_ui block, strictly decoded.
	inner := live[lv.innerStart:lv.innerEnd]
	var innerDoc yaml.Node
	if err := yaml.Unmarshal(inner, &innerDoc); err != nil {
		return nil, refuse("kernel.yaml: the text between the stage_ui markers does not decode on its own: %v", err)
	}
	if len(innerDoc.Content) == 0 {
		if len(stageKeys) != 0 {
			return nil, refuse("kernel.yaml: stage_ui found but not between the markers")
		}
		return lv, nil // empty markers: no live block
	}
	m := innerDoc.Content[0]
	if m.Kind != yaml.MappingNode || len(m.Content) != 2 || m.Content[0].Value != "stage_ui" {
		return nil, refuse("kernel.yaml: the text between the stage_ui markers must be exactly one stage_ui: mapping")
	}
	if err := checkStageUIYAML(m.Content[1]); err != nil {
		return nil, err
	}
	var strict struct {
		StageUI *stageUISection `yaml:"stage_ui"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(inner))
	dec.KnownFields(true)
	if err := dec.Decode(&strict); err != nil {
		return nil, refuse("kernel.yaml stage_ui: %v", err)
	}
	if !reflect.DeepEqual(strict.StageUI, lv.root.StageUI) {
		return nil, refuse("kernel.yaml: the stage_ui block between the markers is not the one the whole file decodes to")
	}
	return lv, nil
}

var (
	stageUIStringKeys = map[string]bool{
		"addr": true, "upstream": true, "static_dir": true, "public_host": true, "keys": true,
		"local_auth": true, "local_actor": true, "connector_auth": true, "connector_actor": true,
	}
	stageUIListKeys      = map[string]bool{"static_prefixes": true, "owned_prefixes": true}
	stageUISuperStrKeys  = map[string]bool{"cwd": true, "env_file": true, "health_url": true, "pidfile": true, "log_file": true}
	stageUISuperListKeys = map[string]bool{"cmd": true}
)

// checkStageUIYAML refuses YAML a lenient decode would accept with a meaning
// the file did not plainly say: null (`supervise:` would read as absent),
// non-string scalars, empty strings, anchors and aliases, unknown keys.
func checkStageUIYAML(n *yaml.Node) error {
	return checkYAMLMapping(n, "stage_ui", stageUIStringKeys, stageUIListKeys, map[string]bool{"supervise": true})
}

func checkYAMLMapping(n *yaml.Node, where string, strs, lists, maps map[string]bool) error {
	if n.Kind != yaml.MappingNode || n.Anchor != "" || n.Tag != "!!map" {
		return refuse("kernel.yaml %s: want a plain mapping (got %s)", where, yamlKindName(n))
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		key := where + "." + k.Value
		if seen[k.Value] {
			return refuse("kernel.yaml %s: duplicate key", key)
		}
		seen[k.Value] = true
		if v.Kind == yaml.AliasNode || v.Anchor != "" {
			return refuse("kernel.yaml %s: anchors and aliases are not allowed here", key)
		}
		switch {
		case strs[k.Value]:
			if err := plainString(v, key); err != nil {
				return err
			}
		case lists[k.Value]:
			if v.Kind != yaml.SequenceNode || v.Tag != "!!seq" {
				return refuse("kernel.yaml %s: want a list of strings (got %s)", key, yamlKindName(v))
			}
			for j, e := range v.Content {
				if e.Kind == yaml.AliasNode || e.Anchor != "" {
					return refuse("kernel.yaml %s[%d]: anchors and aliases are not allowed here", key, j)
				}
				if err := plainString(e, fmt.Sprintf("%s[%d]", key, j)); err != nil {
					return err
				}
			}
		case maps[k.Value]:
			if err := checkYAMLMapping(v, key, stageUISuperStrKeys, stageUISuperListKeys, nil); err != nil {
				return err
			}
		default:
			return refuse("kernel.yaml %s: unknown key", key)
		}
	}
	return nil
}

func plainString(v *yaml.Node, key string) error {
	if v.Kind != yaml.ScalarNode || v.Tag != "!!str" {
		return refuse("kernel.yaml %s: want a string (got %s)", key, yamlKindName(v))
	}
	if v.Value == "" {
		return refuse(`kernel.yaml %s: "" means unset; omit the key instead`, key)
	}
	return nil
}

func yamlKindName(n *yaml.Node) string {
	switch n.Kind {
	case yaml.ScalarNode:
		return "scalar " + n.Tag
	case yaml.MappingNode:
		return "mapping"
	case yaml.SequenceNode:
		return "list"
	case yaml.AliasNode:
		return "alias"
	}
	return "node"
}

// validateStageUISection checks values the way the listener and supervisor
// would, failing closed where they would only log and degrade.
func validateStageUISection(s *stageUISection, where string) error {
	if s.Addr != "" {
		if err := validateStageUIAddr(s.Addr); err != nil {
			return refuse("%s: %v", where, err)
		}
	}
	if s.Upstream != "" && !isStageUIUpstreamNone(s.Upstream) {
		u, err := url.Parse(s.Upstream)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return refuse("%s: stage_ui.upstream %q: want scheme://host:port", where, s.Upstream)
		}
	}
	if s.StaticPrefixes != nil && len(s.StaticPrefixes) == 0 {
		return refuse("%s: stage_ui.static_prefixes is empty; an empty list falls back to the default %v, so it cannot mean none; omit it or list prefixes", where, DefaultStageUIStaticPrefixes)
	}
	for i, p := range s.StaticPrefixes {
		if !strings.HasPrefix(p, "/") {
			return refuse("%s: stage_ui.static_prefixes[%d] %q: must start with /", where, i, p)
		}
	}
	if err := validateStageUIOwnedPrefixes(s.OwnedPrefixes); err != nil {
		return refuse("%s: %v", where, err)
	}
	if _, ok := normalizeStageUIKeysMode(s.Keys); !ok {
		return refuse("%s: stage_ui.keys %q: want off, shadow or enforce", where, s.Keys)
	}
	if _, ok := normalizeStageUILocalAuthMode(s.LocalAuth); !ok {
		return refuse("%s: stage_ui.local_auth %q: want off or enforce", where, s.LocalAuth)
	}
	if _, ok := normalizeStageUIConnectorAuthMode(s.ConnectorAuth); !ok {
		return refuse("%s: stage_ui.connector_auth %q: want off, shadow or enforce", where, s.ConnectorAuth)
	}
	if s.Supervise != nil && isStageUIUpstreamNone(s.Upstream) {
		return refuse("%s: stage_ui.supervise is not allowed with upstream: %s (there is no upstream to keep alive)", where, StageUIUpstreamNone)
	}
	if sp := s.Supervise; sp != nil {
		// Present: it must be startable (newStageUISupervisor's checks, without
		// reading env_file). An empty or partial block is a config error to the
		// kernel, never "no block".
		if len(sp.Cmd) == 0 || strings.TrimSpace(sp.Cmd[0]) == "" {
			return refuse("%s: stage_ui.supervise is present but has no cmd (a present block is not the same as no block)", where)
		}
		if sp.PidFile == "" || sp.LogFile == "" {
			return refuse("%s: stage_ui.supervise needs pidfile and log_file", where)
		}
	}
	return nil
}

// effectiveStageUI is LoadConfig's result for stage_ui from a decoded file.
func effectiveStageUI(root kernelConfigSection) StageUIConfig {
	cfg := &Config{}
	applyStageUISection(cfg, root.StageUI)
	return cfg.StageUI
}

func effectiveStageUIOf(s *stageUISection) StageUIConfig {
	cfg := &Config{}
	applyStageUISection(cfg, s)
	return cfg.StageUI
}

// diffStageUI lists the fields that differ, live -> declared.
func diffStageUI(live, decl StageUIConfig) []string {
	var out []string
	add := func(name string, a, b any) {
		if !reflect.DeepEqual(a, b) {
			out = append(out, fmt.Sprintf("%s: live %s -> declared %s", name, show(a), show(b)))
		}
	}
	add("addr", live.Addr, decl.Addr)
	add("upstream", live.Upstream, decl.Upstream)
	add("static_dir", live.StaticDir, decl.StaticDir)
	add("static_prefixes", live.StaticPrefixes, decl.StaticPrefixes)
	if !reflect.DeepEqual(live.OwnedPrefixes, decl.OwnedPrefixes) {
		note := ""
		if len(decl.OwnedPrefixes) == 0 {
			note = " (clears every owned prefix: those routes proxy to the upstream again)"
		}
		out = append(out, fmt.Sprintf("owned_prefixes: live %s -> declared %s%s", show(live.OwnedPrefixes), show(decl.OwnedPrefixes), note))
	}
	add("public_host", live.PublicHost, decl.PublicHost)
	add("keys", live.Keys, decl.Keys)
	add("local_auth", live.LocalAuth, decl.LocalAuth)
	add("local_actor", live.LocalActor, decl.LocalActor)
	add("connector_auth", live.ConnectorAuth, decl.ConnectorAuth)
	add("connector_actor", live.ConnectorActor, decl.ConnectorActor)
	if live.Supervise.Present != decl.Supervise.Present {
		out = append(out, fmt.Sprintf("supervise: live %s -> declared %s", presentWord(live.Supervise.Present), presentWord(decl.Supervise.Present)))
	}
	add("supervise.cmd", live.Supervise.Cmd, decl.Supervise.Cmd)
	add("supervise.cwd", live.Supervise.Cwd, decl.Supervise.Cwd)
	add("supervise.env_file", live.Supervise.EnvFile, decl.Supervise.EnvFile)
	add("supervise.health_url", live.Supervise.HealthURL, decl.Supervise.HealthURL)
	add("supervise.pidfile", live.Supervise.PidFile, decl.Supervise.PidFile)
	add("supervise.log_file", live.Supervise.LogFile, decl.Supervise.LogFile)
	return out
}

func presentWord(p bool) string {
	if p {
		return "present"
	}
	return "absent"
}

func show(v any) string {
	switch x := v.(type) {
	case string:
		if x == "" {
			return "(unset)"
		}
		return fmt.Sprintf("%q", x)
	case []string:
		if len(x) == 0 {
			return "[]"
		}
		return fmt.Sprintf("%q", x)
	}
	return fmt.Sprint(v)
}

// renderStageUIBlock is the declared block as kernel.yaml text, keys in
// stageUISection order, absent fields omitted, presence kept.
func renderStageUIBlock(s *stageUISection) (string, error) {
	str := func(k, v string) []*yaml.Node {
		return []*yaml.Node{{Kind: yaml.ScalarNode, Value: k}, {Kind: yaml.ScalarNode, Tag: "!!str", Value: v}}
	}
	list := func(k string, v []string) []*yaml.Node {
		seq := &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
		for _, e := range v {
			seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: e})
		}
		return []*yaml.Node{{Kind: yaml.ScalarNode, Value: k}, seq}
	}
	body := &yaml.Node{Kind: yaml.MappingNode}
	addS := func(k, v string) {
		if v != "" {
			body.Content = append(body.Content, str(k, v)...)
		}
	}
	addL := func(k string, v []string) {
		if v != nil {
			body.Content = append(body.Content, list(k, v)...)
		}
	}
	addS("addr", s.Addr)
	addS("upstream", s.Upstream)
	addS("static_dir", s.StaticDir)
	addL("static_prefixes", s.StaticPrefixes)
	addL("owned_prefixes", s.OwnedPrefixes)
	addS("public_host", s.PublicHost)
	addS("keys", s.Keys)
	addS("local_auth", s.LocalAuth)
	addS("local_actor", s.LocalActor)
	addS("connector_auth", s.ConnectorAuth)
	addS("connector_actor", s.ConnectorActor)
	if sp := s.Supervise; sp != nil {
		sm := &yaml.Node{Kind: yaml.MappingNode}
		if sp.Cmd != nil {
			sm.Content = append(sm.Content, list("cmd", sp.Cmd)...)
		}
		for _, kv := range [][2]string{{"cwd", sp.Cwd}, {"env_file", sp.EnvFile}, {"health_url", sp.HealthURL}, {"pidfile", sp.PidFile}, {"log_file", sp.LogFile}} {
			if kv[1] != "" {
				sm.Content = append(sm.Content, str(kv[0], kv[1])...)
			}
		}
		body.Content = append(body.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "supervise"}, sm)
	}
	if len(body.Content) == 0 {
		body.Style = yaml.FlowStyle // stage_ui: {}
	}
	doc := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Value: "stage_ui"}, body}}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return "", fmt.Errorf("render stage_ui: %w", err)
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("render stage_ui: %w", err)
	}
	return buf.String(), nil
}

// verifyStageUICandidate re-reads the candidate strictly and through the real
// LoadConfig, and checks every byte outside the markers is the live file's.
func verifyStageUICandidate(live, cand []byte, lv *liveStageUI, declEff StageUIConfig) error {
	if !bytes.Equal(cand[:lv.innerStart], live[:lv.innerStart]) ||
		!bytes.HasSuffix(cand, live[lv.innerEnd:]) {
		return refuse("internal: candidate changed bytes outside the stage_ui markers")
	}
	clv, err := readLiveStageUI(cand)
	if err != nil {
		return refuse("candidate does not read back: %v", err)
	}
	if got := effectiveStageUI(clv.root); !reflect.DeepEqual(got, declEff) {
		return refuse("candidate's effective stage_ui is not the declared one (the overlay cannot express it): %v", diffStageUI(got, declEff))
	}
	dir, err := os.MkdirTemp("", "stage-ui-render-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Join(dir, ".cog", "config"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ".cog", "config", "kernel.yaml"), cand, 0o600); err != nil {
		return err
	}
	cfg, err := LoadConfig(dir, 0)
	if err != nil {
		return refuse("LoadConfig on the candidate: %v", err)
	}
	if !reflect.DeepEqual(cfg.StageUI, declEff) {
		return refuse("LoadConfig reads the candidate's stage_ui differently from the declaration: %v", diffStageUI(cfg.StageUI, declEff))
	}
	return nil
}

// ── CLI: cogos node render stage-ui ─────────────────────────────────────────

// Exit codes of `cogos node render stage-ui`.
const (
	stageUIRenderInSync = 0
	stageUIRenderRefuse = 2
	stageUIRenderDrift  = 3
)

func printNodeRenderHelp() {
	fmt.Fprintln(os.Stderr, `cogos node render stage-ui --node NAME [--workspace DIR] [--decl FILE] [--out FILE]

Renders kernel.yaml's stage_ui block (the "# BEGIN stage_ui".."# END stage_ui"
lines) from the node declaration, as a CANDIDATE. Never writes kernel.yaml.

  --node       node name: node "<name>" in the declaration (required)
  --decl       declaration (default <ws>/.cog/config/node/nodes/<node>.node.hcl)
  --out        candidate (default <ws>/.cog/run/stage-ui-render/kernel.yaml.candidate)

Exit 0: in sync, candidate is byte-identical to kernel.yaml.
Exit 3: drift, candidate differs only between the markers; differences printed.
Exit 2: refused (unknown field, missing/duplicate markers, v3.stage_ui,
        undecodable file, ambiguous value...); nothing is written.

There is no apply step in this command. Applying is a manual cp after review;
roll back with the cp -p backup taken before it, independent of this code.`)
}

// runNodeRender is `cogos node render <what>`; it returns the exit code.
func runNodeRender(args []string, workspace string) int {
	if len(args) == 0 || args[0] != "stage-ui" {
		printNodeRenderHelp()
		return stageUIRenderRefuse
	}
	fs := flag.NewFlagSet("node render stage-ui", flag.ContinueOnError)
	node := fs.String("node", "", "node name")
	decl := fs.String("decl", "", "declaration file")
	out := fs.String("out", "", "candidate file")
	wsFlag := fs.String("workspace", workspace, "workspace root")
	if err := fs.Parse(args[1:]); err != nil {
		return stageUIRenderRefuse
	}
	if *node == "" {
		fmt.Fprintln(os.Stderr, "refused: --node is required")
		return stageUIRenderRefuse
	}
	ws, err := resolveManifestWorkspace(*wsFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "refused: %v\n", err)
		return stageUIRenderRefuse
	}
	if abs, err := filepath.Abs(ws); err == nil {
		ws = abs
	}
	if *decl == "" {
		*decl = filepath.Join(ws, ".cog", "config", "node", "nodes", *node+".node.hcl")
	}
	if *out == "" {
		*out = filepath.Join(ws, ".cog", "run", "stage-ui-render", "kernel.yaml.candidate")
	}
	// Normalize both paths to absolute, whether defaulted or caller-supplied,
	// so the collision checks below compare like with like.
	for _, p := range []*string{decl, out} {
		abs, err := filepath.Abs(*p)
		if err != nil {
			fmt.Fprintf(os.Stderr, "refused: %v\n", err)
			return stageUIRenderRefuse
		}
		*p = abs
	}
	kf := filepath.Join(ws, ".cog", "config", "kernel.yaml")
	if samePath(*out, kf) {
		fmt.Fprintln(os.Stderr, "refused: --out is kernel.yaml itself; this command never writes the live file")
		return stageUIRenderRefuse
	}
	if samePath(*out, *decl) {
		fmt.Fprintln(os.Stderr, "refused: --out is the declaration file itself; this command never writes input files")
		return stageUIRenderRefuse
	}

	live, err := os.ReadFile(kf)
	if err != nil {
		fmt.Fprintf(os.Stderr, "refused: %v\n", err)
		return stageUIRenderRefuse
	}
	f, err := nodedecl.Load(*decl)
	if err != nil {
		fmt.Fprintf(os.Stderr, "refused: declaration: %v\n", err)
		return stageUIRenderRefuse
	}
	res, err := renderStageUI(live, f, *node, ws)
	if err != nil {
		var r *stageUIRenderRefusal
		if errors.As(err, &r) {
			fmt.Fprintf(os.Stderr, "refused: %v\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "refused (error): %v\n", err)
		}
		return stageUIRenderRefuse
	}
	if err := writeFileAtomic(*out, res.Candidate); err != nil {
		fmt.Fprintf(os.Stderr, "refused: write candidate: %v\n", err)
		return stageUIRenderRefuse
	}
	fmt.Printf("live:      %s (sha256 %s)\n", kf, res.BaseSHA12)
	fmt.Printf("decl:      %s (node %q)\n", *decl, *node)
	fmt.Printf("candidate: %s (sha256 %s)\n", *out, sha12(res.Candidate))
	if res.InSync {
		fmt.Println("in sync: candidate is byte-identical to kernel.yaml")
		return stageUIRenderInSync
	}
	fmt.Println("DRIFT: kernel.yaml stage_ui differs from the declaration:")
	for _, d := range res.Diffs {
		fmt.Println("  " + d)
	}
	fmt.Println("declared block (replaces the text between the markers in the candidate):")
	fmt.Print(res.Block)
	return stageUIRenderDrift
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".candidate-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
