package kernelrestart

// The review ledger is the kernel's own record of the blind reviews that
// approved the head of a pull request. GitHub.Verify takes a record in it as
// proof of review in place of the review gate's approval (see ledgerProof).
//
// Self-vouching: the seat that records a review may be the same seat that asks
// for the restart, so a record proves only that a holder of the review:record
// scope said so. What it rests on: that scope is its own, apart from the
// restart, and only the kernel's user gives it (scope.go); the kernel stamps
// recorded_by and grant_id from the door's own record, never from what the
// caller says; a record counts only while the grant that wrote it still holds
// the scope it was written under, and for at most 30 days; a withdraw record
// takes one back; and each record names its reviewers and holds the sha256 of
// each review file, so that it can be checked against those files afterwards.
// The file lies beside the builds and the run records, where only someone who
// could replace the kernel itself can change it, and a file or directory that
// anyone else owns or may write is refused.
//
// The review is the guard. The paths a record cannot vouch for
// (ledgerGatePaths in review.go), and the check of what a merge changes on the
// sources that are built (content.go), are a backstop against a review that
// missed a change to the trust code itself; no such check can hold all of the
// code that runs in the kernel's process.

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
	"slices"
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

	ReviewKind   = "verdict"  // a review's approval
	WithdrawKind = "withdraw" // takes a verdict back
	ReviewFinal  = "approve"  // the only verdict recorded
	ReviewBase   = "main"
	// MaxReviewAge is how long a verdict counts after it was recorded.
	MaxReviewAge = 30 * 24 * time.Hour
)

// ReviewRecord is one line of the review ledger. Its fields follow the record
// of the draft RFC "Myrgic blind review gate" where they can. A withdraw record
// holds only id, kind, withdraws, grant_id, recorded_by and recorded_at.
type ReviewRecord struct {
	ID           string    `json:"id"` // evt_ and a ULID
	Kind         string    `json:"kind"`
	Repo         string    `json:"repo,omitempty"` // owner/name
	PR           int       `json:"pr,omitempty"`
	HeadSHA      string    `json:"head_sha,omitempty"`
	BaseSHA      string    `json:"base_sha,omitempty"` // what the review diffed against
	Base         string    `json:"base,omitempty"`
	Final        string    `json:"final,omitempty"`
	Reviewers    []string  `json:"reviewers,omitempty"`     // short labels, never names
	ReviewSHA256 []string  `json:"review_sha256,omitempty"` // of the review files
	Runner       string    `json:"runner,omitempty"`
	Withdraws    string    `json:"withdraws,omitempty"` // the id of the verdict taken back
	GrantID      string    `json:"grant_id,omitempty"`  // the door's grant; none from the host's own command
	RecordedBy   string    `json:"recorded_by"`         // the seat, as the kernel's door knows it
	RecordedAt   time.Time `json:"recorded_at"`
}

var reviewFields = map[string]bool{"id": true, "kind": true, "repo": true, "pr": true, "head_sha": true, "base_sha": true,
	"base": true, "final": true, "reviewers": true, "review_sha256": true, "runner": true, "withdraws": true, "grant_id": true,
	"recorded_by": true, "recorded_at": true}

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
	case r.GrantID != "" && !oauthGrantIDRe.MatchString(r.GrantID):
		return errors.New("grant_id must be oag- and 16 hex digits")
	case !labelRe.MatchString(r.RecordedBy):
		return errors.New("recorded_by must be a short label")
	case r.RecordedAt.IsZero():
		return errors.New("recorded_at is missing")
	case r.Kind == WithdrawKind:
		if !reviewIDRe.MatchString(r.Withdraws) || r.Withdraws == r.ID {
			return errors.New("withdraws must be the id of another record")
		}
		if r.Repo != "" || r.PR != 0 || r.HeadSHA != "" || r.BaseSHA != "" || r.Base != "" || r.Final != "" ||
			r.Reviewers != nil || r.ReviewSHA256 != nil || r.Runner != "" {
			return errors.New("a withdraw record holds only id, kind, withdraws, grant_id, recorded_by and recorded_at")
		}
		return nil
	case r.Kind != ReviewKind:
		return fmt.Errorf("kind must be %q or %q", ReviewKind, WithdrawKind)
	case r.GrantID == "":
		return errors.New("grant_id is missing")
	case !repoRe.MatchString(r.Repo) || strings.HasSuffix(r.Repo, "/.") || strings.HasSuffix(r.Repo, "/.."):
		return errors.New("repo must be owner/name")
	case r.PR < 1 || r.PR > 1<<30:
		return errors.New("pr must be a pull request number")
	case !ValidCommit(r.HeadSHA):
		return errors.New("head_sha must be the full 40-character id, in lower case")
	case !ValidCommit(r.BaseSHA):
		return errors.New("base_sha must be the full 40-character id of the commit the review diffed against")
	case r.Base != ReviewBase:
		return fmt.Errorf("base must be %q", ReviewBase)
	case r.Final != ReviewFinal:
		return fmt.Errorf("final must be %q", ReviewFinal)
	case r.Runner != "" && !labelRe.MatchString(r.Runner):
		return errors.New("runner must be a short label of letters, digits, '.', '_' or '-'")
	case r.Withdraws != "":
		return errors.New("a verdict withdraws nothing")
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

