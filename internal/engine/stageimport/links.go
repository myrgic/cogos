package stageimport

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/myrgic/cogos/internal/engine"
)

// ErrLinkConflict: the share-link store disagrees with the export in a way
// only a supersede or a revival could "fix" (a rotated key, a revoked key, a
// hash live on another surface), or, in production, a mirrored key the store
// does not hold. The import never supersedes, revokes or revives a link
// (§5.6 G2 last bullet, T-g), so it refuses before its first write.
var ErrLinkConflict = errors.New("stageimport: link_conflict")

const (
	linkVerified = "verified"
	linkImport   = "import"
)

type linkAction struct {
	in     engine.ShareLinkImport
	verify bool   // an expected (mirrored) link, not the guest's
	act    string // linkVerified | linkImport
}

// guestSurfacePrefix is the one surface family the import may write.
const guestSurfacePrefix = "stage/guest/"

func isGuestSurface(s string) bool { return strings.HasPrefix(s, guestSurfacePrefix) }

// planLinks decides the share-link phase against the live store, before any
// write:
//
//   - a hash already live with the same surface and metadata is verified;
//     live with other metadata, or tagged with another attempt, refuses;
//   - a surface live under a different hash refuses (a rotated key is never
//     superseded with the export's older one);
//   - a non-guest hash that a revoke event ended refuses (never revived);
//   - a missing non-guest hash refuses in production (VERIFY only) and is
//     imported by hash in a rehearsal, whose store starts empty;
//   - a missing guest hash on a free surface is imported, tagged with the
//     attempt. A guest key retired by an earlier attempt's rollback comes
//     back this way: that is the retry of §5.6, not a revival.
func (im *Importer) planLinks() ([]linkAction, error) {
	exp, err := im.ExpectedLinks()
	if err != nil {
		return nil, err
	}
	guests, err := im.GuestLinks()
	if err != nil {
		return nil, err
	}
	attempt := im.J.Header.Attempt
	var plan []linkAction
	check := func(in engine.ShareLinkImport, verify bool) error {
		guest := isGuestSurface(in.Surface)
		if l, ok := im.K.Links.ResolveHash(in.IntegrityHash); ok {
			if l.Surface != in.Surface || l.Kind != in.Kind || l.Actor != in.Actor || l.Role != in.Role {
				return fmt.Errorf("%w: %s: its key is live with different metadata (surface %s)", ErrLinkConflict, in.Surface, l.Surface)
			}
			if l.Attempt != "" && l.Attempt != attempt {
				return fmt.Errorf("%w: %s is live from attempt %s", ErrStaleGlobalUnits, in.Surface, l.Attempt)
			}
			plan = append(plan, linkAction{in: in, verify: verify, act: linkVerified})
			return nil
		}
		if cur, ok := im.K.Links.LiveOnSurface(in.Surface); ok && cur.IntegrityHash != in.IntegrityHash {
			return fmt.Errorf("%w: %s is live under a different key than the export's (rotated?); the import never supersedes a link", ErrLinkConflict, in.Surface)
		}
		if !guest && im.K.Links.WasRevoked(in.IntegrityHash) {
			return fmt.Errorf("%w: %s: the export's key was revoked; the import never revives a link", ErrLinkConflict, in.Surface)
		}
		if !guest && im.Opt.Production {
			return fmt.Errorf("%w: %s: the export's key is not in the share-link store; production verifies mirrored keys and never imports them", ErrLinkConflict, in.Surface)
		}
		plan = append(plan, linkAction{in: in, verify: verify, act: linkImport})
		return nil
	}
	for _, s := range sortedKeys(exp) {
		if err := check(exp[s], true); err != nil {
			return nil, err
		}
	}
	for _, s := range sortedKeys(guests) {
		if !isGuestSurface(s) {
			return nil, fmt.Errorf("%w: guest link on surface %s", ErrLinkConflict, s)
		}
		if err := check(guests[s], false); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

func shareLinksLedgerPath(root string) string {
	return filepath.Join(root, ".cog", "ledger", engine.ShareLinksLedgerBucket, "events.jsonl")
}

// linkLedgerLines counts the non-empty lines of the share-link bucket.
func linkLedgerLines(root string) (int, error) {
	f, err := os.Open(shareLinksLedgerPath(root))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	n := 0
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) > 0 {
			n++
		}
	}
	return n, sc.Err()
}

