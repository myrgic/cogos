// Package plugin is the user-configured plugin layer of CogOS: a plugin is a
// driver for one kind of external system (a Bitwarden-protocol vault, Home
// Assistant, …), and a provider is one configured instance of a plugin,
// declared by its owner inside a namespace.
//
// # Namespaces
//
// Every provider lives in exactly one scope, owned by one principal
// (ADR-074 nested sovereignty, plus the user scope inside a constellation):
//
//	constellation/<name>/<instance>   shared by every node and user of the constellation
//	node/<node>/<instance>            belongs to one node (e.g. its system vault)
//	user/<user>/<instance>            belongs to one person; Cog acts for them, never as them
//
// The three-segment string is the provider's ID everywhere: in tool
// arguments, in cog:secret references (?provider=user/chaz/vault), and in
// audit lines. The reconcile registry, which forbids ':' and allows two
// segments, sees it as "<kind>/<scope>.<owner>.<instance>".
//
// # Declarations
//
// A provider is declared by a YAML file under the owning scope's directory:
//
//	.cog/config/providers/<scope>/<owner>/<instance>.yaml
//
//	plugin: bitwarden          # which plugin drives it
//	served_from: eclipse       # node that runs it; "" = every node may serve it
//	config: { … }              # plugin-specific; secrets never inline
//
// The directory encodes the namespace, so moving a file between scopes is the
// only way to change who owns a provider; the file cannot claim a different
// owner than where it sits.
//
// # Serving
//
// The kernel on every node loads every declaration (the workspace is shared
// across the constellation), opens the ones it serves, registers each as an
// observe-only reconcile provider so it shows up in health and proprioception,
// and lets each plugin register its tools once. A provider served from another
// node is listed with served_from so callers can see where it lives; routing a
// call to a remote node is not done here.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/pkg/substrate/reconcile"
	"gopkg.in/yaml.v3"
)

// Scope is a namespace level.
type Scope string

// Scopes, widest first.
const (
	ScopeConstellation Scope = "constellation"
	ScopeNode          Scope = "node"
	ScopeUser          Scope = "user"
)

var scopes = map[Scope]bool{ScopeConstellation: true, ScopeNode: true, ScopeUser: true}

// No "." in a segment: ReconcileKey joins segments with ".", so a dot would
// let user/a.b/c and user/a/b.c collide.
var segRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ID names one provider: scope, owner and instance name.
type ID struct {
	Scope    Scope
	Owner    string
	Instance string
}

// String is the canonical "<scope>/<owner>/<instance>" form.
func (id ID) String() string { return string(id.Scope) + "/" + id.Owner + "/" + id.Instance }

// ReconcileKey is the reconcile registry key for a provider of a kind.
func (id ID) ReconcileKey(kind string) string {
	return kind + "/" + string(id.Scope) + "." + id.Owner + "." + id.Instance
}

// ParseID parses "<scope>/<owner>/<instance>".
func ParseID(s string) (ID, error) {
	parts := strings.Split(strings.TrimSpace(s), "/")
	if len(parts) != 3 {
		return ID{}, fmt.Errorf("provider id %q must be <scope>/<owner>/<instance>", s)
	}
	id := ID{Scope: Scope(parts[0]), Owner: parts[1], Instance: parts[2]}
	return id, id.Validate()
}

// Validate checks every segment.
func (id ID) Validate() error {
	if !scopes[id.Scope] {
		return fmt.Errorf("scope %q is not constellation, node or user", id.Scope)
	}
	for _, s := range []string{id.Owner, id.Instance} {
		if !segRE.MatchString(s) {
			return fmt.Errorf("%q is not a valid owner or instance name (lowercase letters, digits, _ -)", s)
		}
	}
	return nil
}

// Declaration is one provider's declaration file.
type Declaration struct {
	ID         ID        `yaml:"-"`
	Path       string    `yaml:"-"`
	Plugin     string    `yaml:"plugin"`
	ServedFrom string    `yaml:"served_from"`
	Disabled   bool      `yaml:"disabled"`
	Config     yaml.Node `yaml:"config"`
}

// DecodeConfig decodes the plugin-specific block into v.
func (d *Declaration) DecodeConfig(v any) error {
	if d.Config.Kind == 0 {
		return nil
	}
	return d.Config.Decode(v)
}

// ServedHere reports whether this node serves the declaration. A node that
// does not know its own name serves only declarations with no served_from.
func (d *Declaration) ServedHere(node string) bool {
	return d.ServedFrom == "" || (node != "" && strings.EqualFold(d.ServedFrom, node))
}

// DeclarationsDir is where declarations live under a workspace root.
func DeclarationsDir(root string) string {
	return filepath.Join(root, ".cog", "config", "providers")
}