// ParseReviewRecord reads one record strictly: known fields only, each once
// and spelled exactly, and nothing after the object.
func ParseReviewRecord(b []byte) (ReviewRecord, error) {
	var r ReviewRecord
	keys, err := JSONKeys(b)
	if err != nil {
		return r, fmt.Errorf("a record: %w", err)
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
	if _, err := dec.Token(); err != io.EOF {
		return r, errors.New("a record has more after it")
	}
	return r, r.Validate()
}

// JSONKeys is the keys of the JSON object b. A key given twice is an error,
// since readers differ on which one counts.
func JSONKeys(b []byte) (map[string]bool, error) {
	bad := errors.New("not a JSON object")
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, bad
	}
	keys := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		k, ok := t.(string)
		switch {
		case err != nil || !ok:
			return nil, bad
		case keys[k]:
			return nil, fmt.Errorf("the field %q is given twice", clip(k, 32))
		}
		keys[k] = true
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, bad
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, bad
	}
	return keys, nil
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

// Stamp changes whenever what Verify reads of the ledger may have changed: its
// records, the scopes and the review-proof setting. It reads no file.
func (l *ReviewLedger) Stamp() string {
	var b strings.Builder
	for _, name := range []string{"", reviewsName, reviewScopeName, reviewProofName} {
		fi, err := os.Lstat(filepath.Join(l.dir, name))
		if err != nil {
			b.WriteString("-;")
			continue
		}
		fmt.Fprintf(&b, "%d %d %v %d;", fi.Size(), fi.ModTime().UnixNano(), fi.Mode(), inode(fi))
	}
	return b.String()
}

// absent reports whether the directory beside the builds is not there at all,
// as on a host that has never restarted or kept a review.
func (l *ReviewLedger) absent() bool {
	_, err := os.Lstat(l.dir)
	return errors.Is(err, os.ErrNotExist)
}

// ErrLedgerFull is returned by Append when the record would pass the bound.
var ErrLedgerFull = errors.New("the review ledger is full; it is kept by hand from here")

// ErrNoSuchReview is returned by Append for a withdraw of no verdict there.
var ErrNoSuchReview = errors.New("the ledger holds no review with that id")

// Append validates r and adds it as one line, synced to disk. A withdraw record
// must name a verdict already in the ledger.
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
	lk, err := lockDir(l.dir, true)
	if err != nil {
		return err
	}
	defer lk.Release()
	// Nothing is added to a ledger that does not read back whole.
	recs, size, err := l.read()
	if err != nil {
		return err
	}
	if r.Kind == WithdrawKind && !slices.ContainsFunc(recs, func(x ReviewRecord) bool { return x.ID == r.Withdraws && x.Kind == ReviewKind }) {
		return ErrNoSuchReview
	}
	for _, x := range recs {
		if x.ID == r.ID {
			return errors.New("the ledger already holds a record with this id")
		}
	}
	if size+int64(len(line)) > maxReviewsBytes {
		return ErrLedgerFull
	}
	f, created, err := openLedger(l.path(), l.openToAppend)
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
		err = syncDir(l.dir)
	}
	return err
}

