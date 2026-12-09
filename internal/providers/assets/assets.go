// Package assets is the asset observatory: a Reconcilable provider that
// reads this node's content-addressed BlobStore (.cog/blobs) and projects
// one index of what is stored, whether each payload is present and
// verified, and where the store has drifted.
//
// It is an observatory in the sense of ADR-094 and the 2026-07-25
// observatory-as-object-class decision: it reads an exterior and never
// writes it. Nothing here ingests, moves, repairs or deletes a blob or a
// manifest line. Reading a payload to hash it is a read. The only file this
// package writes is its own projection, .cog/state/assets/index.jsonl,
// which is regenerated and never hand-edited.
//
// Drift reported here is store drift only:
//
//   - no-payload:      a manifest.jsonl line whose payload file is gone
//   - no-manifest-line: a payload file with no manifest.jsonl line
//   - hash-mismatch:   a payload whose sha256 differs from its name
//
// Share drift (a shared-folder manifest entry with no local payload) comes
// with shared-folder manifests, which do not exist yet.
//
// This package must not import internal/engine (engine imports it for the
// /v1/assets routes and MCP tools), so it reads the BlobStore's on-disk
// format directly: <root>/.cog/blobs/<hash[:2]>/<hash[2:]> plus
// manifest.jsonl.
package assets

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/myrgic/cogos/pkg/substrate/reconcile"
)

// Type is the reconcile resource type of the asset observatory.
const Type = "assets"

// Drift kinds.
const (
	DriftNoPayload      = "no-payload"
	DriftNoManifestLine = "no-manifest-line"
	DriftHashMismatch   = "hash-mismatch"
)

// Verify states.
const (
	VerifyOK         = "ok"
	VerifyMismatch   = "mismatch"
	VerifyUnverified = "unverified"
	VerifyMissing    = "missing"
)

// Row is one projected asset: one content hash in this node's store.
type Row struct {
	Hash        string   `json:"hash"`         // bare hex, the BlobStore key
	ContentHash string   `json:"content_hash"` // sha256:<hex> (ADR-089)
	Size        int64    `json:"size"`
	ContentType string   `json:"content_type,omitempty"`
	Refs        []string `json:"refs,omitempty"`
	StoredAt    string   `json:"stored_at,omitempty"`
	Present     bool     `json:"present"`
	Verify      string   `json:"verify"`
	VerifiedAt  string   `json:"verified_at,omitempty"`
	// PayloadMTime and PayloadSize identify the file a verify result
	// belongs to, so a changed payload is re-verified.
	PayloadMTime string   `json:"payload_mtime,omitempty"`
	PayloadSize  int64    `json:"payload_size,omitempty"`
	Drift        []string `json:"drift,omitempty"`
}

// Summary totals a snapshot.
type Summary struct {
	Count      int            `json:"count"`
	Bytes      int64          `json:"bytes"`
	Present    int            `json:"present"`
	Verified   int            `json:"verified"`
	Unverified int            `json:"unverified"`
	Drift      map[string]int `json:"drift"`
}

// Snapshot is one observation of the store.
type Snapshot struct {
	ObservedAt string  `json:"observed_at"`
	Rows       []Row   `json:"rows"`
	Summary    Summary `json:"summary"`
}

// Config is read from .cog/config/assets.yaml; every field is optional.
type Config struct {
	// VerifyInterval is how old a verify result may get before the payload
	// is hashed again. Default 24h.
	VerifyInterval time.Duration `yaml:"verify_interval"`
	// VerifyBytesPerCycle caps how many payload bytes one cycle hashes, so
	// verification cannot starve the node. Default 256 MiB. The cap is per
	// reconcile cycle (about every 30s), not per interval: hashing runs
	// inside the serialized reconcile loop, so a store that is always stale
	// can cost up to this many bytes of hashing every cycle. A payload larger
	// than the cap is still hashed when it is the first one in a cycle.
	VerifyBytesPerCycle int64 `yaml:"verify_bytes_per_cycle"`

	root string
}

const (
	defaultVerifyInterval      = 24 * time.Hour
	defaultVerifyBytesPerCycle = 256 << 20
)

