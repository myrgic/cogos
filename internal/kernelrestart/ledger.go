package kernelrestart

// The review ledger is the kernel's own record of the blind reviews that
// approved the head of a pull request. GitHub.Verify takes a record in it as
// proof of review in place of the review gate's approval (see ledgerProof).
//
// Self-vouching: the seat that records a review may be the same seat that asks
// for the restart, so a record proves only that a holder of the review:record
// scope said so. What it rests on: that scope is its own, apart from the
// restart, and only the owner grants it; the kernel stamps recorded_by from the
// door's own record, never from what the caller says; and each record names its
// reviewers and holds the sha256 of each review file, so that it can be checked
// against those files afterwards. The file lies beside the builds and the run
// records, where only someone who could replace the kernel itself can change
// it, and a file that anyone else may read or write is refused.

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/myrgic/cogos/pkg/filelock"
)

const (
	reviewsName     = "reviews.jsonl"
	reviewsLockName = "reviews.lock"
	// maxReviewsBytes bounds the ledger: some two thousand records.
	maxReviewsBytes = 1 << 20
	maxReviewLine   = 4 << 10
	maxReviewList   = 8

	ReviewKind  = "verdict" // the only kind recorded
	ReviewFinal = "approve" // the only verdict recorded
	ReviewBase  = "main"
)

// ReviewRecord is one line of the review ledger. Its fields follow the record
// of the draft RFC "Myrgic blind review gate" where they can.
type ReviewRecord struct {
	ID           string    `json:"id"` // evt_ and a ULID
	Kind         string    `json:"kind"`
	Repo         string    `json:"repo"` // owner/name
	PR           int       `json:"pr"`
	HeadSHA      string    `json:"head_sha"`
	Base         string    `json:"base"`
	Final        string    `json:"final"`
	Reviewers    []string  `json:"reviewers"`     // short labels, never names
	ReviewSHA256 []string  `json:"review_sha256"` // of the review files
	Runner       string    `json:"runner,omitempty"`
	RecordedBy   string    `json:"recorded_by"` // the seat, as the kernel's door knows it
	RecordedAt   time.Time `json:"recorded_at"`
}

var reviewFields = map[string]bool{"id": true, "kind": true, "repo": true, "pr": true, "head_sha": true, "base": true,
	"final": true, "reviewers": true, "review_sha256": true, "runner": true, "recorded_by": true, "recorded_at": true}

var (
	reviewIDRe = regexp.MustCompile(`^evt_[0-9A-HJKMNP-TV-Z]{26}$`)
	repoRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	labelRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	sha256Re   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Validate says what is wrong with r, or nil.
func (r *ReviewRecord) Validate() error {
	switch {
	case !reviewIDRe.MatchString(r.ID):
		return errors.New("id must be evt_ and a ULID")
	case r.Kind != ReviewKind:
		return fmt.Errorf("kind must be %q", ReviewKind)
	case !repoRe.MatchString(r.Repo) || strings.HasSuffix(r.Repo, "/.") || strings.HasSuffix(r.Repo, "/.."):
		return errors.New("repo must be owner/name")
	case r.PR < 1 || r.PR > 1<<30:
		return errors.New("pr must be a pull request number")
	case !ValidCommit(r.HeadSHA):
		return errors.New("head_sha must be the full 40-character id, in lower case")
	case r.Base != ReviewBase:
		return fmt.Errorf("base must be %q", ReviewBase)
	case r.Final != ReviewFinal:
		return fmt.Errorf("final must be %q", ReviewFinal)
	case r.Runner != "" && !labelRe.MatchString(r.Runner):
		return errors.New("runner must be a short label of letters, digits, '.', '_' or '-'")
	case !labelRe.MatchString(r.RecordedBy):
		return errors.New("recorded_by must be a short label")
	case r.RecordedAt.IsZero():
		return errors.New("recorded_at is missing")
	}
	if err := checkList(r.Reviewers, labelRe, "reviewers", "short labels of letters, digits, '.', '_' or '-'"); err != nil {
		return err
	}
	return checkList(r.ReviewSHA256, sha256Re, "review_sha256", "sha256 values in lower-case hex")
}

func checkList(l []string, re *regexp.Regexp, name, what string) error {
	if len(l) < 1 || len(l) > maxReviewList {
		return fmt.Errorf("%s must hold 1 to %d values", name, maxReviewList)
	}
	seen := map[string]bool{}
	for _, s := range l {
		if !re.MatchString(s) {
			return fmt.Errorf("%s must be %s", name, what)
		}
		if seen[s] {
			return fmt.Errorf("%s names one value twice", name)
		}
		seen[s] = true
	}
	return nil
}

// ParseReviewRecord reads one record strictly: known fields only, spelled
// exactly, and nothing after the object.
func ParseReviewRecord(b []byte) (ReviewRecord, error) {
	var r ReviewRecord
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return r, errors.New("a record is not a JSON object")
	}
	for k := range keys {
		if !reviewFields[k] {
			return r, fmt.Errorf("a record has the unknown field %q", clip(k, 32))
		}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return r, errors.New("a record has a field of the wrong type")
	}
	if dec.More() {
		return r, errors.New("a record has more after it")
	}
	return r, r.Validate()
}

// NewReviewID is evt_ and a ULID: the time to the millisecond, then 80 random
// bits, in Crockford's base32.
func NewReviewID(now time.Time) (string, error) {
	var b [16]byte
	ms := uint64(now.UnixMilli())
	for i := 0; i < 6; i++ {
		b[i] = byte(ms >> (40 - 8*i))
	}
	if _, err := rand.Read(b[6:]); err != nil {
		return "", err
	}
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	n := new(big.Int).SetBytes(b[:])
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		out[i] = alphabet[n.Uint64()&31]
		n.Rsh(n, 5)
	}
	return "evt_" + string(out), nil
}

