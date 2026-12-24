package reviewshadow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"
	"time"
)

// Identity of every record this package writes or accepts.
const (
	Schema   = "cog.review.verdict/v1"
	Status   = "prototype"
	Workflow = "blind-review"
)

// Verdict is the reviewer's decision word. Only these four exist.
type Verdict string

const (
	Approve        Verdict = "APPROVE"
	RequestChanges Verdict = "REQUEST_CHANGES"
	Comment        Verdict = "COMMENT"
	Blocking       Verdict = "BLOCKING"
)

// Provenance says how a verdict came to be.
type Provenance string

const (
	// FromReviewer is a verdict a named reviewer model produced.
	FromReviewer Provenance = "reviewer"
	// FromMechanical is a verdict deterministic checks produced.
	FromMechanical Provenance = "mechanical"
	// Materialized is a verdict written down without a reviewer behind it.
	Materialized Provenance = "materialized"
	// Unreviewed is the fail-closed answer: nothing could be proved.
	Unreviewed Provenance = "unreviewed"
)

// Source names the reader that produced a record.
type Source string

const (
	SourceLocal  Source = "local"
	SourceGitHub Source = "github"
)

var (
	verdicts    = map[Verdict]bool{Approve: true, RequestChanges: true, Comment: true, Blocking: true}
	provenances = map[Provenance]bool{FromReviewer: true, FromMechanical: true, Materialized: true, Unreviewed: true}
	sources     = map[Source]bool{SourceLocal: true, SourceGitHub: true}
	shaRe       = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// blockingSeverities are finding severities that forbid an approval.
var blockingSeverities = map[string]bool{"blocking": true, "critical": true, "major": true}

// Finding is one piece of evidence. Severity is normalized by NormalizeSeverity.
type Finding struct {
	File     string `json:"file,omitempty"`
	Line     string `json:"line,omitempty"`
	Issue    string `json:"issue"`
	Scenario string `json:"scenario,omitempty"`
	Severity string `json:"severity,omitempty"`
}

// Record is one verdict on one head, from one source.
type Record struct {
	Schema   string `json:"schema"`
	Status   string `json:"status"`
	Workflow string `json:"workflow"`
	Source   Source `json:"source"`
	Runner   string `json:"runner"`
	Head     string `json:"head"`
	// PR, Base and BaseRef say which pull request and base the head was
	// judged against (set by the runner; empty on older records).
	PR             int        `json:"pr,omitempty"`
	Base           string     `json:"base,omitempty"`
	BaseRef        string     `json:"base_ref,omitempty"`
	Verdict        Verdict    `json:"verdict"`
	Evidence       []Finding  `json:"evidence"`
	Model          string     `json:"model,omitempty"`
	Harness        string     `json:"harness"`
	At             time.Time  `json:"at"`
	Scope          string     `json:"scope"`
	Provenance     Provenance `json:"provenance"`
	Escalate       bool       `json:"escalate"`
	Reviewers      []string   `json:"reviewers,omitempty"`
	AuthorFamily   string     `json:"author_family,omitempty"`
	ReviewerFamily string     `json:"reviewer_family,omitempty"`
}

// Unrated is the severity of a finding whose source gives none. The live
// cog-review gate rates nothing, so its findings are unrated; a local record
// may not use it (Validate refuses that).
const Unrated = "unrated"

// NormalizeSeverity maps the severity words reviewers use onto four levels,
// plus Unrated for an empty word. An unknown word is "blocking", so a word
// nobody planned for can never let an approval through.
func NormalizeSeverity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", Unrated:
		return Unrated
	case "blocking", "blocker", "critical":
		return "blocking"
	case "major", "high":
		return "major"
	case "minor", "medium":
		return "minor"
	case "nit", "low", "suggestion", "info":
		return "nit"
	}
	return "blocking"
}

// NormalizeHead lowercases and trims a commit id.
func NormalizeHead(h string) string { return strings.ToLower(strings.TrimSpace(h)) }