// Provider is the asset observatory.
type Provider struct {
	mu sync.Mutex
	// now is injectable for tests.
	now func() time.Time

	root        string
	latest      *Snapshot
	lastErr     error
	lastErrAt   time.Time
	lastFetchAt time.Time
	written     string // fingerprint of the projection on disk
	// pending is the snapshot a plan proposes to write, keyed by its
	// fingerprint, so the plan itself carries only counts (plans are
	// serialized by `cog reconcile plan --json`).
	pendingFP    string
	pendingSnap  *Snapshot
	seededFrom   string // root whose projection seeded the verify cache
	verifyByHash map[string]Row
}

var global = New()

func init() {
	reconcile.RegisterProvider(Type, global)
}

// New returns an unregistered provider (tests use their own).
func New() *Provider {
	return &Provider{now: time.Now, verifyByHash: map[string]Row{}}
}

// Global returns the registered provider, for the kernel's HTTP and MCP
// surfaces.
func Global() *Provider { return global }

// BlobsDir and ProjectionPath are the two locations this package touches.
func BlobsDir(root string) string { return filepath.Join(root, ".cog", "blobs") }

// ProjectionPath is the observatory's own output.
func ProjectionPath(root string) string {
	return filepath.Join(root, ".cog", "state", "assets", "index.jsonl")
}

// Type implements reconcile.Reconcilable.
func (p *Provider) Type() string { return Type }

// LoadConfig reads the optional config file and applies defaults. An empty
// root (the autonomic self-heal passes one) means the root this provider
// last observed; with none known it is an error, never the process's
// working directory.
func (p *Provider) LoadConfig(root string) (any, error) {
	if root == "" {
		p.mu.Lock()
		root = p.root
		p.mu.Unlock()
		if root == "" {
			return nil, errors.New("assets: no workspace root")
		}
	}
	cfg := &Config{root: root}
	data, err := os.ReadFile(filepath.Join(root, ".cog", "config", "assets.yaml"))
	switch {
	case err == nil:
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("assets: parse .cog/config/assets.yaml: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("assets: read config: %w", err)
	}
	if cfg.VerifyInterval <= 0 {
		cfg.VerifyInterval = defaultVerifyInterval
	}
	if cfg.VerifyBytesPerCycle <= 0 {
		cfg.VerifyBytesPerCycle = defaultVerifyBytesPerCycle
	}
	cfg.root = root
	return cfg, nil
}

// FetchLive observes the store. It reads manifest.jsonl, lists payload
// files, and hashes payloads whose verify result is missing, stale or for a
// different file, within the cycle's byte budget.
func (p *Provider) FetchLive(ctx context.Context, config any) (any, error) {
	cfg, ok := config.(*Config)
	if !ok || cfg == nil {
		return nil, fmt.Errorf("assets: unexpected config type %T", config)
	}
	snap, err := p.observe(ctx, cfg)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.root = cfg.root
	p.lastFetchAt = p.now()
	if err != nil {
		p.lastErr, p.lastErrAt = err, p.now()
		return nil, err
	}
	p.lastErr = nil
	p.latest = snap
	return snap, nil
}

func (p *Provider) observe(ctx context.Context, cfg *Config) (*Snapshot, error) {
	blobs := BlobsDir(cfg.root)
	p.seedVerifyCache(cfg.root)

	manifest, err := readManifest(filepath.Join(blobs, "manifest.jsonl"))
	if err != nil {
		return nil, err
	}
	payloads, err := listPayloads(blobs)
	if err != nil {
		return nil, err
	}

	byHash := map[string]*Row{}
	order := []string{}
	for _, e := range manifest {
		if _, seen := byHash[e.Hash]; seen {
			continue // duplicate lines from concurrent writers: first wins
		}
		r := &Row{Hash: e.Hash, ContentHash: "sha256:" + e.Hash, Size: e.Size,
			ContentType: e.ContentType, Refs: e.Refs, StoredAt: e.StoredAt}
		byHash[e.Hash] = r
		order = append(order, e.Hash)
	}
	for h := range payloads {
		if _, ok := byHash[h]; !ok {
			byHash[h] = &Row{Hash: h, ContentHash: "sha256:" + h, Drift: []string{DriftNoManifestLine}}
			order = append(order, h)
		}
	}
	sort.Strings(order)

	budget := cfg.VerifyBytesPerCycle
	hashedThisCycle := 0
	rows := make([]Row, 0, len(order))
	for _, h := range order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r := byHash[h]
		info, present := payloads[h]
		r.Present = present
		if !present {
			r.Verify = VerifyMissing
			r.Drift = append(r.Drift, DriftNoPayload)
			rows = append(rows, *r)
			continue
		}
		r.PayloadSize = info.Size()
		r.PayloadMTime = info.ModTime().UTC().Format(time.RFC3339Nano)
		if r.Size == 0 {
			r.Size = info.Size()
		}

		cached, ok := p.cachedVerify(h, r.PayloadSize, r.PayloadMTime)
		fresh := ok && cached.VerifiedAt != "" && p.now().Sub(parseTime(cached.VerifiedAt)) < cfg.VerifyInterval
		switch {
		case fresh:
			r.Verify, r.VerifiedAt = cached.Verify, cached.VerifiedAt
		case budget >= r.PayloadSize || hashedThisCycle == 0:
			sum, err := hashFile(ctx, filepath.Join(blobs, h[:2], h[2:]))
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				r.Verify = VerifyUnverified // unreadable now; try next cycle
				break
			}
			hashedThisCycle++
			budget -= r.PayloadSize
			r.VerifiedAt = p.now().UTC().Format(time.RFC3339)
			if sum == h {
				r.Verify = VerifyOK
			} else {
				r.Verify = VerifyMismatch
			}
			p.rememberVerify(*r)
		case ok:
			// Out of budget: carry the stale result forward rather than
			// forgetting it.
			r.Verify, r.VerifiedAt = cached.Verify, cached.VerifiedAt
		default:
			r.Verify = VerifyUnverified
		}
		if r.Verify == VerifyMismatch {
			r.Drift = append(r.Drift, DriftHashMismatch)
		}
		rows = append(rows, *r)
	}

	return &Snapshot{
		ObservedAt: p.now().UTC().Format(time.RFC3339),
		Rows:       rows,
		Summary:    summarize(rows),
	}, nil
}