// LinkEvents is what the share-link bucket recorded after an attempt began.
type LinkEvents struct {
	Revoked        int      `json:"revoked"`
	Superseded     int      `json:"superseded"`
	IssuedGuest    int      `json:"issued_guest"`
	IssuedNonGuest []string `json:"issued_non_guest,omitempty"` // surfaces
}

// linkEventsSince reads the share-link bucket after its first seq lines.
func linkEventsSince(root string, seq int) (LinkEvents, error) {
	var ev LinkEvents
	f, err := os.Open(shareLinksLedgerPath(root))
	if err != nil {
		if os.IsNotExist(err) {
			return ev, nil
		}
		return ev, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	n := 0
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		n++
		if n <= seq {
			continue
		}
		var env struct {
			HashedPayload struct {
				Type string         `json:"type"`
				Data map[string]any `json:"data"`
			} `json:"hashed_payload"`
		}
		if json.Unmarshal(sc.Bytes(), &env) != nil {
			continue
		}
		d := env.HashedPayload.Data
		surface, _ := d["surface"].(string)
		switch env.HashedPayload.Type {
		case "identity.share.revoked":
			ev.Revoked++
		case "identity.share.issued":
			if s, _ := d["superseded_link_id"].(string); s != "" {
				ev.Superseded++
			}
			if isGuestSurface(surface) {
				ev.IssuedGuest++
			} else {
				ev.IssuedNonGuest = append(ev.IssuedNonGuest, surface)
			}
		}
	}
	sort.Strings(ev.IssuedNonGuest)
	return ev, sc.Err()
}

// ---------------------------------------------------------------- enroll records (§5.6)

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// enrollID8 is the 8-hex id of an enroll record: the first 8 hex of its key
// when the key is already a sha256 (Python keys the file by the token's
// hash), else of the key's sha256. The token itself never comes over.
func enrollID8(key string) string {
	if hex64.MatchString(key) {
		return key[:8]
	}
	return sha256hex([]byte(key))[:8]
}

// EnrollRecord is one connector-enroll.json record as imported.
type EnrollRecord struct {
	ID8       string `json:"id8"`
	State     string `json:"state"`
	TS        any    `json:"ts,omitempty"`
	Principal string `json:"principal,omitempty"`
}

// EnrollRecords turns connector-enroll.json into enroll history: state, ts
// and principal per record, under an 8-hex id. A pending record becomes
// expired (no enroll token is carried over, §6). Any other field is dropped.
func EnrollRecords(raw []byte) ([]byte, error) {
	var in map[string]map[string]json.RawMessage
	if err := decodeNumber(raw, &in); err != nil {
		return nil, err
	}
	out := make([]EnrollRecord, 0, len(in))
	for _, k := range sortedKeys(in) {
		r := in[k]
		var rec EnrollRecord
		rec.ID8 = enrollID8(k)
		_ = json.Unmarshal(r["state"], &rec.State)
		_ = json.Unmarshal(r["principal"], &rec.Principal)
		if ts, ok := r["ts"]; ok {
			var n json.Number
			if decodeNumber(ts, &n) == nil {
				rec.TS = n
			}
		}
		if rec.State == "pending" {
			rec.State = "expired"
		}
		out = append(out, rec)
	}
	return json.Marshal(map[string]any{"enroll_history": out})
}

// ---------------------------------------------------------------- side-store key check