// Records is every record, oldest first, read under the ledger's lock. A ledger
// that is not there, in a directory that the ledger takes or none, holds none;
// a directory that is there but refused is an error. Any line that does not read as a valid record
// makes the whole ledger an error: it is the kernel's own file, so a bad line is
// a sign that someone else wrote to it.
func (l *ReviewLedger) Records() ([]ReviewRecord, error) {
	if _, err := os.Lstat(l.path()); errors.Is(err, os.ErrNotExist) {
		// Nothing to read, and no lock to take: but a directory that is
		// there and refused is an error, as read would say.
		if _, err := os.Lstat(l.dir); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, dirOK(l.dir)
	}
	lk, err := lockDir(l.dir, false)
	if err != nil {
		return nil, err
	}
	defer lk.Release()
	recs, _, err := l.read()
	return recs, err
}

func (l *ReviewLedger) read() ([]ReviewRecord, int64, error) { return readReviews(l.path()) }

// readReviews reads the ledger at path; see read.
func readReviews(path string) ([]ReviewRecord, int64, error) {
	f, _, err := openLedger(path, nil)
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
	kinds := map[string]string{}
	for i, line := range bytes.Split(b, []byte{'\n'}) {
		if len(line) == 0 && i == bytes.Count(b, []byte{'\n'}) {
			break // after the last newline
		}
		if len(line) > maxReviewLine {
			return nil, 0, fmt.Errorf("line %d of the review ledger is too long", i+1)
		}
		r, err := ParseReviewRecord(line)
		switch {
		case err != nil:
			return nil, 0, fmt.Errorf("line %d of the review ledger: %w", i+1, err)
		case kinds[r.ID] != "":
			return nil, 0, fmt.Errorf("line %d of the review ledger repeats an id", i+1)
		case r.Kind == WithdrawKind && kinds[r.Withdraws] != ReviewKind:
			return nil, 0, fmt.Errorf("line %d of the review ledger withdraws no review before it", i+1)
		}
		kinds[r.ID] = r.Kind
		recs = append(recs, r)
	}
	return recs, int64(len(b)), nil
}

// lockDir takes the lock of the ledger's directory, making the directory if
// make is set. The directory must be the kernel user's own and not writable by
// anyone else. To make it, the installation's directory must be this user's
// own too: a command run as another user, root say, must not leave a directory
// there that the kernel cannot use.
func lockDir(dir string, make bool) (*filelock.FileLock, error) {
	if make {
		if fi, err := os.Lstat(filepath.Dir(dir)); err != nil || !fi.IsDir() || !ownedByMe(fi) {
			return nil, errors.New("the installation's directory is not this user's own; run it as the kernel's user")
		}
		_, statErr := os.Lstat(dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, errors.New("the directory of the review ledger could not be made")
		}
		// A directory made here is kept only once its own entry is synced.
		if errors.Is(statErr, os.ErrNotExist) {
			if syncDir(filepath.Dir(dir)) != nil {
				return nil, errors.New("the directory of the review ledger could not be made")
			}
		}
	}
	if err := dirOK(dir); err != nil {
		return nil, err
	}
	lk, err := filelock.Acquire(filepath.Join(dir, reviewsLockName), lockWait)
	if err != nil {
		return nil, errors.New("the review ledger's lock could not be taken")
	}
	if make {
		if err := seedProof(dir); err != nil {
			_ = lk.Release()
			return nil, err
		}
	}
	return lk, nil
}

// seedProof writes ProofBoth into a directory that holds none of the ledger's
// files yet, so that the review proof setting is there before the ledger or
// the scope is: one missing beside them is then only ever a removal, which
// Proof refuses.
func seedProof(dir string) error {
	for _, name := range []string{reviewProofName, reviewsName, reviewScopeName} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	return writeFile(dir, reviewProofName, []byte(ProofBoth+"\n"))
}

// OwnedByMe reports whether fi belongs to the user this program runs as; where
// that cannot be told, it is true.
func OwnedByMe(fi os.FileInfo) bool { return ownedByMe(fi) }

func dirOK(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%s could not be looked at", filepath.Base(dir))
	}
	return dirInfoOK(fi)
}

// dirInfoOK is dirOK of what Lstat found.
func dirInfoOK(fi os.FileInfo) error {
	switch {
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", fi.Name())
	case !ownedByMe(fi) || fi.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("%s is not the kernel user's own, or others may write to it", fi.Name())
	}
	return nil
}

// openDir opens dir, which dirOK must take, as the root that names in it are
// looked up through. The directory opened must be the one that dirOK looked
// at, and taken by dirOK still.
func openDir(dir string) (*os.Root, error) {
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("%s could not be looked at", filepath.Base(dir))
	}
	if err := dirInfoOK(fi); err != nil {
		return nil, err
	}
	openStep("dir")
	d, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("%s could not be opened", filepath.Base(dir))
	}
	if st, err := d.Stat("."); err != nil || !os.SameFile(fi, st) || dirInfoOK(st) != nil {
		_ = d.Close()
		return nil, fmt.Errorf("%s changed while it was opened", filepath.Base(dir))
	}
	return d, nil
}