func summarize(rows []Row) Summary {
	s := Summary{Drift: map[string]int{}}
	for _, r := range rows {
		s.Count++
		s.Bytes += r.Size
		if r.Present {
			s.Present++
		}
		switch r.Verify {
		case VerifyOK:
			s.Verified++
		case VerifyUnverified:
			s.Unverified++
		}
		for _, d := range r.Drift {
			s.Drift[d]++
		}
	}
	return s
}

// ComputePlan proposes rewriting the projection when the observation
// differs from what is on disk. The plan never touches the store.
func (p *Provider) ComputePlan(config any, live any, _ *reconcile.State) (*reconcile.Plan, error) {
	plan := &reconcile.Plan{ResourceType: Type, GeneratedAt: p.now().UTC().Format(time.RFC3339)}
	snap, ok := live.(*Snapshot)
	if !ok || snap == nil {
		return plan, nil
	}
	cfg, ok := config.(*Config)
	if !ok || cfg == nil || cfg.root == "" {
		return nil, fmt.Errorf("assets: plan needs a config with a root, got %T", config)
	}
	fp := fingerprint(snap)
	path := ProjectionPath(cfg.root)

	p.mu.Lock()
	written := p.written
	p.mu.Unlock()
	if written != "" {
		// Something else may have removed the projection; rewrite it.
		if _, err := os.Stat(path); err != nil {
			written = ""
		}
	}
	if written == "" {
		written = fingerprintFile(path)
	}
	if fp == written {
		p.mu.Lock()
		p.written = written
		p.mu.Unlock()
		plan.Summary.Skipped = 1
		plan.Actions = []reconcile.Action{{Action: reconcile.ActionSkip, ResourceType: Type, Name: "projection"}}
		return plan, nil
	}
	p.mu.Lock()
	p.pendingFP, p.pendingSnap = fp, snap
	p.mu.Unlock()
	plan.Summary.Updates = 1
	plan.Actions = []reconcile.Action{{
		Action: reconcile.ActionUpdate, ResourceType: Type, Name: "projection",
		Details: map[string]any{"rows": len(snap.Rows), "drift": snap.Summary.Drift,
			"fingerprint": fp, "root": cfg.root},
	}}
	return plan, nil
}