// Validate reports whether a record is well formed. It does not decide
// whether the record passes; Passes does that.
func (r Record) Validate() error {
	var errs []error
	if r.Schema != Schema {
		errs = append(errs, fmt.Errorf("schema %q, want %q", r.Schema, Schema))
	}
	if r.Status != Status {
		errs = append(errs, fmt.Errorf("status %q, want %q", r.Status, Status))
	}
	if r.Workflow != Workflow {
		errs = append(errs, fmt.Errorf("workflow %q, want %q", r.Workflow, Workflow))
	}
	if r.Base != "" && !shaRe.MatchString(r.Base) {
		errs = append(errs, fmt.Errorf("base %q is not a full commit", r.Base))
	}
	if r.PR < 0 {
		errs = append(errs, fmt.Errorf("pull request number %d", r.PR))
	}
	if !sources[r.Source] {
		errs = append(errs, fmt.Errorf("unknown source %q", r.Source))
	}
	if !shaRe.MatchString(r.Head) {
		errs = append(errs, fmt.Errorf("head %q is not a full lowercase commit id", r.Head))
	}
	if !verdicts[r.Verdict] {
		errs = append(errs, fmt.Errorf("unknown verdict %q", r.Verdict))
	}
	if !provenances[r.Provenance] {
		errs = append(errs, fmt.Errorf("unknown provenance %q", r.Provenance))
	}
	if strings.TrimSpace(r.Harness) == "" {
		errs = append(errs, errors.New("harness is empty"))
	}
	if strings.TrimSpace(r.Runner) == "" {
		errs = append(errs, errors.New("runner is empty"))
	}
	if strings.TrimSpace(r.Scope) == "" {
		errs = append(errs, errors.New("scope is empty"))
	}
	if r.At.IsZero() {
		errs = append(errs, errors.New("at is not set"))
	}
	if r.Provenance == FromReviewer && strings.TrimSpace(r.Model) == "" {
		errs = append(errs, errors.New("a reviewer verdict needs a named model"))
	}
	if r.Evidence == nil {
		errs = append(errs, errors.New("evidence is missing (use an empty list)"))
	}
	if r.Source == SourceLocal {
		for i, f := range r.Evidence {
			if NormalizeSeverity(f.Severity) == Unrated {
				errs = append(errs, fmt.Errorf("evidence[%d]: a local finding needs a severity", i))
			}
		}
	}
	return errors.Join(errs...)
}

// Normalize applies the rules every record obeys, whatever its source:
// an escalated APPROVE becomes COMMENT, and an APPROVE carrying a finding at
// blocking or major severity becomes REQUEST_CHANGES.
func (r Record) Normalize() Record {
	ev := make([]Finding, len(r.Evidence))
	for i, f := range r.Evidence {
		f.Severity = NormalizeSeverity(f.Severity)
		ev[i] = f
	}
	r.Evidence = ev
	r.Head = NormalizeHead(r.Head)
	if r.Verdict == Approve {
		for _, f := range r.Evidence {
			if blockingSeverities[f.Severity] {
				r.Verdict = RequestChanges
				break
			}
		}
	}
	if r.Verdict == Approve && r.Escalate {
		r.Verdict = Comment
	}
	return r
}

