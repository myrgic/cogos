package approval

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// Python hold classes (approval_hold.py NEVER, CONFIRM, RELAY_OK). They are
// kept on imported holds as data. In the kernel no class changes who may
// answer: every hold, whatever its class, is answered only by a typed Response
// from the owner on a human surface, so "relay-ok" no longer means "a relay may
// answer it".
const (
	ClassRelayOK = "relay-ok"
	ClassConfirm = "confirm"
	ClassNever   = "never"
)

// CutoverLine is the room line for a Python hold that was waiting when Python
// stopped (amendment two-tracks §5.6): the agent waiting on it died with
// Python's process, so the hold arrives expired, which is a deny.
func CutoverLine(id HoldID) string {
	return fmt.Sprintf("%s died at the cutover: the request it held was waiting in the Python Stage, which has stopped. "+
		"It stays denied. Ask again.", id)
}

// ImportedHold is one Python approval_holds.json record as the kernel keeps
// it: data, never an answerable hold.
type ImportedHold struct {
	ID          HoldID    `json:"id"`
	Room        string    `json:"room,omitempty"`
	Session     string    `json:"session,omitempty"`
	Who         string    `json:"who,omitempty"`
	Tool        string    `json:"tool,omitempty"`
	Path        string    `json:"path,omitempty"`
	DiffHash    string    `json:"diff_hash,omitempty"`
	Class       string    `json:"class,omitempty"`
	Why         string    `json:"why,omitempty"`
	Created     time.Time `json:"created"`
	Expires     time.Time `json:"expires"`
	PythonState string    `json:"python_state"`
	// State is the kernel's state for it: a live Python state (held,
	// awaiting_confirm) or an unconsumed approval (approved) becomes expired;
	// every other state is kept as it was.
	State         State  `json:"state"`
	DiedAtCutover bool   `json:"died_at_cutover,omitempty"`
	Line          string `json:"line,omitempty"`
}

// pythonHold is the subset of an approval_holds.json record the kernel reads.
type pythonHold struct {
	ID       string  `json:"id"`
	Room     string  `json:"room"`
	Session  *string `json:"session"`
	Who      string  `json:"who"`
	Tool     string  `json:"tool"`
	Path     string  `json:"path"`
	DiffHash string  `json:"diff_hash"`
	Class    string  `json:"class"`
	Why      string  `json:"why"`
	Created  float64 `json:"created"`
	Expires  float64 `json:"expires"`
	State    string  `json:"state"`
}

// ImportPythonHolds reads approval_holds.json ({"holds": {id: record}}) and
// returns its records as ImportedHolds, sorted by id. A hold that was waiting
// at the stop (held, awaiting_confirm) or approved but never consumed is
// imported expired with CutoverLine: the agent that would have used it is
// gone, and importing it answerable would let an answer report success and
// authorize nothing. Classes are kept verbatim.
func ImportPythonHolds(raw []byte) ([]ImportedHold, error) {
	var file struct {
		Holds map[string]pythonHold `json:"holds"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("approval: approval_holds.json: %w", err)
	}
	out := make([]ImportedHold, 0, len(file.Holds))
	for key, p := range file.Holds {
		id := p.ID
		if id == "" {
			id = key
		}
		ih := ImportedHold{
			ID: HoldID(id), Room: p.Room, Who: p.Who, Tool: p.Tool, Path: p.Path, DiffHash: p.DiffHash,
			Class: p.Class, Why: p.Why, Created: epoch(p.Created), Expires: epoch(p.Expires),
			PythonState: p.State, State: State(p.State),
		}
		if p.Session != nil {
			ih.Session = *p.Session
		}
		switch p.State {
		case "held", "awaiting_confirm":
			ih.State, ih.DiedAtCutover, ih.Line = StateExpired, true, CutoverLine(ih.ID)
		case "approved":
			ih.State, ih.DiedAtCutover, ih.Line = StateGrantExpired, true, CutoverLine(ih.ID)
		}
		out = append(out, ih)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func epoch(f float64) time.Time {
	if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return time.Time{}
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC()
}

// LoadImported puts imported holds into the broker as tombstones: an answer
// naming one is refused as expired with its line (the cutover line for one that
// died at the stop), never accepted. A live kernel hold with the same id is
// left alone.
func (b *Broker) LoadImported(hs []ImportedHold) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ih := range hs {
		if _, taken := b.holds[ih.ID]; taken {
			continue
		}
		line := ih.Line
		if line == "" {
			line = fmt.Sprintf("%s was a Python Stage request (%s); it is not answerable in the kernel. Ask again.", ih.ID, ih.PythonState)
		}
		st := ih.State
		if st == StateHeld {
			st = StateExpired
		}
		b.holds[ih.ID] = &hold{Hold: Hold{ID: ih.ID, SessionID: ih.Session, CreatedAt: ih.Created, ExpiresAt: ih.Expires,
			State: st, Imported: true, Class: ih.Class, Line: line}, answer: make(chan acp.RequestPermissionResponse, 1)}
	}
}

// ImportedHoldsPath is where the stage importer leaves the typed imported
// holds for the kernel to load at boot: <root>/.cog/approvals/imported-holds.json.
func ImportedHoldsPath(root string) string {
	return filepath.Join(root, ".cog", "approvals", "imported-holds.json")
}

// WriteImportedHolds writes hs to ImportedHoldsPath(root), atomically.
func WriteImportedHolds(root string, hs []ImportedHold) error {
	p := ImportedHoldsPath(root)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(struct {
		Holds []ImportedHold `json:"holds"`
	}{hs}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".imported-holds-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

// ReadImportedHolds reads ImportedHoldsPath(root). A missing file is no holds.
func ReadImportedHolds(root string) ([]ImportedHold, error) {
	raw, err := os.ReadFile(ImportedHoldsPath(root))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f struct {
		Holds []ImportedHold `json:"holds"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("approval: %s: %w", ImportedHoldsPath(root), err)
	}
	return f.Holds, nil
}
