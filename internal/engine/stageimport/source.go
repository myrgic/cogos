package stageimport

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var (
	// ErrClosedList: an entry or field the closed list does not name, or a
	// listed entry the import needs that is absent.
	ErrClosedList = errors.New("stageimport: closed-list miss")
	// ErrJournalStale: the journal was written against a different STATE
	// manifest (Python ran since), so a resume is refused (§5.6).
	ErrJournalStale = errors.New("stageimport: journal_stale")
	// ErrStaleGlobalUnits: another attempt's units are still live in a
	// global store (§5.6, part 3).
	ErrStaleGlobalUnits = errors.New("stageimport: stale_global_units")
	// ErrNotRehearsal: a kernel root outside the OS temp directory.
	ErrNotRehearsal = errors.New("stageimport: not a rehearsal root")
	// ErrSurrogate: a real unpaired UTF-16 surrogate escape (D6).
	ErrSurrogate = errors.New("stageimport: unpaired surrogate escape")
)

// Room is one rooms.json room: every field's raw bytes exactly as stored
// (the legacy bag keeps these byte-exact), plus the parsed fields the
// importer maps natively. Numbers are json.Number, so a Python literal is
// never respelled by a float64 round trip.
type Room struct {
	ID       string
	Title    string
	Owner    string
	Archived bool
	Raw      map[string]json.RawMessage
	Fields   []string // in source order
	History  []map[string]any
	Board    []map[string]any
	Files    map[string]map[string]any
	Arts     map[string]map[string]any
	// RawHash is sha256 of the room object's bytes in rooms.json: the
	// journal's content hash for the room unit.
	RawHash string
}

// Source is a STATE directory read for import.
type Source struct {
	Dir        string
	Entries    []string        // ls -A
	Excluded   map[string]bool // excluded.json, bucket "state" (D7)
	Manifest   string          // sha256 of the STATE.sha256-format listing
	Files      int             // files in the manifest
	Rooms      []*Room
	Refs       map[string]string // vault item name -> "sha256:<hex>" | "hmac-sha256:<hex>"
	SnapshotAt time.Time         // the copy (or stop) time bindings are judged at (D8)
}

// LoadOptions name the inputs beside STATE.
type LoadOptions struct {
	ExcludedPath   string    // excluded.json ("" = none)
	ReferencesPath string    // the vaulting pass's references.jsonl
	SnapshotAt     time.Time // zero = now
}

// LoadSource reads dir. It refuses (ErrSurrogate) a rooms.json holding a real
// unpaired surrogate escape, and (ErrClosedList) any room field the 43-field
// table does not name.
func LoadSource(dir string, opt LoadOptions) (*Source, error) {
	src := &Source{Dir: dir, Excluded: map[string]bool{}, Refs: map[string]string{}, SnapshotAt: opt.SnapshotAt}
	if src.SnapshotAt.IsZero() {
		src.SnapshotAt = time.Now().UTC()
	}
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("stageimport: read STATE: %w", err)
	}
	for _, de := range des {
		src.Entries = append(src.Entries, de.Name())
	}
	if opt.ExcludedPath != "" {
		raw, err := os.ReadFile(opt.ExcludedPath)
		if err != nil {
			return nil, fmt.Errorf("stageimport: excluded.json: %w", err)
		}
		var ex []struct{ Bucket, Path string }
		if err := json.Unmarshal(raw, &ex); err != nil {
			return nil, fmt.Errorf("stageimport: excluded.json: %w", err)
		}
		for _, e := range ex {
			if e.Bucket == "state" {
				src.Excluded[e.Path] = true
			}
		}
	}
	if opt.ReferencesPath != "" {
		f, err := os.Open(opt.ReferencesPath)
		if err != nil {
			return nil, fmt.Errorf("stageimport: references: %w", err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var r struct{ Hash, Name string }
			if json.Unmarshal(sc.Bytes(), &r) == nil && r.Name != "" {
				src.Refs[r.Name] = r.Hash
			}
		}
		f.Close()
		if err := sc.Err(); err != nil {
			return nil, fmt.Errorf("stageimport: references: %w", err)
		}
	}
	if src.Manifest, src.Files, err = ManifestOf(dir); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "rooms.json"))
	if err != nil {
		return nil, fmt.Errorf("stageimport: rooms.json: %w", err)
	}
	if err := CheckSurrogates(raw); err != nil {
		return nil, fmt.Errorf("rooms.json: %w", err)
	}
	if src.Rooms, err = parseRooms(raw); err != nil {
		return nil, err
	}
	return src, nil
}

// ManifestOf hashes every regular file under dir in sha256sum format,
// sorted by path, and returns the sha256 of that listing: the STATE.sha256
// manifest's own hash (§5.4 A), which names an attempt.
func ManifestOf(dir string) (string, int, error) {
	var lines []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		lines = append(lines, hex.EncodeToString(h.Sum(nil))+"  "+filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", 0, fmt.Errorf("stageimport: manifest: %w", err)
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i][66:] < lines[j][66:] })
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n") + "\n"))
	return hex.EncodeToString(sum[:]), len(lines), nil
}