// LoadDeclarations reads every declaration under root. A malformed file is
// reported in errs and skipped; it never stops the others from loading.
func LoadDeclarations(root string) (decls []*Declaration, errs []error) {
	base := DeclarationsDir(root)
	for s := range scopes {
		owners, err := os.ReadDir(filepath.Join(base, string(s)))
		if err != nil {
			continue
		}
		for _, o := range owners {
			if !o.IsDir() {
				continue
			}
			files, _ := os.ReadDir(filepath.Join(base, string(s), o.Name()))
			for _, f := range files {
				name := f.Name()
				if !f.Type().IsRegular() || !(strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")) {
					continue
				}
				inst := strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".yml")
				path := filepath.Join(base, string(s), o.Name(), name)
				d, err := loadOne(path, ID{Scope: s, Owner: o.Name(), Instance: inst})
				if err != nil {
					errs = append(errs, err)
					continue
				}
				decls = append(decls, d)
			}
		}
	}
	sort.Slice(decls, func(i, j int) bool { return decls[i].ID.String() < decls[j].ID.String() })
	// Two files for one ID (x.yaml and x.yml) is ambiguous: load neither.
	byID := map[string]int{}
	for _, d := range decls {
		byID[d.ID.String()]++
	}
	kept := decls[:0]
	for _, d := range decls {
		if byID[d.ID.String()] > 1 {
			errs = append(errs, fmt.Errorf("%s: provider %s is declared by more than one file; none loaded", d.Path, d.ID))
			continue
		}
		kept = append(kept, d)
	}
	return kept, errs
}

func loadOne(path string, id ID) (*Declaration, error) {
	if err := id.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var d Declaration
	if err := yaml.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if d.Plugin == "" {
		return nil, fmt.Errorf("%s: plugin is required", path)
	}
	d.ID, d.Path = id, path
	return &d, nil
}

// Status is what a provider reports about itself. It never carries a value.
type Status struct {
	Health  reconcile.HealthStatus `json:"health"`
	Message string                 `json:"message,omitempty"`
	Detail  map[string]any         `json:"detail,omitempty"`
}

// Instance is one opened provider.
type Instance interface {
	Status(ctx context.Context) Status
}

// ToolTracker records a tool in the manifest registry (MCPServer.TrackTool).
type ToolTracker func(*mcp.Tool) *mcp.Tool

// Plugin is a driver for one kind of external system.
type Plugin interface {
	// Name is the value of "plugin:" in a declaration.
	Name() string
	// Kind is the provider kind it exposes ("secrets", "home", …).
	Kind() string
	// Scopes lists the scopes it may be declared in.
	Scopes() []Scope
	// Open validates a declaration and returns its instance. It must not
	// do network I/O; that happens on first use.
	Open(d *Declaration) (Instance, error)
	// RegisterTools registers the plugin's tools once. Tools resolve a
	// provider through the Host by its ID.
	RegisterTools(server *mcp.Server, tracker ToolTracker, host *Host, maxBytes int)
}

var (
	regMu   sync.Mutex
	plugins = map[string]Plugin{}
)

// Register adds a plugin. Call from a wiring function, not init(), so tests
// control the set.
func Register(p Plugin) {
	regMu.Lock()
	defer regMu.Unlock()
	plugins[p.Name()] = p
}

func lookup(name string) (Plugin, bool) {
	regMu.Lock()
	defer regMu.Unlock()
	p, ok := plugins[name]
	return p, ok
}

