// stage_callsigns.go — callsigns, and the stamp every connector write carries.
//
// Several interfaces can share one connector sign-in, and so one seat: a room
// then shows them all as the same speaker. A callsign tells them apart. It is
// the name this node gives one (seat, session) pair, like a nickname on a chat
// server, where session is the value the interface passes to attach_room. The
// names are declared, in .cog/config/stage-callsigns.hcl:
//
//	callsign "Laptop" {
//	  seat    = "cog-duet" # a registered connector seat
//	  session = "laptop"   # what that interface attaches with
//	}
//
// A session that is not listed has no callsign and posts as before. The file
// is read again for every write, so a change takes effect without a restart.
// One bad entry refuses the whole file: a line then has no callsign, and is
// written all the same.
//
// A callsign is a label. It grants nothing, and it proves nothing: any
// interface on that sign-in can attach with another's session value.
//
// The stamp is the record of where a write's identity came from, stored once
// with the line or card and never rewritten, so a later change of the list
// does not change what an older line says of its sender:
//
//	door           "oauth", "share-link" or "guest": how the caller got in
//	principal      whom the sign-in acts for (oauth)
//	seat           the registered client's name (oauth); absent for claude.ai's
//	               own client, which has none
//	sign_in        which sign-in it was (oauth): stageSignIn of its grant
//	link, actor    the share link and its actor (share-link)
//	session        what the interface said of itself when it attached
//	callsign       the name the list gave that seat and session
//	callsign_from  {list, sha256}: the file the callsign came from, as it stood
//
// All but session and callsign come from the door that admitted the caller. A
// worker's result line and card carry the stamp of who started the worker.
//
// Everyone who can read the room can read the stamp, over these tools and over
// the kernel's own room and run routes, so nothing in it may be a sign-in's id.
package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/myrgic/cogos/internal/nodedecl"
)

// stageCallsignsPath is the declaration file, relative to the workspace root.
const stageCallsignsPath = ".cog/config/stage-callsigns.hcl"

const (
	stageCallsignMax        = 40  // characters
	stageCallsignSessionMax = 256 // bytes, as ConnectorBindingStore.Mint
)

// The stamp's door values. A share link's is its origin.kind.
const (
	stageDoorOAuth = "oauth"
	stageDoorGuest = "guest"
)

var stageCallsignDeclLine = regexp.MustCompile(`stage-callsigns\.hcl:(\d+),`)

type stageCallsignKey struct{ seat, session string }

// stageCallsignList is the declared list. The nil list names nobody.
type stageCallsignList struct {
	names  map[stageCallsignKey]string
	digest string // sha256 of the file, hex
}

// name is the callsign of a seat's session, "" when the list has none.
func (l *stageCallsignList) name(seat, session string) string {
	if l == nil || seat == "" || session == "" {
		return ""
	}
	return l.names[stageCallsignKey{seat, session}]
}

type stageCallsignFile struct {
	Callsigns []stageCallsignDecl `hcl:"callsign,block"`
}

type stageCallsignDecl struct {
	Name    string `hcl:"name,label"`
	Seat    string `hcl:"seat"`
	Session string `hcl:"session"`
}

// loadStageCallsigns reads the list under root. An absent file is no list and
// no error. An error names the entry by its place in the file, never by a
// value.
func loadStageCallsigns(root string) (*stageCallsignList, error) {
	path := filepath.Join(root, filepath.FromSlash(stageCallsignsPath))
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var d stageCallsignFile
	f, err := nodedecl.Parse(raw, path)
	if err == nil {
		err = f.Root().Decode(&d)
	}
	if err != nil {
		// An HCL error can quote the file: only the line it points at is kept.
		if m := stageCallsignDeclLine.FindStringSubmatch(err.Error()); m != nil {
			return nil, fmt.Errorf("line %s: not a valid callsign declaration", m[1])
		}
		return nil, errors.New("not a valid callsign declaration")
	}
	list := &stageCallsignList{names: make(map[stageCallsignKey]string, len(d.Callsigns)), digest: sha256Hex(string(raw))}
	taken := stageCallsignReserved()
	for i, c := range d.Callsigns {
		if !stageCallsignOK(c.Name) {
			return nil, fmt.Errorf("callsign %d: a name is 1 to %d letters, digits, spaces and . _ ' ( ) -, starting with a letter or digit", i+1, stageCallsignMax)
		}
		fold := stageCallsignFold(c.Name)
		if taken[fold] {
			return nil, fmt.Errorf("callsign %d: the name is used twice, or is one the Stage already uses for a seat or a speaker", i+1)
		}
		taken[fold] = true
		if !slices.Contains(stageCallsignSeats(), c.Seat) {
			return nil, fmt.Errorf("callsign %d: seat is not a registered connector seat", i+1)
		}
		if c.Session == "" || c.Session != strings.TrimFunc(c.Session, pyIsSpace) || len(c.Session) > stageCallsignSessionMax {
			return nil, fmt.Errorf("callsign %d: session is 1 to %d bytes with no space around it", i+1, stageCallsignSessionMax)
		}
		key := stageCallsignKey{c.Seat, c.Session}
		if _, dup := list.names[key]; dup {
			return nil, fmt.Errorf("callsign %d: this seat and session already have a callsign", i+1)
		}
		list.names[key] = c.Name
	}
	return list, nil
}

