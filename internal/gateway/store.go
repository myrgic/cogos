package gateway

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Receipt records one model call: who called, where it went, and the ordered hashes of
// every item the model saw and every part it returned. Receipts never carry content and
// never advance any content revision.
type Receipt struct {
	ID           string        `json:"id"`
	At           time.Time     `json:"at"`
	Agent        string        `json:"agent,omitempty"`
	Inbound      Format        `json:"inbound"`
	Route        string        `json:"route"`
	Provider     Format        `json:"provider"`
	Model        string        `json:"model"`
	Conversation string        `json:"conversation,omitempty"`
	Instructions string        `json:"instructions,omitempty"` // hash
	Tools        string        `json:"tools,omitempty"`        // hash
	Window       []string      `json:"window"`
	Reply        []string      `json:"reply"`
	Stop         string        `json:"stop,omitempty"`
	Usage        *Usage        `json:"usage,omitempty"`
	Degraded     []Degradation `json:"degraded,omitempty"`
	NewBlocks    int           `json:"new_blocks"`
	Error        string        `json:"error,omitempty"`
}

// StoredResponse is a Responses-API response the gateway keeps (the hub owns state).
type StoredResponse struct {
	ID           string          `json:"id"`
	Agent        string          `json:"agent,omitempty"` // only this caller may read or continue it
	Conversation string          `json:"conversation,omitempty"`
	Model        string          `json:"model"`
	Created      int64           `json:"created"`
	Items        []string        `json:"items"`  // item hashes: the input history
	Output       []string        `json:"output"` // item hashes: the reply
	Body         json.RawMessage `json:"body,omitempty"`
}

type provenance struct {
	Provider     Format `json:"provider"`
	Model        string `json:"model,omitempty"`
	Conversation string `json:"conversation,omitempty"`
}

// Store keeps blocks, receipts, responses, conversations, reasoning provenance and the
// reasoning stash. With an empty dir it lives in memory only. With a key, blocks,
// responses and index values are sealed with AES-256-GCM.
type Store struct {
	dir string
	gcm cipher.AEAD
	mu  sync.Mutex

	blocks    map[string][]byte // memory mode only
	receipts  []Receipt         // memory mode only
	responses map[string]StoredResponse
	convs     map[string][]string
	prov      map[string]provenance
	stash     map[string][]Part
}

