package engine

// Conversation state for /v1/responses, kept on the content-addressed log.
//
// There is no snapshot table. Every input and output item of a stored
// response is written once, as canonical JSON with its "id" removed, to the
// content-addressed blob store: its SHA-256 is its address and its permalink
// (GET /v1/blobs/sha256:<hex>). The response object itself is stored the same
// way. Each stored response then appends one hash-chained "response.stored"
// event to the "responses" ledger stream naming the owner, the parent
// response and its ledger hash, the object's address and the ordered
// addresses of its input and output items. That event's hash is the
// response's own permalink.
//
// previous_response_id resolves to a record, the record's parent link is
// followed back to the start of the chain, and the context is the items those
// records name, loaded by address. DELETE appends a "response.deleted"
// tombstone; the items stay, since other responses may share them.
//
// The id -> record index is derived state: it is rebuilt from the ledger
// stream on first use after a restart. Item bytes are resolved through an
// ordered list of holders, hot first (an in-memory cache) then warm (the
// workspace blob store); a future cold holder is appended to that list. A
// copy is re-hashed before use and ignored if it does not match its address,
// and a copy found in a colder holder is promoted into the warmer ones under
// the same address. The address is the only identity at every tier.

import (
	"bufio"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	responsesLedgerSession = "responses"
	evtResponseStored      = "response.stored"
	evtResponseDeleted     = "response.deleted"

	// responseChainMaxDepth bounds a chain walk so a corrupt parent link can
	// never loop forever.
	responseChainMaxDepth = 10000

	responseCacheMaxBytes = 64 << 20
)

// errResponseNotFound means the id is unknown, deleted, or owned by someone
// else; callers render all three as the same 404 so ids can't be probed.
var errResponseNotFound = errors.New("response not found")

// responseItemRef binds an item's wire id (minted when the response started,
// so it can be streamed before its content exists) to its content address.
type responseItemRef struct {
	ID      string `json:"id,omitempty"`
	Address string `json:"address"`
}

// responseRecord is one stored response as the ledger describes it.
type responseRecord struct {
	ID            string
	Owner         string
	ParentID      string
	ParentRef     string
	LedgerRef     string
	ObjectAddress string
	Input         []responseItemRef
	Output        []responseItemRef
	Deleted       bool
	// InferenceOnly marks a response stored for an inference-only grant's
	// request (serve_pure_inference.go). Such a request may continue only a
	// chain made entirely of these (history with inferenceOnly set).
	InferenceOnly bool
}

// ── content holders (storage tiers) ─────────────────────────────────────────

// contentHolder is one storage tier that can hold content-addressed bytes.
type contentHolder interface {
	get(address string) ([]byte, bool)
	put(address string, content []byte) error
}

// memoryHolder is the hot tier: a byte-bounded LRU.
type memoryHolder struct {
	mu       sync.Mutex
	maxBytes int
	bytes    int
	order    *list.List
	entries  map[string]*list.Element
}

type memoryEntry struct {
	address string
	content []byte
}

func newMemoryHolder(maxBytes int) *memoryHolder {
	return &memoryHolder{maxBytes: maxBytes, order: list.New(), entries: map[string]*list.Element{}}
}

func (m *memoryHolder) get(address string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.entries[address]
	if !ok {
		return nil, false
	}
	m.order.MoveToFront(el)
	return el.Value.(*memoryEntry).content, true
}