// openIn opens name in d to read, as openLedger does: a missing file is nil,
// and anything but a regular file of the kernel's user, or a file that
// changes while it is opened, is an error.
func openIn(d *os.Root, name string) (*os.File, error) {
	before, err := d.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("%s could not be looked at", name)
	}
	if err := ledgerFileOK(before); err != nil {
		return nil, err
	}
	openStep("open")
	f, err := d.Open(name)
	if err != nil {
		return nil, fmt.Errorf("%s could not be opened", name)
	}
	st, err := f.Stat()
	if err == nil {
		err = ledgerFileOK(st)
	}
	openStep("opened")
	if err == nil {
		if now, lerr := d.Lstat(name); lerr != nil || !os.SameFile(now, st) || !os.SameFile(before, st) {
			err = fmt.Errorf("%s changed while it was opened", name)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// openRace, set only by tests, is called at each step of openDir and openIn
// where what was looked at may change before it is opened or after. No file
// of the build sets it (TestOpenRace_SetOnlyByTests), so there it stays nil.
var openRace func(step string)

func openStep(step string) {
	if openRace != nil {
		openRace(step)
	}
}

// syncDir makes a new name in dir last a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// openToAppend opens the ledger to append, creating it; openLedger checks it.
func (l *ReviewLedger) openToAppend() (*os.File, error) {
	return os.OpenFile(filepath.Join(l.dir, reviewsName), os.O_WRONLY|os.O_APPEND|os.O_CREATE|noFollow, 0o600)
}

// openLedger opens a file of the ledger's, to read, or with write, which opens
// path to append and creates it. It refuses a link, anything but a regular
// file, a file in a directory that dirOK refuses, missing or not, and a file
// that anyone but the kernel's user owns or may read or write. To read, a
// missing file in a directory that dirOK takes is (nil, false, nil), and so is
// any file of a directory that is not there at all, as on a host that has not
// kept one yet: nothing can be read from it. A directory that is there but
// refused is an error, whatever it holds.
func openLedger(path string, write func() (*os.File, error)) (f *os.File, created bool, err error) {
	appendTo := write != nil
	if err := dirOK(filepath.Dir(path)); err != nil {
		if _, lerr := os.Lstat(filepath.Dir(path)); !appendTo && errors.Is(lerr, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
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
		f, err = write()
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
	case !ownedByMe(fi) || fi.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("%s is not the kernel user's own, or others may read or write it", fi.Name())
	}
	return nil
}

// approvalFor is the verdict that approves head as pull request pr of repo and
// still counts at now, or nil. A verdict binds to all three: it never stands
// for another pull request, another repository or another commit. It counts
// for MaxReviewAge after it was recorded, while it is not withdrawn, and while
// the grant that wrote it still holds the scope it held then (heldAt), so that
// a scope taken back or lapsed takes back what was recorded under it. A
// withdraw takes back its verdict and every verdict for the same pull request
// and head recorded before it; one recorded after it counts again.
func approvalFor(recs []ReviewRecord, grants []ScopeGrant, live func(string) bool, repo string, pr int, head string, now time.Time) *ReviewRecord {
	if live == nil {
		return nil
	}
	of := func(r *ReviewRecord) bool { return strings.EqualFold(r.Repo, repo) && r.PR == pr && r.HeadSHA == head }
	verdicts := map[string]*ReviewRecord{}
	cut := -1 // the last withdraw of a verdict for this pull request and head
	for i := range recs {
		r := &recs[i]
		if r.Kind == ReviewKind {
			verdicts[r.ID] = r
		} else if v := verdicts[r.Withdraws]; v != nil && of(v) {
			cut = i
		}
	}
	for i := len(recs) - 1; i > cut; i-- {
		r := &recs[i]
		// heldAt refuses a record from after now as well.
		if r.Kind == ReviewKind && of(r) &&
			r.Final == ReviewFinal && r.Base == ReviewBase && now.Sub(r.RecordedAt) < MaxReviewAge &&
			heldAt(grants, r.GrantID, r.RecordedAt, now) && live(r.GrantID) {
			return r
		}
	}
	return nil
}