// CheckSurrogates is D6: it finds a JSON \u escape of a UTF-16 surrogate that
// is not half of a valid pair. encoding/json would decode one to U+FFFD
// without a word, so a line would land altered; the room store's JCS refuses
// the escape outright. An escaped backslash ("\\ud800" in the text) is
// ordinary text and passes.
func CheckSurrogates(raw []byte) error {
	isHex := func(b []byte) (int, bool) {
		if len(b) < 4 {
			return 0, false
		}
		v := 0
		for _, c := range b[:4] {
			switch {
			case c >= '0' && c <= '9':
				v = v<<4 | int(c-'0')
			case c >= 'a' && c <= 'f':
				v = v<<4 | int(c-'a'+10)
			case c >= 'A' && c <= 'F':
				v = v<<4 | int(c-'A'+10)
			default:
				return 0, false
			}
		}
		return v, true
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) {
			continue
		}
		if raw[i+1] != 'u' {
			i++ // skip the escaped character
			continue
		}
		v, ok := isHex(raw[i+2:])
		if !ok {
			i++
			continue
		}
		switch {
		case v >= 0xD800 && v <= 0xDBFF:
			if i+12 <= len(raw) && raw[i+6] == '\\' && raw[i+7] == 'u' {
				if lo, ok := isHex(raw[i+8:]); ok && lo >= 0xDC00 && lo <= 0xDFFF {
					i += 11
					continue
				}
			}
			return fmt.Errorf("%w at byte %d", ErrSurrogate, i)
		case v >= 0xDC00 && v <= 0xDFFF:
			return fmt.Errorf("%w at byte %d", ErrSurrogate, i)
		}
		i += 5
	}
	return nil
}

func decodeNumber(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(v)
}

func parseRooms(raw []byte) ([]*Room, error) {
	var top struct {
		Rooms []json.RawMessage `json:"rooms"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("stageimport: rooms.json: %w", err)
	}
	out := make([]*Room, 0, len(top.Rooms))
	seen := map[string]bool{}
	for i, rr := range top.Rooms {
		r := &Room{Raw: map[string]json.RawMessage{}}
		sum := sha256.Sum256(rr)
		r.RawHash = hex.EncodeToString(sum[:])
		// Field order, for the report only.
		d := json.NewDecoder(bytes.NewReader(rr))
		if _, err := d.Token(); err != nil {
			return nil, fmt.Errorf("stageimport: room %d: %w", i, err)
		}
		for d.More() {
			t, err := d.Token()
			if err != nil {
				return nil, fmt.Errorf("stageimport: room %d: %w", i, err)
			}
			k, _ := t.(string)
			var v json.RawMessage
			if err := d.Decode(&v); err != nil {
				return nil, fmt.Errorf("stageimport: room %d field %s: %w", i, k, err)
			}
			if _, dup := r.Raw[k]; dup {
				return nil, fmt.Errorf("stageimport: room %d: duplicate field %q", i, k)
			}
			r.Raw[k] = v
			r.Fields = append(r.Fields, k)
		}
		if err := json.Unmarshal(r.Raw["id"], &r.ID); err != nil || r.ID == "" {
			return nil, fmt.Errorf("stageimport: room %d has no string id", i)
		}
		if seen[r.ID] {
			return nil, fmt.Errorf("stageimport: room id %q appears twice", r.ID)
		}
		seen[r.ID] = true
		if err := CheckRoomFields(r.ID, r.Fields); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(r.Raw["title"], &r.Title)
		_ = json.Unmarshal(r.Raw["owner"], &r.Owner)
		_ = json.Unmarshal(r.Raw["archived"], &r.Archived)
		for _, f := range []struct {
			name string
			dst  any
		}{{"history", &r.History}, {"board", &r.Board}, {"files", &r.Files}, {"artifacts", &r.Arts}} {
			if b, ok := r.Raw[f.name]; ok && string(b) != "null" {
				if err := decodeNumber(b, f.dst); err != nil {
					return nil, fmt.Errorf("stageimport: room %s %s: %w", r.ID, f.name, err)
				}
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// LineID is a history line's Python id ("" when it has none).
func LineID(h map[string]any) string { s, _ := h["id"].(string); return s }

// LineRev is a line's rev, or -1 when it has none (rev null or absent).
func LineRev(h map[string]any) int64 {
	n, ok := h["rev"].(json.Number)
	if !ok {
		return -1
	}
	v, err := n.Int64()
	if err != nil {
		f, ferr := n.Float64()
		if ferr != nil {
			return -1
		}
		return int64(f)
	}
	return v
}

// MaxRev is D2: the highest rev in a room (-1 when no line has one). A
// caller's r<N> cursor is a rev, and lines are not in rev order.
func MaxRev(history []map[string]any) int64 {
	m := int64(-1)
	for _, h := range history {
		if r := LineRev(h); r > m {
			m = r
		}
	}
	return m
}

// UploadRel is D4: the part of a recorded path after "/uploads/", which is
// where the file sits in this copy whatever machine wrote the record.
func UploadRel(p string) (string, bool) {
	i := strings.LastIndex(p, "/uploads/")
	if i < 0 {
		return "", false
	}
	rel := p[i+len("/uploads/"):]
	if rel == "" || strings.Contains(rel, "..") {
		return "", false
	}
	return rel, true
}