func (m *memoryHolder) put(address string, content []byte) error {
	if len(content) > m.maxBytes {
		return nil // too large to cache; colder tiers still hold it
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, ok := m.entries[address]; ok {
		m.order.MoveToFront(el)
		return nil
	}
	m.entries[address] = m.order.PushFront(&memoryEntry{address: address, content: content})
	m.bytes += len(content)
	for m.bytes > m.maxBytes {
		back := m.order.Back()
		if back == nil {
			break
		}
		e := back.Value.(*memoryEntry)
		m.order.Remove(back)
		delete(m.entries, e.address)
		m.bytes -= len(e.content)
	}
	return nil
}

// blobStoreHolder is the warm tier: the workspace's content-addressed blob
// store, the same one /v1/blobs and block sync serve from.
type blobStoreHolder struct{ bs *BlobStore }

func (h blobStoreHolder) get(address string) ([]byte, bool) {
	b, err := h.bs.Get(address)
	if err != nil {
		return nil, false
	}
	return b, true
}

func (h blobStoreHolder) put(address string, content []byte) error {
	got, err := h.bs.Store(content, "application/json", "cog://responses")
	if err != nil {
		return err
	}
	if got != address {
		return fmt.Errorf("blob store addressed content as %s, expected %s", got, address)
	}
	return nil
}

// contentResolver reads and writes content by address across tiers.
type contentResolver struct {
	holders []contentHolder // hot first, coldest last
}

// put stores content in every tier and returns its address. Only a failure
// of the coldest durable tier is an error; a cache miss on write is not.
func (cr *contentResolver) put(content []byte) (string, error) {
	address := hashBytes(content)
	var lastErr error
	for i, h := range cr.holders {
		if err := h.put(address, content); err != nil {
			if i == len(cr.holders)-1 {
				lastErr = err
			} else {
				slog.Debug("responses: tier write failed", "tier", i, "err", err)
			}
		}
	}
	return address, lastErr
}

// get returns the content at address from the nearest tier holding a copy
// whose hash matches, promoting it into the warmer tiers.
func (cr *contentResolver) get(address string) ([]byte, bool) {
	for i, h := range cr.holders {
		b, ok := h.get(address)
		if !ok {
			continue
		}
		if hashBytes(b) != address {
			slog.Warn("responses: tier returned content that does not match its address", "tier", i, "address", address)
			continue
		}
		for j := 0; j < i; j++ {
			_ = cr.holders[j].put(address, b)
		}
		return b, true
	}
	return nil, false
}

// ── the log-backed store ────────────────────────────────────────────────────

type responseLog struct {
	workspaceRoot string
	content       *contentResolver

	mu      sync.Mutex
	loaded  bool
	records map[string]*responseRecord
}

func newResponseLog(workspaceRoot string, bs *BlobStore) *responseLog {
	holders := []contentHolder{newMemoryHolder(responseCacheMaxBytes)}
	if bs != nil {
		holders = append(holders, blobStoreHolder{bs: bs})
	}
	return &responseLog{
		workspaceRoot: workspaceRoot,
		content:       &contentResolver{holders: holders},
		records:       map[string]*responseRecord{},
	}
}

func (s *Server) responsesState() *responseLog {
	s.responsesOnce.Do(func() {
		if s.responses != nil {
			return
		}
		root := ""
		if s.cfg != nil {
			root = s.cfg.WorkspaceRoot
		}
		var bs *BlobStore
		if s.process != nil {
			bs = s.process.BlobStore()
		}
		s.responses = newResponseLog(root, bs)
	})
	return s.responses
}

// responsesOwner names who a stored response belongs to: the verified grant
// (surface plus actor) when the request carried one, otherwise "" for the
// local caller the grant middleware let through without one.
func responsesOwner(ctx context.Context) string {
	g, ok := grantFromContext(ctx)
	if !ok {
		return ""
	}
	return g.Surface + "/" + g.Actor
}

// canonicalItem renders one item as canonical JSON with its wire id removed,
// so the same content always has the same address regardless of which
// response carried it.
func canonicalItem(raw json.RawMessage) ([]byte, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	if m, ok := v.(map[string]any); ok {
		delete(m, "id")
	}
	return canonicalJSON(v)
}

func itemID(raw json.RawMessage) string {
	var probe struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &probe)
	return probe.ID
}

func (rl *responseLog) storeItems(items []json.RawMessage) ([]responseItemRef, error) {
	refs := make([]responseItemRef, 0, len(items))
	for _, raw := range items {
		canon, err := canonicalItem(raw)
		if err != nil {
			return nil, fmt.Errorf("canonicalize item: %w", err)
		}
		addr, err := rl.content.put(canon)
		if err != nil {
			return nil, err
		}
		refs = append(refs, responseItemRef{ID: itemID(raw), Address: addr})
	}
	return refs, nil
}

// ensureLoaded rebuilds the index from the ledger stream once.
func (rl *responseLog) ensureLoadedLocked() {
	if rl.loaded {
		return
	}
	rl.loaded = true
	if rl.workspaceRoot == "" {
		return
	}
	path := filepath.Join(rl.workspaceRoot, ".cog", "ledger", responsesLedgerSession, "events.jsonl")
	f, err := os.Open(path)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("responses: could not open ledger stream", "err", err)
		}
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), ledgerLineMaxBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var env EventEnvelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			continue
		}
		rl.applyLocked(&env)
	}
	if err := sc.Err(); err != nil {
		slog.Warn("responses: ledger scan stopped early", "err", err)
	}
}

func refsFromData(v any) []responseItemRef {
	arr, _ := v.([]any)
	out := make([]responseItemRef, 0, len(arr))
	for _, e := range arr {
		m, _ := e.(map[string]any)
		addr, _ := m["address"].(string)
		id, _ := m["id"].(string)
		out = append(out, responseItemRef{ID: id, Address: addr})
	}
	return out
}

