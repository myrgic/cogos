package kernelrestart

// The review scope is how a connector grant comes to hold review:record, the
// scope record_review needs. The owner gives it to one OAuth grant, named by
// its id, for at most 30 days, with `cogos review-scope` run on the kernel's
// host as the kernel's user, and takes it back the same way. Nothing on the
// network reaches it: the file lies beside the review ledger and the builds.
// A scope past its expiry counts for nothing, taken back or not, and so do the
// review records its grant wrote under it (approvalFor). The grant's own
// scopes, which the authorization server issues, are left as they are.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	ReviewScope = "review:record"
	// MaxReviewScopeFor is the longest the scope may be given for.
	MaxReviewScopeFor = 30 * 24 * time.Hour

	reviewScopeName      = "review-scope.json"
	maxReviewScopeBytes  = 64 << 10
	maxReviewScopeGrants = 32
)

var oauthGrantIDRe = regexp.MustCompile(`^oag-[0-9a-f]{16}$`)

// ScopeGrant is the scope given to one grant, until ExpiresAt.
type ScopeGrant struct {
	GrantID   string    `json:"grant_id"`
	Scope     string    `json:"scope"`
	GrantedAt time.Time `json:"granted_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type reviewScopeFile struct {
	Grants []ScopeGrant `json:"grants"`
}

// ReviewScopes is the review scope of one installation.
type ReviewScopes struct{ dir string }

// NewReviewScopes is the review scope of the installation at root. It creates
// nothing.
func NewReviewScopes(root string) *ReviewScopes {
	return &ReviewScopes{dir: filepath.Join(root, ".restarts")}
}

func (s *ReviewScopes) path() string { return filepath.Join(s.dir, reviewScopeName) }

// Holds reports whether grantID holds the scope at now. A file that does not
// read back whole is an error, and holds nothing.
func (s *ReviewScopes) Holds(grantID string, now time.Time) (bool, error) {
	gs, err := s.read()
	return err == nil && heldAt(gs, grantID, now, now), err
}

// heldAt reports whether grant held the scope at at and holds that same entry
// still at now. An entry given in the future, or reaching further than
// MaxReviewScopeFor past now, holds nothing.
func heldAt(gs []ScopeGrant, grant string, at, now time.Time) bool {
	for _, g := range gs {
		if g.GrantID == grant && !at.Before(g.GrantedAt) && !now.Before(at) && now.Before(g.ExpiresAt) &&
			!g.ExpiresAt.After(now.Add(MaxReviewScopeFor)) {
			return true
		}
	}
	return false
}

// Give gives grantID the scope from now for d, at most MaxReviewScopeFor. It
// replaces what that grant held, and drops what has lapsed, so a review that
// grant recorded before no longer counts. That rests on now coming after every
// record the grant wrote, so it is refused unless now is after each of them,
// and after the grant's entry there: a clock that stepped back must not give a
// scope that an older record falls under, revoked in between or not.
func (s *ReviewScopes) Give(grantID string, d time.Duration, now time.Time) (ScopeGrant, error) {
	switch {
	case !oauthGrantIDRe.MatchString(grantID):
		return ScopeGrant{}, errors.New("the grant id must be oag- and 16 hex digits")
	case d <= 0 || d > MaxReviewScopeFor:
		return ScopeGrant{}, fmt.Errorf("the scope is given for more than nothing and at most %d days", int(MaxReviewScopeFor.Hours()/24))
	}
	// To the nanosecond: a scope taken back and given again must not bring back
	// a record written under the entry before.
	g := ScopeGrant{GrantID: grantID, Scope: ReviewScope, GrantedAt: now.UTC()}
	g.ExpiresAt = g.GrantedAt.Add(d)
	_, err := s.change(now, grantID, func(all, gs []ScopeGrant) ([]ScopeGrant, error) {
		last := time.Time{}
		for _, e := range all {
			if e.GrantID == grantID {
				last = maxTime(last, e.GrantedAt)
			}
		}
		recs, _, err := readReviews(filepath.Join(s.dir, reviewsName))
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if r.GrantID == grantID {
				last = maxTime(last, r.RecordedAt)
			}
		}
		if !g.GrantedAt.After(last) {
			return nil, fmt.Errorf("the clock reads %s, not after %s, when the scope or a record of this grant was last given or made; give it once the clock is past that",
				g.GrantedAt.Format(time.RFC3339Nano), last.UTC().Format(time.RFC3339Nano))
		}
		if gs = append(gs, g); len(gs) > maxReviewScopeGrants {
			return nil, fmt.Errorf("at most %d grants hold the scope at once", maxReviewScopeGrants)
		}
		return gs, nil
	})
	return g, err
}

// Take takes the scope back from grantID at once, and reports whether it held
// it (lapsed or not).
func (s *ReviewScopes) Take(grantID string) (bool, error) {
	if !oauthGrantIDRe.MatchString(grantID) {
		return false, errors.New("the grant id must be oag- and 16 hex digits")
	}
	return s.change(time.Time{}, grantID, func(_, gs []ScopeGrant) ([]ScopeGrant, error) { return gs, nil })
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// change rewrites the file under the ledger's lock: without grantID's entries,
// without lapsed ones when now is set, then through f, which is also shown
// every entry there was. It reports whether grantID had an entry.
func (s *ReviewScopes) change(now time.Time, grantID string, f func(all, kept []ScopeGrant) ([]ScopeGrant, error)) (held bool, err error) {
	lk, err := lockDir(s.dir, true)
	if err != nil {
		return false, err
	}
	defer lk.Release()
	gs, err := s.read()
	if err != nil {
		return false, err
	}
	kept := []ScopeGrant{}
	for _, g := range gs {
		switch {
		case g.GrantID == grantID:
			held = true
		case now.IsZero() || now.Before(g.ExpiresAt):
			kept = append(kept, g)
		}
	}
	if kept, err = f(gs, kept); err != nil {
		return false, err
	}
	b, err := json.MarshalIndent(reviewScopeFile{Grants: kept}, "", "  ")
	if err != nil {
		return false, err
	}
	return held, writeFile(s.dir, reviewScopeName, append(b, '\n'))
}

// writeFile puts b in dir/name through a synced temporary file and a rename,
// and syncs dir after, so that a change lasts a crash. The caller holds the
// ledger's lock.
func writeFile(dir, name string, b []byte) error {
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, name))
	}
	if err != nil {
		return err
	}
	return syncDir(dir)
}

// The review proof setting, which of Verify's two proofs count, is kept beside
// the ledger in reviewProofName and set with `cogos review-proof` on the host:
// it is as hard to change as the ledger. No file, in a directory that the
// ledger takes (dirOK) and that holds no ledger and no scope yet, means
// ProofBoth. A directory that it refuses, or none, no file beside a ledger or a
// scope, which only a removal leaves (the first write there sets it,
// seedProof), and a file that is there but does not read back as one of the
// three values, refuse every restart.
const reviewProofName = "review-proof"

// The values of the review proof setting.
const (
	ProofBoth   = "both"
	ProofLedger = "ledger"
	ProofGitHub = "github"
)

// ValidProof reports whether p is a value of the review proof setting.
func ValidProof(p string) bool { return p == ProofBoth || p == ProofLedger || p == ProofGitHub }

// Proof is the review proof setting of the ledger's installation. Every name
// it reads is looked up through one handle on the directory that dirOK took
// (openDir), so that a directory renamed away and back, or swapped, while it
// reads cannot make a setting that is there read as missing.
func (l *ReviewLedger) Proof() (string, error) {
	// A directory that the ledger refuses holds no setting: not even the
	// default, which a missing file would mean in a directory that it takes.
	d, err := openDir(l.dir)
	if err != nil {
		return "", err
	}
	defer d.Close()
	f, err := openIn(d, reviewProofName)
	switch {
	case err != nil:
		return "", err
	case f == nil:
		for _, name := range []string{reviewsName, reviewScopeName} {
			if _, err := d.Lstat(name); !errors.Is(err, os.ErrNotExist) {
				return "", errors.New("review-proof is missing beside the review ledger")
			}
		}
		return ProofBoth, nil
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 16))
	if p, ok := strings.CutSuffix(string(b), "\n"); err == nil && ok && ValidProof(p) {
		return p, nil
	}
	return "", errors.New("review-proof does not hold both, ledger or github")
}

// SetProof sets the review proof setting to p.
func (l *ReviewLedger) SetProof(p string) error {
	if !ValidProof(p) {
		return errors.New("the review proof is both, ledger or github")
	}
	lk, err := lockDir(l.dir, true)
	if err != nil {
		return err
	}
	defer lk.Release()
	// The rename replaces whatever was there, a damaged file or a link too.
	return writeFile(l.dir, reviewProofName, []byte(p+"\n"))
}

// parseScopeFile reads the scope file as strictly as the ledger: known keys
// only, each spelled exactly and given once, values of the right type, and
// nothing after the object.
func parseScopeFile(b []byte) (reviewScopeFile, error) {
	var file reviewScopeFile
	bad := errors.New("the review scope is damaged")
	var raw struct {
		Grants []json.RawMessage `json:"grants"`
	}
	if keys, err := JSONKeys(b); err != nil || len(keys) != 1 || !keys["grants"] || strictJSON(b, &raw) != nil || raw.Grants == nil {
		return file, bad
	}
	for _, g := range raw.Grants {
		keys, err := JSONKeys(g)
		var sg ScopeGrant
		if err != nil || len(keys) != 4 || !keys["grant_id"] || !keys["scope"] || !keys["granted_at"] || !keys["expires_at"] ||
			strictJSON(g, &sg) != nil {
			return file, bad
		}
		file.Grants = append(file.Grants, sg)
	}
	return file, nil
}

// strictJSON decodes b into v, with no field v lacks and nothing after it.
func strictJSON(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("more after the object")
	}
	return nil
}

func (s *ReviewScopes) read() ([]ScopeGrant, error) { return readScopes(s.dir) }

// readScopes reads the scope file in dir; see read.
func readScopes(dir string) ([]ScopeGrant, error) {
	f, _, err := openLedger(filepath.Join(dir, reviewScopeName), nil)
	if err != nil || f == nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxReviewScopeBytes+1))
	if err != nil || len(b) > maxReviewScopeBytes {
		return nil, errors.New("the review scope could not be read, or is larger than its bound")
	}
	file, err := parseScopeFile(b)
	if err != nil {
		return nil, err
	}
	if len(file.Grants) > maxReviewScopeGrants {
		return nil, errors.New("the review scope holds too many grants")
	}
	for _, g := range file.Grants {
		if !oauthGrantIDRe.MatchString(g.GrantID) || g.Scope != ReviewScope || !g.ExpiresAt.After(g.GrantedAt) ||
			g.ExpiresAt.Sub(g.GrantedAt) > MaxReviewScopeFor {
			return nil, errors.New("the review scope holds an entry that does not add up")
		}
	}
	return file.Grants, nil
}