// Registered returns the registered plugins, sorted by name.
func Registered() []Plugin {
	regMu.Lock()
	defer regMu.Unlock()
	out := make([]Plugin, 0, len(plugins))
	for _, p := range plugins {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// ErrNotServedHere is returned for a provider another node serves.
var ErrNotServedHere = errors.New("provider is served from another node")

// Entry is one declared provider as this node sees it.
type Entry struct {
	Decl     *Declaration
	Plugin   Plugin
	Instance Instance // nil when not served here or failed to open
	Err      error
}

// Host holds the providers declared in the workspace, as one node sees them.
type Host struct {
	mu      sync.RWMutex
	node    string
	root    string
	entries map[string]*Entry
	errs    []error

	recMu   sync.Mutex
	recKeys map[string]bool // reconcile keys this host upserted
}

// NewHost returns an empty host for a node.
func NewHost(node string) *Host { return &Host{node: node, entries: map[string]*Entry{}} }

// Node is the local node name.
func (h *Host) Node() string { return h.node }

// Load (re)reads declarations under root and opens the ones served here. It
// returns the load errors so the caller can log them.
func (h *Host) Load(root string) []error {
	decls, errs := LoadDeclarations(root)
	entries := map[string]*Entry{}
	for _, d := range decls {
		e := &Entry{Decl: d}
		p, ok := lookup(d.Plugin)
		switch {
		case !ok:
			e.Err = fmt.Errorf("no plugin %q is installed", d.Plugin)
		case !allows(p.Scopes(), d.ID.Scope):
			e.Plugin = p
			e.Err = fmt.Errorf("plugin %q may not be declared in the %s scope", d.Plugin, d.ID.Scope)
		case d.Disabled:
			e.Plugin = p
			e.Err = errors.New("disabled")
		case !d.ServedHere(h.node):
			e.Plugin = p
			e.Err = ErrNotServedHere
		default:
			e.Plugin = p
			e.Instance, e.Err = p.Open(d)
		}
		entries[d.ID.String()] = e
	}
	h.mu.Lock()
	h.root, h.entries, h.errs = root, entries, errs
	h.mu.Unlock()
	h.registerReconcile()
	return errs
}

func allows(ss []Scope, s Scope) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// Get returns a provider's instance, checking that it belongs to the named
// plugin.
func (h *Host) Get(id, pluginName string) (Instance, *Declaration, error) {
	pid, err := ParseID(id)
	if err != nil {
		return nil, nil, err
	}
	h.mu.RLock()
	e, ok := h.entries[pid.String()]
	h.mu.RUnlock()
	if !ok {
		return nil, nil, fmt.Errorf("no provider %s is declared", pid)
	}
	if e.Decl.Plugin != pluginName {
		return nil, e.Decl, fmt.Errorf("provider %s is a %s provider, not %s", pid, e.Decl.Plugin, pluginName)
	}
	if e.Err != nil {
		if errors.Is(e.Err, ErrNotServedHere) {
			return nil, e.Decl, fmt.Errorf("provider %s is served from node %s, not %s", pid, e.Decl.ServedFrom, h.node)
		}
		return nil, e.Decl, fmt.Errorf("provider %s: %v", pid, e.Err)
	}
	return e.Instance, e.Decl, nil
}

// List returns the entries for one plugin ("" = all), sorted by ID.
func (h *Host) List(pluginName string) []*Entry {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []*Entry
	for _, e := range h.entries {
		if pluginName == "" || e.Decl.Plugin == pluginName {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Decl.ID.String() < out[j].Decl.ID.String() })
	return out
}

// registerReconcile upserts one observe-only reconcile entry per provider and
// drops the entries this host made for declarations that went away.
func (h *Host) registerReconcile() {
	h.recMu.Lock()
	defer h.recMu.Unlock()
	now := map[string]bool{}
	for _, e := range h.List("") {
		if e.Plugin == nil {
			continue
		}
		key := e.Decl.ID.ReconcileKey(e.Plugin.Kind())
		if reconcile.ValidateInstanceName(key) != nil {
			continue
		}
		reconcile.UpsertProvider(key, &observer{entry: e})
		now[key] = true
	}
	for k := range h.recKeys {
		if !now[k] {
			reconcile.UnregisterProvider(k)
		}
	}
	h.recKeys = now
}

// observer is an observe-only reconcile provider (data source mode): it
// reports health and never plans or applies anything.
type observer struct{ entry *Entry }

func (o *observer) Type() string { return o.entry.Decl.ID.ReconcileKey(o.entry.Plugin.Kind()) }
func (o *observer) LoadConfig(string) (any, error) {
	return map[string]any{"provider": o.entry.Decl.ID.String(), "plugin": o.entry.Decl.Plugin}, nil
}
func (o *observer) FetchLive(ctx context.Context, _ any) (any, error) {
	if o.entry.Instance == nil {
		return nil, nil
	}
	return o.entry.Instance.Status(ctx), nil
}
func (o *observer) ComputePlan(any, any, *reconcile.State) (*reconcile.Plan, error) {
	return &reconcile.Plan{ResourceType: o.Type(), Actions: []reconcile.Action{}}, nil
}
func (o *observer) ApplyPlan(context.Context, *reconcile.Plan) ([]reconcile.Result, error) {
	return nil, nil
}
func (o *observer) BuildState(_ any, _ any, existing *reconcile.State) (*reconcile.State, error) {
	if existing != nil {
		return existing, nil
	}
	return &reconcile.State{Version: 1, ResourceType: o.Type()}, nil
}
func (o *observer) Health() reconcile.ResourceStatus {
	e := o.entry
	switch {
	case errors.Is(e.Err, ErrNotServedHere):
		st := reconcile.NewResourceStatus(reconcile.SyncStatusSynced, reconcile.HealthSuspended)
		st.Message = "served from " + e.Decl.ServedFrom
		return st
	case e.Err != nil:
		st := reconcile.NewResourceStatus(reconcile.SyncStatusUnknown, reconcile.HealthMissing)
		st.Message = e.Err.Error()
		return st
	}
	// Health() has no context and must not block; the plugin's Status is
	// fetched by tools and FetchLive instead.
	return reconcile.NewResourceStatus(reconcile.SyncStatusSynced, reconcile.HealthHealthy)
}