// ReviewLedger is the review ledger of one installation.
type ReviewLedger struct{ dir string }

// NewReviewLedger is the ledger of the installation at root (Target.Root),
// beside its run records. It creates nothing.
func NewReviewLedger(root string) *ReviewLedger {
	return &ReviewLedger{dir: filepath.Join(root, ".restarts")}
}

func (l *ReviewLedger) path() string { return filepath.Join(l.dir, reviewsName) }

// ErrLedgerFull is returned by Append when the record would pass the bound.
var ErrLedgerFull = errors.New("the review ledger is full; it is kept by hand from here")

// Append validates r and adds it as one line, synced to disk.
func (l *ReviewLedger) Append(r ReviewRecord) error {
	if err := r.Validate(); err != nil {
		return err
	}
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if line = append(line, '\n'); len(line) > maxReviewLine {
		return errors.New("the record is too long")
	}
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return err
	}
	lk, err := filelock.Acquire(filepath.Join(l.dir, reviewsLockName), lockWait)
	if err != nil {
		return err
	}
	defer lk.Release()
	// Nothing is added to a ledger that does not read back whole.
	recs, size, err := l.read()
	if err != nil {
		return err
	}
	for _, x := range recs {
		if x.ID == r.ID {
			return errors.New("the ledger already holds a record with this id")
		}
	}
	if size+int64(len(line)) > maxReviewsBytes {
		return ErrLedgerFull
	}
	f, created, err := openLedger(l.path(), true)
	if err != nil {
		return err
	}
	_, err = f.Write(line)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && created {
		if d, derr := os.Open(l.dir); derr == nil {
			err = d.Sync()
			_ = d.Close()
		}
	}
	return err
}

// Records is every record, oldest first. A ledger that is not there holds none.
// Any line that does not read as a valid record makes the whole ledger an
// error: it is the kernel's own file, so a bad line is a sign that someone else
// wrote to it.
func (l *ReviewLedger) Records() ([]ReviewRecord, error) {
	recs, _, err := l.read()
	return recs, err
}

func (l *ReviewLedger) read() ([]ReviewRecord, int64, error) {
	f, _, err := openLedger(l.path(), false)
	if err != nil || f == nil {
		return nil, 0, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxReviewsBytes+1))
	switch {
	case err != nil:
		return nil, 0, errors.New("the review ledger could not be read")
	case len(b) > maxReviewsBytes:
		return nil, 0, errors.New("the review ledger is larger than its bound")
	case len(b) > 0 && b[len(b)-1] != '\n':
		return nil, 0, errors.New("the review ledger ends in a partial line")
	}
	var recs []ReviewRecord
	ids := map[string]bool{}
	for i, line := range bytes.Split(b, []byte{'\n'}) {
		if len(line) == 0 && i == bytes.Count(b, []byte{'\n'}) {
			break // after the last newline
		}
		if len(line) > maxReviewLine {
			return nil, 0, fmt.Errorf("line %d of the review ledger is too long", i+1)
		}
		r, err := ParseReviewRecord(line)
		if err != nil {
			return nil, 0, fmt.Errorf("line %d of the review ledger: %w", i+1, err)
		}
		if ids[r.ID] {
			return nil, 0, fmt.Errorf("line %d of the review ledger repeats an id", i+1)
		}
		ids[r.ID] = true
		recs = append(recs, r)
	}
	return recs, int64(len(b)), nil
}

// openLedger opens a file of the ledger's, to read, or to append (creating it). It refuses a
// link, anything but a regular file, and a file that anyone but its owner may
// read or write. To read, a missing file is (nil, false, nil).
func openLedger(path string, appendTo bool) (f *os.File, created bool, err error) {
	before, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if !appendTo {
			return nil, false, nil
		}
		before, created = nil, true
	case err != nil:
		return nil, false, fmt.Errorf("%s could not be looked at", filepath.Base(path))
	default:
		if err := ledgerFileOK(before); err != nil {
			return nil, false, err
		}
	}
	if appendTo {
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|noFollow, 0o600)
	} else {
		f, err = os.OpenFile(path, os.O_RDONLY|noFollow, 0)
	}
	if err != nil {
		return nil, false, fmt.Errorf("%s could not be opened", filepath.Base(path))
	}
	st, err := f.Stat()
	if err == nil {
		err = ledgerFileOK(st)
	}
	if err == nil {
		// The name must still be this very file, not a link put there since.
		if now, lerr := os.Lstat(path); lerr != nil || !os.SameFile(now, st) || (before != nil && !os.SameFile(before, st)) {
			err = fmt.Errorf("%s changed while it was opened", filepath.Base(path))
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, false, err
	}
	return f, created, nil
}

func ledgerFileOK(fi os.FileInfo) error {
	switch {
	case !fi.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", fi.Name())
	case fi.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("%s may be read or written by others than the kernel's user", fi.Name())
	}
	return nil
}

// approvalFor is the record that approves head as pull request pr of repo, or
// nil. A record binds to all three: it never stands for another pull request,
// another repository or another commit.
func approvalFor(recs []ReviewRecord, repo string, pr int, head string) *ReviewRecord {
	for i := len(recs) - 1; i >= 0; i-- {
		r := &recs[i]
		if strings.EqualFold(r.Repo, repo) && r.PR == pr && r.HeadSHA == head &&
			r.Kind == ReviewKind && r.Final == ReviewFinal && r.Base == ReviewBase {
			return r
		}
	}
	return nil
}