// ApplyPlan writes the projection, and nothing else.
func (p *Provider) ApplyPlan(_ context.Context, plan *reconcile.Plan) ([]reconcile.Result, error) {
	var results []reconcile.Result
	for _, a := range plan.Actions {
		if a.Action != reconcile.ActionUpdate || a.Name != "projection" {
			continue
		}
		fp, _ := a.Details["fingerprint"].(string)
		root, _ := a.Details["root"].(string)
		p.mu.Lock()
		var snap *Snapshot
		if fp != "" && fp == p.pendingFP {
			snap = p.pendingSnap
		}
		p.mu.Unlock()
		if snap == nil || root == "" {
			// The plan is stale (a newer one replaced it) or was not made
			// by this provider; the next cycle proposes again.
			results = append(results, reconcile.Result{Phase: "apply", Action: string(a.Action), Name: a.Name,
				Status: reconcile.ApplySkipped, Error: "no pending snapshot for this plan"})
			continue
		}
		if err := writeProjection(ProjectionPath(root), snap); err != nil {
			results = append(results, reconcile.Result{Phase: "apply", Action: string(a.Action), Name: a.Name,
				Status: reconcile.ApplyFailed, Error: err.Error()})
			return results, err
		}
		p.mu.Lock()
		p.written = fp
		if p.pendingFP == fp {
			p.pendingFP, p.pendingSnap = "", nil
		}
		p.mu.Unlock()
		results = append(results, reconcile.Result{Phase: "apply", Action: string(a.Action), Name: a.Name,
			Status: reconcile.ApplySucceeded})
	}
	return results, nil
}

// BuildState records one resource, the projection, with its totals. Per-blob
// rows live in the projection itself, not in reconcile state.
func (p *Provider) BuildState(_ any, live any, existing *reconcile.State) (*reconcile.State, error) {
	st := existing
	if st == nil {
		st = reconcile.NewState(Type)
	}
	snap, ok := live.(*Snapshot)
	if !ok || snap == nil {
		return st, nil
	}
	st.Resources = []reconcile.Resource{{
		Address: "assets.projection", Type: Type, Mode: reconcile.ModeData, Name: "projection",
		Attributes: map[string]any{
			"count": snap.Summary.Count, "bytes": snap.Summary.Bytes,
			"verified": snap.Summary.Verified, "drift": snap.Summary.Drift,
		},
		LastRefreshed: snap.ObservedAt,
	}}
	return st, nil
}

// Health is Degraded only when the last observation failed. Store drift is
// what the observatory reports, not a fault it can heal (it never writes the
// store), so drift stays Healthy with the counts in the message; otherwise
// the autonomic self-heal and escalation would fire on every tick.
func (p *Provider) Health() reconcile.ResourceStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastErr != nil {
		return reconcile.ResourceStatus{Sync: reconcile.SyncStatusUnknown, Health: reconcile.HealthDegraded,
			Operation: reconcile.OperationIdle, Message: "observe failed: " + p.lastErr.Error()}
	}
	if p.latest == nil {
		return reconcile.ResourceStatus{Sync: reconcile.SyncStatusUnknown, Health: reconcile.HealthProgressing,
			Operation: reconcile.OperationIdle, Message: "no observation yet"}
	}
	s := p.latest.Summary
	if n := s.Drift[DriftNoPayload] + s.Drift[DriftNoManifestLine] + s.Drift[DriftHashMismatch]; n > 0 {
		st := reconcile.NewResourceStatus(reconcile.SyncStatusSynced, reconcile.HealthHealthy)
		st.Message = fmt.Sprintf("store drift: %d no-payload, %d no-manifest-line, %d hash-mismatch (of %d)",
			s.Drift[DriftNoPayload], s.Drift[DriftNoManifestLine], s.Drift[DriftHashMismatch], s.Count)
		return st
	}
	st := reconcile.NewResourceStatus(reconcile.SyncStatusSynced, reconcile.HealthHealthy)
	st.Message = fmt.Sprintf("%d assets, %d verified, %d awaiting verify", s.Count, s.Verified, s.Unverified)
	return st
}

// Latest returns the most recent snapshot: the in-memory one when this
// process has observed, otherwise the projection on disk under root.
func (p *Provider) Latest(root string) (*Snapshot, error) {
	p.mu.Lock()
	snap := p.latest
	p.mu.Unlock()
	if snap != nil {
		return snap, nil
	}
	rows, err := readProjection(ProjectionPath(root))
	if err != nil {
		return nil, err
	}
	return &Snapshot{Rows: rows, Summary: summarize(rows)}, nil
}

// --- verify cache ---------------------------------------------------------

func (p *Provider) cachedVerify(hash string, size int64, mtime string) (Row, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.verifyByHash[hash]
	if !ok || r.PayloadSize != size || r.PayloadMTime != mtime {
		return Row{}, false
	}
	return r, true
}