// OpenStore opens (or creates) a store. key may be empty, 64 hex chars, or any passphrase.
func OpenStore(dir, key string) (*Store, error) {
	s := &Store{dir: dir, blocks: map[string][]byte{}, responses: map[string]StoredResponse{}, convs: map[string][]string{}, prov: map[string]provenance{}, stash: map[string][]Part{}}
	if key != "" {
		k, err := hex.DecodeString(key)
		if err != nil || len(k) != 32 {
			h := sha256.Sum256([]byte(key))
			k = h[:]
		}
		blk, err := aes.NewCipher(k)
		if err != nil {
			return nil, err
		}
		if s.gcm, err = cipher.NewGCM(blk); err != nil {
			return nil, err
		}
	}
	if dir == "" {
		return s, nil
	}
	for _, d := range []string{"blocks", "responses", "index"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{"provenance", "stash", "conversations"} {
		if err := s.loadIndex(name); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) seal(b []byte) []byte {
	if s.gcm == nil {
		return b
	}
	nonce := make([]byte, s.gcm.NonceSize())
	_, _ = rand.Read(nonce)
	return []byte("enc1:" + base64.StdEncoding.EncodeToString(s.gcm.Seal(nonce, nonce, b, nil)))
}

func (s *Store) open(b []byte) ([]byte, error) {
	if !strings.HasPrefix(string(b), "enc1:") {
		return b, nil
	}
	if s.gcm == nil {
		return nil, errors.New("store is encrypted and no key was given")
	}
	c, err := base64.StdEncoding.DecodeString(string(b[5:]))
	if err != nil || len(c) < s.gcm.NonceSize() {
		return nil, errors.New("bad sealed value")
	}
	n := s.gcm.NonceSize()
	return s.gcm.Open(nil, c[:n], c[n:], nil)
}

var hexHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Store) blockPath(h string) string { return filepath.Join(s.dir, "blocks", h[:2], h) }

// PutBlock stores a value by the hash of its canonical JSON.
func (s *Store) PutBlock(v any) (hash string, isNew bool) {
	hash, b := hashJSON(v)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		if _, ok := s.blocks[hash]; ok {
			return hash, false
		}
		s.blocks[hash] = b
		return hash, true
	}
	p := s.blockPath(hash)
	if _, err := os.Stat(p); err == nil {
		return hash, false
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	tmp := p + ".tmp"
	if os.WriteFile(tmp, s.seal(b), 0o600) == nil {
		_ = os.Rename(tmp, p)
	}
	return hash, true
}

// GetBlock reads a block into v.
func (s *Store) GetBlock(hash string, v any) bool {
	if !hexHash.MatchString(hash) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var b []byte
	if s.dir == "" {
		b = s.blocks[hash]
	} else {
		data, err := os.ReadFile(s.blockPath(hash))
		if err != nil {
			return false
		}
		if b, err = s.open(data); err != nil {
			return false
		}
	}
	return b != nil && json.Unmarshal(b, v) == nil
}

type itemRef struct {
	Role  string   `json:"role"`
	Parts []string `json:"parts"`
}

// PutItem stores an item as its part hashes, and the item by hash. Returns the item hash
// and how many blocks were new.
func (s *Store) PutItem(it Item) (string, int) {
	added := 0
	ref := itemRef{Role: it.Role}
	for _, p := range it.Parts {
		h, n := s.PutBlock(p)
		if n {
			added++
		}
		ref.Parts = append(ref.Parts, h)
	}
	h, n := s.PutBlock(ref)
	if n {
		added++
	}
	return h, added
}

// GetItem rebuilds an item from its hash.
func (s *Store) GetItem(hash string) (Item, bool) {
	var ref itemRef
	if !s.GetBlock(hash, &ref) {
		return Item{}, false
	}
	it := Item{Role: ref.Role}
	for _, h := range ref.Parts {
		var p Part
		if s.GetBlock(h, &p) {
			it.Parts = append(it.Parts, p)
		}
	}
	return it, true
}

// AppendReceipt adds a receipt to the attention log.
func (s *Store) AppendReceipt(r Receipt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		s.receipts = append(s.receipts, r)
		return
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "receipts.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(r)
	_, _ = f.Write(append(b, '\n'))
}

// Receipts returns receipts, newest last, filtered by agent and conversation; limit 0 is all.
func (s *Store) Receipts(agent, conversation string, limit int) []Receipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.receipts
	if s.dir != "" {
		all = nil
		f, err := os.Open(filepath.Join(s.dir, "receipts.jsonl"))
		if err == nil {
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
			for sc.Scan() {
				var r Receipt
				if json.Unmarshal(sc.Bytes(), &r) == nil {
					all = append(all, r)
				}
			}
			f.Close()
		}
	}
	var out []Receipt
	for _, r := range all {
		if (agent == "" || r.Agent == agent) && (conversation == "" || r.Conversation == conversation) {
			out = append(out, r)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func safeName(id string) string { return regexp.MustCompile(`[^\w-]`).ReplaceAllString(id, "_") }

// PutResponse stores a Responses-API response.
func (s *Store) PutResponse(r StoredResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		s.responses[r.ID] = r
		return
	}
	b, _ := json.Marshal(r)
	_ = os.WriteFile(filepath.Join(s.dir, "responses", safeName(r.ID)+".json"), s.seal(b), 0o600)
}

// GetResponse reads a stored response.
func (s *Store) GetResponse(id string) (StoredResponse, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		r, ok := s.responses[id]
		return r, ok
	}
	data, err := os.ReadFile(filepath.Join(s.dir, "responses", safeName(id)+".json"))
	if err != nil {
		return StoredResponse{}, false
	}
	b, err := s.open(data)
	if err != nil {
		return StoredResponse{}, false
	}
	var r StoredResponse
	return r, json.Unmarshal(b, &r) == nil
}

func (s *Store) appendIndex(name, key string, v any) {
	if s.dir == "" {
		return
	}
	b, _ := json.Marshal(v)
	val := json.RawMessage(b)
	if s.gcm != nil {
		val = raw(string(s.seal(b)))
	}
	line, _ := json.Marshal([]any{key, val})
	f, err := os.OpenFile(filepath.Join(s.dir, "index", name+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func (s *Store) loadIndex(name string) error {
	f, err := os.Open(filepath.Join(s.dir, "index", name+".jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for sc.Scan() {
		var kv [2]json.RawMessage
		if json.Unmarshal(sc.Bytes(), &kv) != nil {
			continue
		}
		var key string
		_ = json.Unmarshal(kv[0], &key)
		val := []byte(kv[1])
		var sealed string
		if json.Unmarshal(val, &sealed) == nil && strings.HasPrefix(sealed, "enc1:") {
			if val, err = s.open([]byte(sealed)); err != nil {
				return err
			}
		}
		switch name {
		case "provenance":
			var p provenance
			if json.Unmarshal(val, &p) == nil {
				s.prov[key] = p
			}
		case "stash":
			var ps []Part
			if json.Unmarshal(val, &ps) == nil {
				s.stash[key] = ps
			}
		case "conversations":
			var hs []string
			if json.Unmarshal(val, &hs) == nil {
				s.convs[key] = hs
			}
		}
	}
	return sc.Err()
}

// Conversation returns the item hashes of a hub-owned conversation.
func (s *Store) Conversation(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.convs[id]...)
}

// SetConversation replaces a conversation's item hashes.
func (s *Store) SetConversation(id string, items []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.convs[id] = items
	s.appendIndex("conversations", id, items)
}

// OpaqueKey identifies reasoning by the provider's own token (Anthropic signature or
// redacted data, Responses encrypted_content, else the item id), so cosmetic changes a
// client makes to the surrounding object do not lose provenance.
func OpaqueKey(opaque json.RawMessage) string {
	var m map[string]any
	_ = json.Unmarshal(opaque, &m)
	for _, k := range []string{"signature", "data", "encrypted_content", "id"} {
		if v, ok := m[k].(string); ok && v != "" {
			return sha("tok:" + v)
		}
	}
	h, _ := hashJSON(opaque)
	return h
}

// RegisterReasoning records who produced a reasoning block.
func (s *Store) RegisterReasoning(p Part) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := OpaqueKey(p.Opaque)
	v := provenance{Provider: p.Provider, Model: p.Model, Conversation: p.Conversation}
	s.prov[k] = v
	s.appendIndex("provenance", k, v)
}

// LookupReasoning returns the recorded producer of a reasoning block.
func (s *Store) LookupReasoning(opaque json.RawMessage) (Format, string, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.prov[OpaqueKey(opaque)]
	return v.Provider, v.Model, v.Conversation, ok
}

// Stash keeps reasoning for an assistant turn that went out in a format that cannot carry it.
func (s *Store) Stash(key string, parts []Part) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stash[key] = parts
	s.appendIndex("stash", key, parts)
}

// Unstash returns stashed reasoning for an assistant turn.
func (s *Store) Unstash(key string) []Part {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stash[key]
}

// AssistantKey identifies an assistant turn independent of wire format: its joined text
// and its tool-call ids.
func AssistantKey(it Item) string {
	var calls []string
	for _, p := range it.Parts {
		if p.Type == PartToolCall {
			calls = append(calls, p.ID)
		}
	}
	h, _ := hashJSON(obj{"t": strings.TrimSpace(joinText(it.Parts)), "c": calls})
	return h
}