func refsToData(refs []responseItemRef) []any {
	out := make([]any, 0, len(refs))
	for _, r := range refs {
		m := map[string]any{"address": r.Address}
		if r.ID != "" {
			m["id"] = r.ID
		}
		out = append(out, m)
	}
	return out
}

func (rl *responseLog) applyLocked(env *EventEnvelope) {
	d := env.HashedPayload.Data
	id, _ := d["response_id"].(string)
	if id == "" {
		return
	}
	switch env.HashedPayload.Type {
	case evtResponseStored:
		rec := &responseRecord{ID: id, LedgerRef: env.Metadata.Hash}
		rec.Owner, _ = d["owner"].(string)
		rec.ParentID, _ = d["parent_id"].(string)
		rec.ParentRef, _ = d["parent_ref"].(string)
		rec.ObjectAddress, _ = d["object_address"].(string)
		rec.Input = refsFromData(d["input"])
		rec.Output = refsFromData(d["output"])
		rec.InferenceOnly, _ = d["inference_only"].(bool)
		rl.records[id] = rec
	case evtResponseDeleted:
		if rec, ok := rl.records[id]; ok {
			rec.Deleted = true
		}
	}
}

func (rl *responseLog) appendLocked(eventType string, data map[string]any) (string, error) {
	env := &EventEnvelope{
		HashedPayload: EventPayload{
			Type:      eventType,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			SessionID: responsesLedgerSession,
			Data:      data,
		},
		Metadata: EventMetadata{Source: "kernel-v3"},
	}
	if rl.workspaceRoot != "" {
		if err := AppendEvent(rl.workspaceRoot, responsesLedgerSession, env); err != nil {
			return "", err
		}
	}
	rl.applyLocked(env)
	return env.Metadata.Hash, nil
}

// record stores a finished response: its items and object by address, then
// one ledger event that names them. inferenceOnly marks a response stored for
// an inference-only grant's request (responseRecord.InferenceOnly).
func (rl *responseLog) record(owner, parentID string, obj responsesObject, input []json.RawMessage, inferenceOnly bool) (*responseRecord, error) {
	inRefs, err := rl.storeItems(input)
	if err != nil {
		return nil, err
	}
	outRaw := make([]json.RawMessage, 0, len(obj.Output))
	for _, it := range obj.Output {
		b, err := json.Marshal(it)
		if err != nil {
			return nil, err
		}
		outRaw = append(outRaw, b)
	}
	outRefs, err := rl.storeItems(outRaw)
	if err != nil {
		return nil, err
	}
	obj.Cogos = nil
	objRaw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	objCanon, err := canonicalJSON(json.RawMessage(objRaw))
	if err != nil {
		return nil, err
	}
	objAddr, err := rl.content.put(objCanon)
	if err != nil {
		return nil, err
	}

	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.ensureLoadedLocked()
	parentRef := ""
	if parentID != "" {
		if p, ok := rl.records[parentID]; ok {
			parentRef = p.LedgerRef
		}
	}
	data := map[string]any{
		"response_id":    obj.ID,
		"owner":          owner,
		"object_address": objAddr,
		"input":          refsToData(inRefs),
		"output":         refsToData(outRefs),
	}
	if parentID != "" {
		data["parent_id"] = parentID
		data["parent_ref"] = parentRef
	}
	if inferenceOnly {
		data["inference_only"] = true
	}
	if _, err := rl.appendLocked(evtResponseStored, data); err != nil {
		return nil, err
	}
	rec := *rl.records[obj.ID]
	return &rec, nil
}

// lookupLocked returns a live record owned by owner.
func (rl *responseLog) lookupLocked(owner, id string) (*responseRecord, error) {
	rl.ensureLoadedLocked()
	rec, ok := rl.records[id]
	if !ok || rec.Deleted || rec.Owner != owner {
		return nil, errResponseNotFound
	}
	return rec, nil
}

// lookupForLocked is lookupLocked for a caller that may be an inference-only
// request (inferenceOnly set): such a caller finds only records stored for
// an inference-only request (responseRecord.InferenceOnly). Any other
// record, even one with the same owner (a surface re-minted from a write
// grant to a non-write one), is reported as not found.
func (rl *responseLog) lookupForLocked(owner, id string, inferenceOnly bool) (*responseRecord, error) {
	rec, err := rl.lookupLocked(owner, id)
	if err == nil && inferenceOnly && !rec.InferenceOnly {
		return nil, errResponseNotFound
	}
	return rec, err
}