// keyFieldNames are the field names that carry a credential. A value under
// one must be a vault reference (VAULTREF[...]), a REDACTED marker, a
// {vault: ...} reference object, or empty. Names ending _hash are hashes and
// are not key fields.
var keyFieldNames = map[string]bool{
	"key": true, "token": true, "secret": true, "password": true, "passwd": true, "api_key": true,
	"apikey": true, "bearer": true, "cookie": true, "webhook_secret": true, "client_secret": true,
	"access_token": true, "refresh_token": true, "home_key": true, "room_key": true, "member_key": true,
	"secret_value": true, "private_key": true, "credential": true, "credentials": true,
}

func isKeyField(name string, file string) bool {
	n := strings.ToLower(name)
	if strings.HasSuffix(n, "_hash") || strings.HasSuffix(n, "sha256") {
		return false
	}
	if keyFieldNames[n] {
		return true
	}
	if file == "secret-reveals.json" && (n == "value" || n == "plaintext") {
		return true
	}
	return strings.HasSuffix(n, "_key") || strings.HasSuffix(n, "_token") || strings.HasSuffix(n, "_secret")
}

func refValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		if x == "" || strings.HasPrefix(x, "REDACTED") {
			return true
		}
		_, ok := vaultName(x)
		return ok
	case map[string]any:
		s, ok := x["vault"].(string)
		return ok && s != ""
	}
	return false
}

// The raw shapes of the two Stage credentials Python mints, exactly:
//
//   - a CW- binding id is "CW-" + secrets.token_hex(2).upper()
//     (stage-python mcp_connector.py, both mint sites): CW- and 4 uppercase
//     hex digits, as a whole word;
//   - a guest connector key is KEY_PREFIX + secrets.token_urlsafe(24)
//     (guest_connector.py, KEY_PREFIX "gk_"): gk_ and 32 base64url
//     characters, as a whole token.
//
// Free text (a diff hunk, a recorded command) is scanned too, so a real id
// pasted into one still refuses; a mention that only looks alike (CW- and
// letters that are not 4 hex digits, a short gk_ word) does not.
const (
	cwBodyLen = 4  // token_hex(2), uppercased
	gkBodyLen = 32 // token_urlsafe(24): base64url of 24 bytes, unpadded
)

func isWordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isB64URLByte(b byte) bool { return isWordByte(b) || b == '-' }

func isUpperHexByte(b byte) bool { return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'F') }

// rawTokenCount counts the real-shaped CW- ids and gk_ keys in b. Every
// occurrence of each prefix is judged on its own (overlapping text such as
// "CW-CW-0A1B" is not skipped): the byte before must not continue a word,
// and the body must be exactly the minted shape, ending where the word ends.
func rawTokenCount(b []byte) int {
	n := 0
	for i := 0; ; {
		j := bytes.Index(b[i:], []byte("CW-"))
		if j < 0 {
			break
		}
		at := i + j
		i = at + 1
		if at > 0 && isWordByte(b[at-1]) {
			continue
		}
		body := at + 3
		end := body
		for end < len(b) && isWordByte(b[end]) {
			end++
		}
		if end-body != cwBodyLen {
			continue
		}
		ok := true
		for _, c := range b[body:end] {
			ok = ok && isUpperHexByte(c)
		}
		if ok {
			n++
		}
	}
	for i := 0; ; {
		j := bytes.Index(b[i:], []byte("gk_"))
		if j < 0 {
			break
		}
		at := i + j
		i = at + 1
		if at > 0 && isB64URLByte(b[at-1]) {
			continue
		}
		end := at + 3
		for end < len(b) && isB64URLByte(b[end]) {
			end++
		}
		if end-at-3 == gkBodyLen {
			n++
		}
	}
	return n
}

// containsRawToken reports whether s holds a real-shaped CW- id or gk_ key.
func containsRawToken(s string) bool { return rawTokenCount([]byte(s)) > 0 }