// FromLocal reads a record written by the local kernel reviewer. It is
// strict: unknown fields, keys spelled other than exactly as the record's
// json tags, duplicate keys, anything after the one object, a materialized
// verdict, or any validation failure is an error, never a softer record.
func FromLocal(raw []byte) (Record, error) {
	if err := checkKeys(raw); err != nil {
		return Record{}, fmt.Errorf("reviewshadow: local record: %w", err)
	}
	// escalate defaults to false when left out, and false is the value that
	// lets an APPROVE stand, so a local record must say it outright.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return Record{}, fmt.Errorf("reviewshadow: local record: %w", err)
	}
	if v, ok := keys["escalate"]; !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		return Record{}, errors.New("reviewshadow: local record: escalate must be present and true or false")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var r Record
	if err := dec.Decode(&r); err != nil {
		return Record{}, fmt.Errorf("reviewshadow: local record: %w", err)
	}
	// More() is false on a stray closing bracket, so only io.EOF proves
	// nothing follows the object.
	if _, err := dec.Token(); err != io.EOF {
		return Record{}, errors.New("reviewshadow: local record: trailing data")
	}
	if r.Source != SourceLocal {
		return Record{}, fmt.Errorf("reviewshadow: local record has source %q", r.Source)
	}
	if r.Provenance == Materialized {
		return Record{}, errors.New("reviewshadow: local record is materialized; it has no reviewer behind it")
	}
	if r.Evidence == nil {
		return Record{}, errors.New("reviewshadow: local record: evidence is missing")
	}
	// Validate the record as written, before Normalize can tidy it (an
	// uppercase head, say), and again after.
	if err := r.Validate(); err != nil {
		return Record{}, fmt.Errorf("reviewshadow: local record: %w", err)
	}
	r = r.Normalize()
	if err := r.Validate(); err != nil {
		return Record{}, fmt.Errorf("reviewshadow: local record: %w", err)
	}
	return r, nil
}

// Passes reports whether a record approves exactly head and is no older than
// maxAge at now. It never panics and fails closed on anything malformed.
func Passes(r Record, head string, maxAge time.Duration, now time.Time) bool {
	if maxAge <= 0 {
		return false
	}
	if r.Validate() != nil {
		return false
	}
	h := NormalizeHead(head)
	if !shaRe.MatchString(h) || r.Head != h {
		return false
	}
	n := r.Normalize()
	if n.Verdict != Approve || n.Escalate {
		return false
	}
	// A blind review needs a blind reviewer: mechanical checks alone, or a
	// verdict nobody produced, never pass.
	if n.Provenance != FromReviewer {
		return false
	}
	for _, f := range n.Evidence {
		if blockingSeverities[f.Severity] {
			return false
		}
	}
	age := now.Sub(n.At)
	return age >= 0 && age <= maxAge
}

// checkKeys walks the first JSON value in raw and refuses a duplicate key in any object, and any
// key in a Record or Finding object that is not spelled exactly as one of the
// type's json tags. encoding/json alone takes the last of two duplicates and
// matches keys case-insensitively.
func checkKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return walkJSON(dec, reflect.TypeOf(Record{}), "$")
}

var timeType = reflect.TypeOf(time.Time{})

// jsonFields maps the json tag names of a struct type to their field types.
// A type that is not a tagged struct (time.Time included) has none.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	if t == nil || t.Kind() != reflect.Struct || t == timeType {
		return nil
	}
	out := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		out[name] = f.Type
	}
	return out
}

// walkJSON reads one JSON value from dec, expecting type t (nil when no Go
// type is known for it).
func walkJSON(dec *json.Decoder, t reflect.Type, path string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		fields := jsonFields(t)
		if fields == nil {
			return fmt.Errorf("%s: unexpected object", path)
		}
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return err
			}
			k, _ := kt.(string)
			if seen[k] {
				return fmt.Errorf("%s: duplicate key %q", path, k)
			}
			seen[k] = true
			ft, ok := fields[k]
			if !ok {
				return fmt.Errorf("%s: key %q is not a field of this record", path, k)
			}
			if err := walkJSON(dec, ft, path+"."+k); err != nil {
				return err
			}
		}
		_, err := dec.Token() // the closing '}'
		return err
	case json.Delim('['):
		var elem reflect.Type
		if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			elem = t.Elem()
		}
		for i := 0; dec.More(); i++ {
			if err := walkJSON(dec, elem, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		_, err := dec.Token() // the closing ']'
		return err
	}
	return nil
}