// stageCallsignOK keeps a callsign to one short run of plain text: it stands
// inside the bracketed speaker labels Cog reads, so nothing in it may end one.
func stageCallsignOK(s string) bool {
	if n := len([]rune(s)); n == 0 || n > stageCallsignMax || strings.Contains(s, "  ") || strings.HasSuffix(s, " ") {
		return false
	}
	for i, r := range s {
		// A few letters show as nothing, such as the Hangul fillers.
		plain := (unicode.IsLetter(r) || unicode.IsDigit(r)) && !unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
		if !plain && (i == 0 || !strings.ContainsRune(" ._'()-", r)) {
			return false
		}
	}
	return stageCallsignFold(s) != ""
}

// stageCallsignFold is the form two callsigns must not share: letters and
// digits alone, lower case.
func stageCallsignFold(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// stageCallsignSeats are the seats a callsign may be given on: every
// registered client that has a seat name.
func stageCallsignSeats() []string {
	out := []string{oauthGeminiSeat}
	for _, seat := range stageOAuthSeats {
		out = append(out, seat)
	}
	return out
}

// stageCallsignReserved are the names that already mean a seat or a speaker,
// folded.
func stageCallsignReserved() map[string]bool {
	out := map[string]bool{}
	for _, s := range []string{oauthActor, stageRelayPerson, stageClaudeWeb, stageUnknownAuthor,
		"cog", "stage", "sys", "work", "worker", "room", "me", "you", "connector", stageKeyOriginKind} {
		out[stageCallsignFold(s)] = true
	}
	for _, seat := range stageCallsignSeats() {
		out[stageCallsignFold(seat)] = true
		out[stageCallsignFold(stageFrontSeats[seat])] = true
	}
	return out
}

// stageCallsigns is the server's list as it stands now; nil when there is none
// or it does not validate.
func (s *Server) stageCallsigns() *stageCallsignList {
	list, err := loadStageCallsigns(s.cfg.WorkspaceRoot)
	if err != nil {
		slog.Warn("stage: the callsign list does not validate; naming nobody", "file", stageCallsignsPath, "err", err)
		return nil
	}
	return list
}

// callsigns is the backend's list now, nil when it has no source.
func (b *StageBackend) callsigns() *stageCallsignList {
	if b.Callsigns == nil {
		return nil
	}
	return b.Callsigns()
}

// stageStamp is the stamp of a write by a through a binding attached with
// session, under list.
func (a StageAttribution) stageStamp(session string, list *stageCallsignList) map[string]any {
	st := map[string]any{}
	put := func(k, v string) {
		if v != "" {
			st[k] = v
		}
	}
	switch {
	case a.Guest != "":
		put("door", stageDoorGuest)
		put("actor", a.Guest)
	case a.Key != nil:
		put("door", stageKeyOriginKind)
		put("actor", a.Key.Actor)
		put("link", a.Key.LinkID)
	default:
		put("door", stageDoorOAuth)
		put("principal", a.Principal)
		put("seat", a.Seat)
		put("sign_in", a.SignIn)
	}
	put("session", session)
	if name := list.name(a.Seat, session); name != "" {
		put("callsign", name)
		st["callsign_from"] = map[string]any{"list": stageCallsignsPath, "sha256": list.digest}
	}
	return st
}

// stageSignIn is a grant as a stamp names it: the first 16 hex of the grant
// id's sha256. It tells two sign-ins on one seat apart, and the owner, who can
// list the grants, can match it to one. A grant id is 64 random bits, so nobody
// else can get from this to the id.
func stageSignIn(grantID string) string {
	if grantID == "" {
		return ""
	}
	return sha256Hex(grantID)[:16]
}

// stageStampCallsign is a stored stamp's callsign, "" when it has none.
func stageStampCallsign(stamp any) string {
	m, _ := stamp.(map[string]any)
	s, _ := m["callsign"].(string)
	return s
}