// errSchemaNameRe is a map key an error may name: a lowercase schema word.
var errSchemaNameRe = regexp.MustCompile(`^[a-z][a-z_]{0,40}$`)

// errSeg is a map key as an error path shows it: a lowercase schema word
// stays, anything else (an id, a hash, a token, a store keyed by a secret)
// becomes "*", so no value can reach an error through a path.
func errSeg(k string) string {
	if errSchemaNameRe.MatchString(k) {
		return k
	}
	return "*"
}

// urlKeyRe finds a key carried in a URL: a key/token query parameter or a
// /r/, /k/, /h/ key path segment, whose value is not a vault reference.
var urlKeyRe = regexp.MustCompile(`(?i)([?&](key|token|k)=|/(r|k|h)/)([^&\s"'/]+)`)

func checkURLText(file, s string) error {
	for _, m := range urlKeyRe.FindAllStringSubmatch(s, -1) {
		if v := m[4]; v != "" && !strings.HasPrefix(v, "VAULTREF[") && !strings.HasPrefix(v, "REDACTED") {
			return fmt.Errorf("%w: %s carries a key in a URL", ErrRawKey, file)
		}
	}
	return nil
}

// urlSettingFiles are the side stores whose strings are URLs or carry
// webhook URLs, so a key inside a URL is looked for in every string.
var urlSettingFiles = map[string]bool{"front-door-published.json": true, "mcp_events.json": true}

// walkKeyFields checks every key-bearing field under v, and in a URL setting
// file every string.
func walkKeyFields(file, path string, v any) error {
	switch x := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(x) {
			if isKeyField(k, file) && !refValue(x[k]) {
				return fmt.Errorf("%w: %s %s%s is not a VAULTREF[...] or REDACTED", ErrRawKey, file, path, errSeg(k))
			}
			if err := walkKeyFields(file, path+errSeg(k)+".", x[k]); err != nil {
				return err
			}
		}
	case []any:
		for i, e := range x {
			if err := walkKeyFields(file, fmt.Sprintf("%s%d.", path, i), e); err != nil {
				return err
			}
		}
	case string:
		if urlSettingFiles[file] {
			if err := checkURLText(file, x); err != nil {
				return err
			}
		}
	}
	return nil
}

// CheckSideStores refuses (ErrRawKey) a side store that carries a raw key:
// a key-bearing field whose value is not a vault reference, a raw CW- id or
// gk_ key anywhere in the file, or a key in a URL (front-door, url and the
// published front door). Values are never put in the error.
func CheckSideStores(src *Source) error {
	for _, name := range sideFiles {
		raw, err := os.ReadFile(filepath.Join(src.Dir, name))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if rawTokenCount(raw) > 0 {
			return fmt.Errorf("%w: %s holds a raw CW- binding id or gk_ guest key", ErrRawKey, name)
		}
		switch {
		case name == "front-door" || name == "url":
			if err := checkURLText(name, string(raw)); err != nil {
				return err
			}
		case strings.HasSuffix(name, ".jsonl"):
			for i, line := range bytes.Split(raw, []byte("\n")) {
				if len(bytes.TrimSpace(line)) == 0 {
					continue
				}
				var v any
				if err := json.Unmarshal(line, &v); err != nil {
					return fmt.Errorf("%w: %s line %d is not JSON, so it cannot be checked for keys", ErrRawKey, name, i+1)
				}
				if err := walkKeyFields(name, fmt.Sprintf("line %d ", i+1), v); err != nil {
					return err
				}
			}
		default:
			var v any
			if err := json.Unmarshal(raw, &v); err != nil {
				return fmt.Errorf("%w: %s is not JSON, so it cannot be checked for keys", ErrRawKey, name)
			}
			// connector-enroll.json is keyed by the token's hash and is
			// imported as records only (EnrollRecords); its map keys are
			// not values, so they are not judged as one here.
			if err := walkKeyFields(name, "", v); err != nil {
				return err
			}
		}
	}
	return nil
}