func (p *Provider) rememberVerify(r Row) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verifyByHash[r.Hash] = Row{Hash: r.Hash, Verify: r.Verify, VerifiedAt: r.VerifiedAt,
		PayloadSize: r.PayloadSize, PayloadMTime: r.PayloadMTime}
}

// rememberVerifyIfNewer keeps an in-memory result that is newer than r.
func (p *Provider) rememberVerifyIfNewer(r Row) {
	p.mu.Lock()
	cur, ok := p.verifyByHash[r.Hash]
	p.mu.Unlock()
	if ok && !parseTime(cur.VerifiedAt).Before(parseTime(r.VerifiedAt)) {
		return
	}
	p.rememberVerify(r)
}

// seedVerifyCache loads verify results from the projection on disk once per
// root, so a restart does not re-hash the whole store.
func (p *Provider) seedVerifyCache(root string) {
	p.mu.Lock()
	if p.seededFrom == root {
		p.mu.Unlock()
		return
	}
	p.seededFrom = root
	p.mu.Unlock()
	rows, err := readProjection(ProjectionPath(root))
	if err != nil {
		return
	}
	for _, r := range rows {
		if r.VerifiedAt != "" && (r.Verify == VerifyOK || r.Verify == VerifyMismatch) {
			p.rememberVerifyIfNewer(r)
		}
	}
}

// --- store reading (read-only) --------------------------------------------

type manifestLine struct {
	Hash        string   `json:"hash"`
	Size        int64    `json:"size"`
	ContentType string   `json:"content_type"`
	Refs        []string `json:"refs,omitempty"`
	StoredAt    string   `json:"stored_at"`
}

func readManifest(path string) ([]manifestLine, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("assets: open manifest: %w", err)
	}
	defer f.Close()
	var out []manifestLine
	dec := json.NewDecoder(f)
	for dec.More() {
		var e manifestLine
		if err := dec.Decode(&e); err != nil {
			return out, nil // a torn last line; what was read stands
		}
		if isHexHash(e.Hash) {
			e.Hash = strings.ToLower(e.Hash)
			out = append(out, e)
		}
	}
	return out, nil
}

// listPayloads returns every payload file in the store, keyed by hash. It
// looks only in two-hex-digit prefix directories, so .tmp and other
// non-blob entries are never mistaken for blobs.
func listPayloads(blobs string) (map[string]os.FileInfo, error) {
	out := map[string]os.FileInfo{}
	dirs, err := os.ReadDir(blobs)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("assets: list store: %w", err)
	}
	for _, d := range dirs {
		if !d.IsDir() || len(d.Name()) != 2 || !isHex(d.Name()) {
			continue
		}
		files, err := os.ReadDir(filepath.Join(blobs, d.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			h := strings.ToLower(d.Name() + f.Name())
			if f.IsDir() || !isHexHash(h) {
				continue
			}
			if info, err := f.Info(); err == nil && info.Mode().IsRegular() {
				out[h] = info
			}
		}
	}
	return out, nil
}

func hashFile(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx, f}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

func isHex(s string) bool {
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func isHexHash(s string) bool { return len(s) == 64 && isHex(s) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// --- projection (the only write) ------------------------------------------

func writeProjection(path string, snap *Snapshot) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("assets: mkdir projection: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "index-*.tmp")
	if err != nil {
		return fmt.Errorf("assets: create projection tmp: %w", err)
	}
	defer os.Remove(tmp.Name())
	w := bufio.NewWriter(tmp)
	enc := json.NewEncoder(w)
	for _, r := range snap.Rows {
		if err := enc.Encode(r); err != nil {
			tmp.Close()
			return fmt.Errorf("assets: encode projection: %w", err)
		}
	}
	if err := w.Flush(); err != nil {
		tmp.Close()
		return fmt.Errorf("assets: write projection: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("assets: close projection: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("assets: rename projection: %w", err)
	}
	return nil
}

func readProjection(path string) ([]Row, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var rows []Row
	dec := json.NewDecoder(f)
	for dec.More() {
		var r Row
		if err := dec.Decode(&r); err != nil {
			break
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// fingerprint hashes the rows exactly as writeProjection encodes them, so
// an unchanged observation proposes no write.
func fingerprint(snap *Snapshot) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, r := range snap.Rows {
		_ = enc.Encode(r)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func fingerprintFile(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}
