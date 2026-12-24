package stageimport

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

// The import journal (§5.6): its first line names the attempt and the
// STATE manifest it was built from; then one line per finished unit with the
// unit's content hash, and one room-done line per room. A resume against
// the same manifest skips a unit whose line exists AND whose content hash
// still matches; against any other manifest it is refused (journal_stale).

// JournalHeader is the first line.
type JournalHeader struct {
	Kind     string    `json:"kind"` // "attempt"
	Attempt  string    `json:"attempt"`
	Manifest string    `json:"manifest"` // sha256 of the STATE.sha256 listing
	Started  time.Time `json:"started"`
	// LinksSeq is how many lines the identity-share-links ledger bucket held
	// when the attempt started: G2 counts that bucket's events after it (T-g).
	LinksSeq int `json:"links_seq,omitempty"`
}

// JournalUnit is one finished unit.
type JournalUnit struct {
	Kind    string `json:"kind"`  // "unit" | "room-done"
	Phase   string `json:"phase"` // rooms | bindings | meta | files | links | side
	Key     string `json:"key"`   // the unit's source key: rid, rid/line-id, sha256, HMAC...
	Hash    string `json:"hash,omitempty"`
	Outcome string `json:"outcome,omitempty"` // imported | skipped | refused:<why> | verified
	Ref     string `json:"ref,omitempty"`     // where it went (kernel room id, blob hash)
}

// Journal is an append-only, fsynced journal file.
type Journal struct {
	Path   string
	Header JournalHeader
	mu     sync.Mutex
	done   map[string]string // phase/key -> hash, from earlier runs of this attempt
	rooms  map[string]bool   // room-done
	f      *os.File
}

// NewAttemptID is a fresh lowercase-hex attempt id (it appears in kernel
// aliases and, at G3-P, in a room id, so it must match the room-id rule).
func NewAttemptID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// validAttemptID mirrors the binding store's attempt format
// (connector_bindings.go: ^[0-9a-f]{8,64}$), so a bad id is refused at
// construction, not in the bindings phase after the files are written.
func validAttemptID(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// peekJournalAttempt returns the attempt id in an existing journal's header,
// so NewImporter can run the stale-units gate against a resumed attempt's
// own id before anything is written.
func peekJournalAttempt(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var h JournalHeader
		if json.Unmarshal(sc.Bytes(), &h) != nil || h.Kind != "attempt" || h.Attempt == "" {
			return "", false
		}
		return h.Attempt, true
	}
	return "", false
}

// OpenJournal opens the journal at path for manifest. A missing file starts
// a fresh attempt (attempt "" = a new id). An existing file resumes when its
// header's manifest equals manifest, and is refused with ErrJournalStale
// otherwise; attempt, when given, must match the file's.
func OpenJournal(path, manifest, attempt string) (*Journal, error) {
	return openJournal(path, manifest, attempt, 0)
}

// openJournal is OpenJournal; a fresh journal records linksSeq in its header.
func openJournal(path, manifest, attempt string, linksSeq int) (*Journal, error) {
	j := &Journal{Path: path, done: map[string]string{}, rooms: map[string]bool{}}
	raw, err := os.Open(path)
	switch {
	case err == nil:
		sc := bufio.NewScanner(raw)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		first := true
		for sc.Scan() {
			if len(sc.Bytes()) == 0 {
				continue
			}
			if first {
				first = false
				if err := json.Unmarshal(sc.Bytes(), &j.Header); err != nil || j.Header.Kind != "attempt" {
					raw.Close()
					return nil, fmt.Errorf("stageimport: journal %s: bad header", path)
				}
				continue
			}
			var u JournalUnit
			if json.Unmarshal(sc.Bytes(), &u) != nil {
				continue // a torn final line: the unit is simply redone
			}
			switch u.Kind {
			case "unit":
				j.done[u.Phase+"/"+u.Key] = u.Hash
			case "room-done":
				j.rooms[u.Key] = true
			}
		}
		raw.Close()
		if err := sc.Err(); err != nil {
			return nil, err
		}
		if first {
			return nil, fmt.Errorf("stageimport: journal %s is empty", path)
		}
		if j.Header.Manifest != manifest {
			return nil, fmt.Errorf("%w: journal attempt %s was built from manifest %.12s, STATE is now %.12s",
				ErrJournalStale, j.Header.Attempt, j.Header.Manifest, manifest)
		}
		if attempt != "" && attempt != j.Header.Attempt {
			return nil, fmt.Errorf("stageimport: journal is attempt %s, not %s", j.Header.Attempt, attempt)
		}
		if j.f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600); err != nil {
			return nil, err
		}
	case os.IsNotExist(err):
		if attempt == "" {
			attempt = NewAttemptID()
		}
		j.Header = JournalHeader{Kind: "attempt", Attempt: attempt, Manifest: manifest, Started: time.Now().UTC(), LinksSeq: linksSeq}
		if j.f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err != nil {
			return nil, err
		}
		if err := j.write(j.Header); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	return j, nil
}

func (j *Journal) write(v any) error {
	if j.f == nil {
		return fmt.Errorf("stageimport: journal %s is closed", j.Path)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := j.f.Write(append(b, '\n')); err != nil {
		return err
	}
	return j.f.Sync()
}

// Done reports whether a unit finished earlier in this attempt with the same
// content hash (a changed hash is redone).
func (j *Journal) Done(phase, key, hash string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	h, ok := j.done[phase+"/"+key]
	return ok && h == hash
}

// RoomDone reports a room-done line.
func (j *Journal) RoomDone(rid string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.rooms[rid]
}

// Record appends one unit line.
func (j *Journal) Record(u JournalUnit) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if u.Kind == "" {
		u.Kind = "unit"
	}
	if err := j.write(u); err != nil {
		return err
	}
	switch u.Kind {
	case "unit":
		j.done[u.Phase+"/"+u.Key] = u.Hash
	case "room-done":
		j.rooms[u.Key] = true
	}
	return nil
}

// Close closes the file. A second Close is a no-op.
func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f == nil {
		return nil
	}
	err := j.f.Close()
	j.f = nil
	return err
}