// object returns a stored response object, with its ledger binding attached.
// With inferenceOnly (the request is an inference-only grant's), only a
// response stored for such a request is returned (lookupForLocked).
func (rl *responseLog) object(owner, id string, inferenceOnly bool) (responsesObject, error) {
	rl.mu.Lock()
	rec, err := rl.lookupForLocked(owner, id, inferenceOnly)
	var cp responseRecord
	if err == nil {
		cp = *rec
	}
	rl.mu.Unlock()
	if err != nil {
		return responsesObject{}, err
	}
	b, ok := rl.content.get(cp.ObjectAddress)
	if !ok {
		return responsesObject{}, fmt.Errorf("response %s: object %s is in no storage tier", id, cp.ObjectAddress)
	}
	var obj responsesObject
	if err := json.Unmarshal(b, &obj); err != nil {
		return responsesObject{}, fmt.Errorf("response %s: decode stored object: %w", id, err)
	}
	obj.Cogos = cogosBinding(&cp)
	return obj, nil
}

// chainError names the response whose link is missing.
type chainError struct {
	missingID string
	cause     error
}

func (e *chainError) Error() string {
	return fmt.Sprintf("response chain is broken at %s: %v", e.missingID, e.cause)
}

// Unwrap lets callers test the cause (errResponseNotFound for an unknown or
// foreign id) without logging a plain miss as a broken chain.
func (e *chainError) Unwrap() error { return e.cause }

// history returns the items of the chain ending at id, oldest first: each
// response's input items followed by its output items. With inferenceOnly
// (the request is an inference-only grant's), every response in the chain
// must have been stored for such a request too; any other link is reported
// as not found, so an inference-only request never gets a broader grant's
// history (tool results, assembled context) put into its prompt, even when
// both grants share a surface and actor.
func (rl *responseLog) history(owner, id string, inferenceOnly bool) ([]json.RawMessage, error) {
	rl.mu.Lock()
	var chain []responseRecord
	cur := id
	for depth := 0; cur != ""; depth++ {
		if depth > responseChainMaxDepth {
			rl.mu.Unlock()
			return nil, &chainError{missingID: cur, cause: errors.New("chain too deep")}
		}
		rec, err := rl.lookupForLocked(owner, cur, inferenceOnly)
		if err != nil {
			rl.mu.Unlock()
			return nil, &chainError{missingID: cur, cause: err}
		}
		chain = append(chain, *rec)
		cur = rec.ParentID
	}
	rl.mu.Unlock()

	var items []json.RawMessage
	for i := len(chain) - 1; i >= 0; i-- {
		for _, group := range [][]responseItemRef{chain[i].Input, chain[i].Output} {
			for _, ref := range group {
				b, ok := rl.content.get(ref.Address)
				if !ok {
					return nil, &chainError{missingID: chain[i].ID, cause: fmt.Errorf("item %s is in no storage tier", ref.Address)}
				}
				items = append(items, b)
			}
		}
	}
	return items, nil
}

// delete appends a tombstone for id. With inferenceOnly (the request is an
// inference-only grant's), only a response stored for such a request may be
// deleted (lookupForLocked); any other is not found and stays live.
func (rl *responseLog) delete(owner, id string, inferenceOnly bool) error {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rec, err := rl.lookupForLocked(owner, id, inferenceOnly)
	if err != nil {
		return err
	}
	_, err = rl.appendLocked(evtResponseDeleted, map[string]any{
		"response_id": id,
		"owner":       owner,
		"ref":         rec.LedgerRef,
	})
	return err
}

// responsesCogos is the kernel's extension field on a response object: the
// response's ledger permalink and each item id's content address.
type responsesCogos struct {
	LedgerRef string            `json:"ledger_ref,omitempty"`
	ParentRef string            `json:"parent_ref,omitempty"`
	Object    string            `json:"object_address,omitempty"`
	Input     []responseItemRef `json:"input"`
	Output    []responseItemRef `json:"output"`
}

// blobAddress renders a bare sha256 hex digest as the address the blob
// route serves (GET /v1/blobs/sha256:<hex>), so a client can use the field
// as the permalink as-is.
func blobAddress(hex string) string {
	if hex == "" || strings.HasPrefix(hex, "sha256:") {
		return hex
	}
	return "sha256:" + hex
}

func blobAddressRefs(refs []responseItemRef) []responseItemRef {
	out := make([]responseItemRef, len(refs))
	for i, r := range refs {
		out[i] = responseItemRef{ID: r.ID, Address: blobAddress(r.Address)}
	}
	return out
}

func cogosBinding(rec *responseRecord) *responsesCogos {
	return &responsesCogos{
		LedgerRef: rec.LedgerRef,
		ParentRef: rec.ParentRef,
		Object:    blobAddress(rec.ObjectAddress),
		Input:     blobAddressRefs(rec.Input),
		Output:    blobAddressRefs(rec.Output),
	}
}
