package broker

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	uservault "github.com/myrgic/cogos/internal/plugins/bitwarden"
)

// Broker owns one user vault's session. All methods are safe for concurrent
// use. The session key lives only in this struct's memory.
type Broker struct {
	cfg   *Config
	bw    BW
	now   func() time.Time
	fpKey []byte
	audit func(map[string]any)

	mu         sync.Mutex
	session    string
	gen        int // bumps on every unlock and lock
	unlockedAt time.Time
	lastUsed   time.Time
	lastSync   time.Time

	unlockTok, unlockTokHash string
	unlockExp                time.Time
	unlockFails              int
	unlockNotBefore          time.Time

	// Unattended unlock is suppressed after an explicit lock until the next
	// request_unlock, and backs off after a failure.
	unattendedOff       bool
	unattendedNotBefore time.Time

	approvals map[string]*pending // by caller-facing approval id
}

type pending struct {
	uservault.Approval
	secret  string // in the approve page URL; never in Status
	itemKey string // idHash of the item, or the name for ensure
	extra   string // ensure: bound length and URI
	denied  bool
}

// Lifetimes and caps.
var (
	unlockTokenTTL = 5 * time.Minute
	approvalTTL    = 10 * time.Minute
	maxPending     = 8
	maxUnlockDelay = 5 * time.Minute
)

// New returns a broker. audit may be nil. The fingerprint key is loaded from
// (or created in) appdata_dir, so value hashes are stable across restarts but
// cannot be brute-forced by anyone without that file.
func New(cfg *Config, bw BW, audit func(map[string]any)) *Broker {
	if audit == nil {
		audit = func(map[string]any) {}
	}
	b := &Broker{cfg: cfg, bw: bw, now: time.Now, audit: audit, approvals: map[string]*pending{}}
	key, err := loadOrCreateKey(filepath.Join(cfg.AppDataDir, "fingerprint.key"))
	if err != nil {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
		audit(map[string]any{"event": "fingerprint_key_ephemeral", "reason": err.Error()})
	}
	b.fpKey = key
	return b
}

func loadOrCreateKey(path string) ([]byte, error) {
	if k, err := os.ReadFile(path); err == nil && len(k) == 32 {
		return k, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if b, rerr := os.ReadFile(path); rerr == nil && len(b) == 32 {
			return b, nil // lost a race with another start
		}
		return nil, err
	}
	defer f.Close()
	if _, err := f.Write(k); err != nil {
		return nil, err
	}
	return k, nil
}

// Fingerprint is the value fingerprint in the ADR-node-secret-provider shape
// (first 6 and last 4 hex), computed as HMAC-SHA256 under the broker's key so
// a short value cannot be recovered by hashing guesses.
func (b *Broker) Fingerprint(v string) string {
	m := hmac.New(sha256.New, b.fpKey)
	m.Write([]byte(v))
	h := hex.EncodeToString(m.Sum(nil))
	return h[:6] + "..." + h[len(h)-4:]
}

// idHash is a rotation-stable handle for an item (H(item id)).
func idHash(id string) string {
	sum := sha256.Sum256([]byte("cog-uservault-item:" + id))
	return "i-" + hex.EncodeToString(sum[:])[:16]
}

func token() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Handle dispatches one protocol request. It never returns a value.
func (b *Broker) Handle(ctx context.Context, req uservault.Request) uservault.Response {
	var (
		res any
		err error
	)
	switch req.Op {
	case uservault.OpStatus:
		res = b.Status(ctx)
	case uservault.OpRequestUnlock:
		res, err = b.RequestUnlock(ctx)
	case uservault.OpLock:
		res, err = b.Lock(ctx)
	case uservault.OpSync:
		res, err = b.Sync(ctx)
	case uservault.OpSearch:
		res, err = b.Search(ctx, req.Query)
	case uservault.OpDescribe:
		res, err = b.Describe(ctx, req.Item)
	case uservault.OpInject:
		req.Op = uservault.OpInject
		res, err = b.Inject(ctx, req)
	case uservault.OpDeposit:
		if b.cfg.DepositSink == "" {
			err = errors.New("no deposit_sink is declared for this vault")
			break
		}
		req.Sink = b.cfg.DepositSink
		res, err = b.Inject(ctx, req)
	case uservault.OpEnsure:
		res, err = b.Ensure(ctx, req)
	default:
		err = fmt.Errorf("unknown op %q", req.Op)
	}
	if err != nil {
		return uservault.Response{OK: false, Error: err.Error()}
	}
	return uservault.Response{OK: true, Result: res}
}

// ── session ────────────────────────────────────────────────────────────────

// expireLocked drops the session when the idle or hard limit has passed.
// Caller holds b.mu.
func (b *Broker) expireLocked(ctx context.Context) {
	if b.session == "" {
		return
	}
	now := b.now()
	if now.Sub(b.lastUsed) >= b.cfg.idle || now.Sub(b.unlockedAt) >= b.cfg.hard {
		b.dropSessionLocked(ctx, "timeout")
	}
}

func (b *Broker) dropSessionLocked(ctx context.Context, why string) {
	b.session = ""
	b.gen++
	_ = b.bw.Lock(ctx)
	b.audit(map[string]any{"event": "lock", "reason": why})
}

// Tick enforces the idle and hard locks and drops expired tokens. The daemon
// calls it periodically.
func (b *Broker) Tick(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireLocked(ctx)
	now := b.now()
	if b.unlockTok != "" && now.After(b.unlockExp) {
		b.unlockTok = ""
	}
	for id, a := range b.approvals {
		if now.After(a.ExpiresAt) {
			delete(b.approvals, id)
		}
	}
}

// sessionFor returns the live session and its generation, or an error telling
// the caller to ask for an unlock. touch marks the vault as used for the idle
// timer: only acts that move or create a value, and sync, touch it, so status
// polling and browsing cannot keep a vault unlocked.
func (b *Broker) sessionFor(ctx context.Context, touch bool) (string, int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireLocked(ctx)
	if b.session == "" && len(b.cfg.Unattended) > 0 && !b.unattendedOff && !b.now().Before(b.unattendedNotBefore) {
		pw, err := runCapture(ctx, b.cfg.Unattended)
		if err == nil {
			err = b.unlockLocked(ctx, pw, "unattended")
		}
		if err != nil {
			b.unattendedNotBefore = b.now().Add(time.Minute)
		}
	}
	if b.session == "" {
		return "", 0, errors.New("vault is locked: call request_unlock and ask the person to unlock it")
	}
	if touch {
		b.lastUsed = b.now()
	}
	return b.session, b.gen, nil
}

// stillLive reports whether the session generation is unchanged, so a value
// is never delivered after the person pressed lock mid-request.
func (b *Broker) stillLive(gen int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.session != "" && b.gen == gen
}

// ensureLoggedInLocked logs in with the personal API key when bw has no
// account. Caller holds b.mu.
func (b *Broker) ensureLoggedInLocked(ctx context.Context) error {
	st, err := b.bw.Status(ctx)
	if err != nil {
		return err
	}
	if st.Status != uservault.StateUnauthenticated {
		return nil
	}
	if !sameServer(st.ServerURL, b.cfg.Server) {
		if err := b.bw.ConfigServer(ctx, b.cfg.Server); err != nil {
			return err
		}
	}
	if len(b.cfg.APIKeyCmd) == 0 {
		return errors.New("bw is logged out and no apikey_command is configured")
	}
	raw, err := runCapture(ctx, b.cfg.APIKeyCmd)
	if err != nil {
		return err
	}
	var k struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.Unmarshal([]byte(raw), &k); err != nil || k.ClientID == "" || k.ClientSecret == "" {
		return errors.New("apikey_command must print {\"client_id\":…,\"client_secret\":…}")
	}
	if err := b.bw.LoginAPIKey(ctx, k.ClientID, k.ClientSecret); err != nil {
		return errors.New("bw login --apikey failed")
	}
	b.audit(map[string]any{"event": "login", "client_id_fp": b.Fingerprint(k.ClientID)})
	return nil
}

func sameServer(a, b string) bool {
	return strings.TrimRight(strings.ToLower(a), "/") == strings.TrimRight(strings.ToLower(b), "/")
}

// unlockLocked unlocks with a password the person typed (or the unattended
// command printed). Caller holds b.mu.
func (b *Broker) unlockLocked(ctx context.Context, password, via string) error {
	if err := b.ensureLoggedInLocked(ctx); err != nil {
		return err
	}
	s, err := b.bw.Unlock(ctx, password)
	if err != nil {
		b.audit(map[string]any{"event": "unlock_failed", "via": via})
		return err
	}
	now := b.now()
	b.session, b.unlockedAt, b.lastUsed = s, now, now
	b.gen++
	b.unlockTok = ""
	b.unlockFails = 0
	b.audit(map[string]any{"event": "unlock", "via": via})
	return nil
}

// UnlockWithToken is called by the unlock page. The token is single use, and
// failed attempts back off exponentially.
func (b *Broker) UnlockWithToken(ctx context.Context, tok, password string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.validUnlockLocked(tok) {
		return errors.New("this unlock link has expired or was already used")
	}
	b.unlockTok = ""
	if b.session != "" {
		return errors.New("the vault is already unlocked")
	}
	if err := b.unlockLocked(ctx, password, "unlock_page"); err != nil {
		b.unlockFails++
		d := time.Second << min(b.unlockFails, 9)
		if d > maxUnlockDelay {
			d = maxUnlockDelay
		}
		b.unlockNotBefore = b.now().Add(d)
		return err
	}
	b.unattendedOff = false
	return nil
}

func (b *Broker) validUnlockLocked(tok string) bool {
	return b.unlockTok != "" && hmac.Equal([]byte(tok), []byte(b.unlockTok)) && !b.now().After(b.unlockExp)
}

// ValidUnlockToken reports whether an unlock link is still usable.
func (b *Broker) ValidUnlockToken(tok string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.validUnlockLocked(tok)
}

// ── ops ────────────────────────────────────────────────────────────────────

// Status reports the vault's state without decrypting anything and without
// counting as use. It never fails; problems go in Error.
func (b *Broker) Status(ctx context.Context) uservault.StatusResult {
	b.mu.Lock()
	b.expireLocked(ctx)
	out := uservault.StatusResult{
		Vault: b.cfg.Vault, Owner: b.cfg.Owner, ServerKind: b.cfg.ServerKind(), Server: b.cfg.Server,
		Unattended: len(b.cfg.Unattended) > 0, ExposedFolder: b.cfg.Folder, DepositSink: b.cfg.DepositSink,
		Sinks: []string{},
	}
	for _, s := range b.cfg.Sinks {
		out.Sinks = append(out.Sinks, s.Name+" ("+s.Kind+")")
	}
	unlocked := b.session != ""
	if unlocked {
		now := b.now()
		out.IdleLockIn = (b.cfg.idle - now.Sub(b.lastUsed)).Round(time.Second).String()
		out.HardLockIn = (b.cfg.hard - now.Sub(b.unlockedAt)).Round(time.Second).String()
	}
	if !b.lastSync.IsZero() {
		t := b.lastSync
		out.LastSync = &t
	}
	for _, a := range b.approvals {
		if !a.Granted && !a.denied {
			cp := a.Approval
			cp.URL = "" // the approve link goes to the person only
			out.Pending = append(out.Pending, cp)
		}
	}
	b.mu.Unlock()

	st, err := b.bw.Status(ctx)
	switch {
	case err != nil:
		out.State, out.Error = uservault.StateUnavailable, err.Error()
	case unlocked:
		out.State = uservault.StateUnlocked
	case st.Status == uservault.StateUnauthenticated:
		out.State = uservault.StateUnauthenticated
	default:
		out.State = uservault.StateLocked
	}
	return out
}

// RequestUnlock returns the one outstanding unlock link (minting one if there
// is none) and notifies the person.
func (b *Broker) RequestUnlock(ctx context.Context) (uservault.UnlockResult, error) {
	b.mu.Lock()
	b.expireLocked(ctx)
	if b.session != "" {
		b.mu.Unlock()
		return uservault.UnlockResult{State: "already_unlocked"}, nil
	}
	if b.cfg.UnlockAddr == "" {
		b.mu.Unlock()
		return uservault.UnlockResult{}, errors.New("no unlock_listen is configured for this vault")
	}
	now := b.now()
	if now.Before(b.unlockNotBefore) {
		wait := b.unlockNotBefore.Sub(now).Round(time.Second)
		b.mu.Unlock()
		return uservault.UnlockResult{}, fmt.Errorf("too many failed unlocks; try again in %s", wait)
	}
	fresh := false
	if b.unlockTok == "" || now.After(b.unlockExp) {
		b.unlockTok, b.unlockExp, fresh = token(), now.Add(unlockTokenTTL), true
	}
	tok, exp := b.unlockTok, b.unlockExp
	b.unattendedOff = false
	b.mu.Unlock()

	link := strings.TrimRight(b.cfg.UnlockBase, "/") + "/unlock/" + tok
	res := uservault.UnlockResult{State: "pending", URL: link, ExpiresAt: exp}
	if fresh {
		res.Notified = b.notify(ctx, fmt.Sprintf("Unlock %s for Cog. Link valid until %s: %s",
			b.cfg.Vault, exp.Format("15:04"), link))
		b.audit(map[string]any{"event": "unlock_requested"})
	}
	return res, nil
}

// Lock drops the session now and keeps unattended unlock off until the next
// request_unlock.
func (b *Broker) Lock(ctx context.Context) (uservault.LockResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.unattendedOff = true
	if b.session != "" {
		b.dropSessionLocked(ctx, "requested")
	}
	return uservault.LockResult{State: uservault.StateLocked}, nil
}

// Sync pulls from the server.
func (b *Broker) Sync(ctx context.Context) (uservault.SyncResult, error) {
	s, _, err := b.sessionFor(ctx, true)
	if err != nil {
		return uservault.SyncResult{}, err
	}
	if err := b.bw.Sync(ctx, s); err != nil {
		return uservault.SyncResult{}, err
	}
	items, _, _, err := b.items(ctx)
	if err != nil {
		return uservault.SyncResult{}, err
	}
	b.mu.Lock()
	b.lastSync = b.now()
	t := b.lastSync
	b.mu.Unlock()
	return uservault.SyncResult{ItemCount: len(items), SyncedAt: t}, nil
}

// items returns the exposed folder's items and the session generation they
// were read under. Nothing outside the folder is ever read into metadata.
func (b *Broker) items(ctx context.Context) ([]Item, string, int, error) {
	s, gen, err := b.sessionFor(ctx, false)
	if err != nil {
		return nil, "", 0, err
	}
	folders, err := b.bw.ListFolders(ctx, s)
	if err != nil {
		return nil, "", 0, err
	}
	fid := ""
	for _, f := range folders {
		if f.Name == b.cfg.Folder {
			fid = f.ID
			break
		}
	}
	if fid == "" {
		return nil, "", 0, fmt.Errorf("the exposed folder %q does not exist in this vault", b.cfg.Folder)
	}
	items, err := b.bw.ListItems(ctx, s, fid)
	if err != nil {
		return nil, "", 0, err
	}
	// Defense in depth: keep only items whose folder really matches.
	kept := items[:0]
	for _, it := range items {
		if it.FolderID == fid {
			kept = append(kept, it)
		}
	}
	return kept, fid, gen, nil
}

var itemTypes = map[int]string{1: "login", 2: "secure_note", 3: "card", 4: "identity", 5: "ssh_key"}

// safeURI strips the parts of a URI that can carry credentials: userinfo,
// query and fragment. Non-URL forms (androidapp://…, bare hosts) pass as the
// scheme and host only when they parse; otherwise only the scheme survives.
func safeURI(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		if i := strings.Index(s, "://"); i > 0 {
			return s[:i+3] + "…"
		}
		return "…"
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}

func (b *Broker) meta(it Item) uservault.ItemMeta {
	m := uservault.ItemMeta{
		Name: it.Name, IDHash: idHash(it.ID), Type: itemTypes[it.Type], HasNotes: it.Notes != "",
		Policy: b.cfg.policyFor(it.Name),
	}
	if m.Type == "" {
		m.Type = "other"
	}
	if t, err := time.Parse(time.RFC3339Nano, it.RevisionDate); err == nil {
		m.RevisionDate = t
	}
	if it.Login != nil {
		m.HasUsername = it.Login.Username != ""
		m.HasPassword = it.Login.Password != ""
		m.HasTOTP = it.Login.TOTP != ""
		for _, u := range it.Login.URIs {
			m.URIs = append(m.URIs, safeURI(u.URI))
		}
		if m.HasPassword {
			m.ValueHash = b.Fingerprint(it.Login.Password)
		}
	}
	for _, f := range it.Fields {
		m.FieldNames = append(m.FieldNames, f.Name)
	}
	return m
}

const maxSearch = 50

// Search matches the query against names and URIs (host and path) in the
// exposed folder. An empty query lists the folder.
func (b *Broker) Search(ctx context.Context, q string) (uservault.SearchResult, error) {
	items, _, _, err := b.items(ctx)
	if err != nil {
		return uservault.SearchResult{}, err
	}
	q = strings.ToLower(strings.TrimSpace(q))
	var out uservault.SearchResult
	for _, it := range items {
		if q != "" && !matches(it, q) {
			continue
		}
		if len(out.Items) == maxSearch {
			out.Truncated = true
			break
		}
		out.Items = append(out.Items, b.meta(it))
	}
	sort.Slice(out.Items, func(i, j int) bool { return out.Items[i].Name < out.Items[j].Name })
	if out.Items == nil {
		out.Items = []uservault.ItemMeta{}
	}
	return out, nil
}

func matches(it Item, q string) bool {
	if strings.Contains(strings.ToLower(it.Name), q) {
		return true
	}
	if it.Login != nil {
		for _, u := range it.Login.URIs {
			if strings.Contains(strings.ToLower(safeURI(u.URI)), q) {
				return true
			}
		}
	}
	return false
}

// find resolves a name or id_hash to exactly one item in the exposed folder.
func (b *Broker) find(ctx context.Context, ref string) (Item, int, error) {
	ref = strings.TrimSpace(strings.TrimPrefix(ref, "cog:secret/"))
	if ref == "" {
		return Item{}, 0, errors.New("item is required (a name in the exposed folder, or an id_hash)")
	}
	items, _, gen, err := b.items(ctx)
	if err != nil {
		return Item{}, 0, err
	}
	var hits []Item
	for _, it := range items {
		if it.Name == ref || idHash(it.ID) == ref {
			hits = append(hits, it)
		}
	}
	switch len(hits) {
	case 0:
		return Item{}, 0, fmt.Errorf("no item %q in the exposed folder %q", ref, b.cfg.Folder)
	case 1:
		return hits[0], gen, nil
	}
	var ids []string
	for _, h := range hits {
		ids = append(ids, idHash(h.ID))
	}
	return Item{}, 0, fmt.Errorf("%d items are named %q; pass one id_hash: %s", len(hits), ref, strings.Join(ids, ", "))
}

// Describe returns one item's metadata.
func (b *Broker) Describe(ctx context.Context, ref string) (uservault.ItemMeta, error) {
	it, _, err := b.find(ctx, ref)
	if err != nil {
		return uservault.ItemMeta{}, err
	}
	return b.meta(it), nil
}

// value picks one value of an item. It stays in the broker.
func (b *Broker) value(ctx context.Context, it Item, field string) (string, error) {
	switch {
	case field == "password":
		if it.Login == nil || it.Login.Password == "" {
			return "", errors.New("item has no password")
		}
		return it.Login.Password, nil
	case field == "username":
		if it.Login == nil || it.Login.Username == "" {
			return "", errors.New("item has no username")
		}
		return it.Login.Username, nil
	case field == "notes":
		if it.Notes == "" {
			return "", errors.New("item has no notes")
		}
		return it.Notes, nil
	case field == "totp":
		if it.Login == nil || it.Login.TOTP == "" {
			return "", errors.New("item has no TOTP")
		}
		s, _, err := b.sessionFor(ctx, false)
		if err != nil {
			return "", err
		}
		return b.bw.TOTP(ctx, s, it.ID)
	case strings.HasPrefix(field, "field:"):
		name := strings.TrimPrefix(field, "field:")
		for _, f := range it.Fields {
			if f.Name == name {
				return f.Value, nil
			}
		}
		return "", fmt.Errorf("item has no field %q", name)
	}
	return "", fmt.Errorf("field %q is not password, username, totp, notes or field:<name>", field)
}

// gateReq is what an approval is bound to.
type gateReq struct {
	op, itemKey, itemName, field, sink, extra, caller, approvalID string
}

// approvalGate applies the item's policy. It returns (nil, nil) when the use
// may go ahead, an Approval when the person must approve first, or an error.
// An approval is bound to the op, the item (by id), the field, the sink and,
// for ensure, the length and URI; it is single use.
func (b *Broker) approvalGate(ctx context.Context, g gateReq) (*uservault.Approval, error) {
	switch b.cfg.policyFor(g.itemName) {
	case PolicyDeny:
		return nil, fmt.Errorf("policy for %q is deny", g.itemName)
	case PolicyAllow:
		return nil, nil
	}
	b.mu.Lock()
	if g.approvalID != "" {
		a, ok := b.approvals[g.approvalID]
		match := ok && a.Op == g.op && a.itemKey == g.itemKey && a.Field == g.field && a.Sink == g.sink && a.extra == g.extra
		switch {
		case match && a.Granted && !b.now().After(a.ExpiresAt):
			delete(b.approvals, g.approvalID) // single use
			b.mu.Unlock()
			return nil, nil
		case match && a.denied:
			delete(b.approvals, g.approvalID)
			b.mu.Unlock()
			return nil, errors.New("the person denied this request")
		case match && !a.Granted && !b.now().After(a.ExpiresAt):
			cp := a.Approval
			b.mu.Unlock()
			return &cp, nil // still waiting
		}
		b.mu.Unlock()
		return nil, errors.New("approval_id is unknown, expired, used, or for a different item, field, sink or request")
	}
	if len(b.cfg.NotifyCmd) == 0 && b.cfg.UnlockBase == "" {
		b.mu.Unlock()
		return nil, errors.New("this item needs approval, but the vault has no unlock_listen to approve on")
	}
	// Reuse an identical pending request instead of piling up notifications.
	for _, a := range b.approvals {
		if !a.Granted && !a.denied && a.Op == g.op && a.itemKey == g.itemKey && a.Field == g.field && a.Sink == g.sink && a.extra == g.extra {
			cp := a.Approval
			b.mu.Unlock()
			return &cp, nil
		}
	}
	open := 0
	for _, a := range b.approvals {
		if !a.Granted && !a.denied {
			open++
		}
	}
	if open >= maxPending {
		b.mu.Unlock()
		return nil, fmt.Errorf("%d approvals are already waiting for the person; try later", open)
	}
	a := &pending{Approval: uservault.Approval{
		ID: token()[:24], Op: g.op, Item: g.itemName, ItemIDHash: g.itemKey, Field: g.field, Sink: g.sink,
		Caller: g.caller, Detail: g.extra, ExpiresAt: b.now().Add(approvalTTL),
	}, secret: token(), itemKey: g.itemKey, extra: g.extra}
	if b.cfg.UnlockBase != "" {
		a.URL = strings.TrimRight(b.cfg.UnlockBase, "/") + "/approve/" + a.secret
	}
	b.approvals[a.ID] = a
	cp := a.Approval
	b.mu.Unlock()

	what := fmt.Sprintf("Cog asks to use %s of %q (%s)", g.field, g.itemName, g.itemKey)
	if g.sink != "" {
		what += ", delivered to sink " + g.sink
	}
	if g.op == uservault.OpEnsure {
		what = fmt.Sprintf("Cog asks to create login %q (%s)", g.itemName, g.extra)
	}
	b.notify(ctx, what+". Approving needs your master password. Approve or deny: "+cp.URL)
	b.audit(map[string]any{"event": "approval_requested", "op": g.op, "item_id_hash": g.itemKey, "field": g.field, "sink": g.sink})
	return &cp, nil
}

// PendingApproval returns a pending approval for the approval page, looked up
// by the page secret.
func (b *Broker) PendingApproval(secret string) (uservault.Approval, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.bySecretLocked(secret)
	if a == nil {
		return uservault.Approval{}, false
	}
	return a.Approval, true
}

func (b *Broker) bySecretLocked(secret string) *pending {
	for _, a := range b.approvals {
		if hmac.Equal([]byte(a.secret), []byte(secret)) && !a.Granted && !a.denied && !b.now().After(a.ExpiresAt) {
			return a
		}
	}
	return nil
}

// Decide records the person's answer on the approval page. Approving needs
// the vault's master password, so nothing that can merely reach the page (the
// kernel, a prompt-injected Cog) can approve its own request. Denying does not.
func (b *Broker) Decide(ctx context.Context, secret string, approve bool, password string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.bySecretLocked(secret)
	if a == nil {
		return errors.New("this approval has expired or was already answered")
	}
	if !approve {
		a.denied = true
		b.audit(map[string]any{"event": "approval_decided", "approved": false, "item_id_hash": a.itemKey, "sink": a.Sink})
		return nil
	}
	now := b.now()
	if now.Before(b.unlockNotBefore) {
		return fmt.Errorf("too many wrong passwords; try again in %s", b.unlockNotBefore.Sub(now).Round(time.Second))
	}
	if err := b.unlockLocked(ctx, password, "approval"); err != nil {
		b.unlockFails++
		d := time.Second << min(b.unlockFails, 9)
		if d > maxUnlockDelay {
			d = maxUnlockDelay
		}
		b.unlockNotBefore = now.Add(d)
		return errors.New("wrong master password; not approved")
	}
	a.Granted = true
	b.audit(map[string]any{"event": "approval_decided", "approved": true, "item_id_hash": a.itemKey, "sink": a.Sink})
	return nil
}

// Inject delivers one value of an item into a declared sink. req.Op is
// "inject" or "deposit"; only deposit may use the deposit sink.
func (b *Broker) Inject(ctx context.Context, req uservault.Request) (uservault.SinkResult, error) {
	op := req.Op
	if op == "" {
		op = uservault.OpInject
	}
	if op == uservault.OpInject && req.Sink != "" && req.Sink == b.cfg.DepositSink {
		return uservault.SinkResult{}, errors.New("the deposit sink is only reachable through deposit")
	}
	sink, ok := b.cfg.sink(req.Sink)
	if !ok {
		return uservault.SinkResult{}, fmt.Errorf("sink %q is not declared for this vault", req.Sink)
	}
	field := req.Field
	if field == "" {
		field = "password"
	}
	it, gen, err := b.find(ctx, req.Item)
	if err != nil {
		return uservault.SinkResult{}, err
	}
	key := idHash(it.ID)
	res := uservault.SinkResult{Item: it.Name, ItemIDHash: key, Field: field, Sink: sink.Name, SinkKind: sink.Kind, Policy: b.cfg.policyFor(it.Name)}
	appr, err := b.approvalGate(ctx, gateReq{op: op, itemKey: key, itemName: it.Name, field: field, sink: sink.Name, caller: cleanCaller(req.Caller), approvalID: req.ApprovalID})
	if err != nil {
		return uservault.SinkResult{}, err
	}
	if appr != nil {
		res.Status, res.Approval = "approval_required", appr
		return res, nil
	}
	v, err := b.value(ctx, it, field)
	if err != nil {
		return uservault.SinkResult{}, err
	}
	if _, _, err := b.sessionFor(ctx, true); err != nil || !b.stillLive(gen) {
		return uservault.SinkResult{}, errors.New("the vault was locked during the request; nothing was delivered")
	}
	code, derr := deliver(ctx, sink, v, it.Name)
	ev := map[string]any{"event": op, "item_id_hash": key, "field": field, "sink": sink.Name,
		"sink_kind": sink.Kind, "caller": cleanCaller(req.Caller), "policy": res.Policy}
	if code != nil {
		ev["exit_code"] = *code
	}
	if derr != nil {
		ev["event"] = op + "_failed"
		b.audit(ev)
		return uservault.SinkResult{}, derr
	}
	res.Status = "delivered"
	res.ExitCode = code
	if field != "totp" { // a 6-digit code is too small to fingerprint safely
		res.Length = len([]rune(v))
		res.ValueHash = b.Fingerprint(v)
		ev["value_hash"] = res.ValueHash
	}
	b.audit(ev)
	return res, nil
}

// Ensure creates a login with a generated password if no item of that name
// exists in the exposed folder.
func (b *Broker) Ensure(ctx context.Context, req uservault.Request) (uservault.EnsureResult, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return uservault.EnsureResult{}, errors.New("name is required")
	}
	if _, explicit := b.cfg.Policies[name]; explicit {
		return uservault.EnsureResult{}, fmt.Errorf("%q has its own policy entry; create it yourself so the policy applies to an item you made", name)
	}
	n := req.Length
	if n == 0 {
		n = 32
	}
	if n < 12 || n > 128 {
		return uservault.EnsureResult{}, errors.New("length must be between 12 and 128")
	}
	uri := strings.TrimSpace(req.URI)
	if uri != "" && safeURI(uri) != uri {
		return uservault.EnsureResult{}, errors.New("uri must not carry credentials, a query or a fragment")
	}
	items, fid, gen, err := b.items(ctx)
	if err != nil {
		return uservault.EnsureResult{}, err
	}
	for _, it := range items {
		if it.Name == name {
			m := b.meta(it)
			return uservault.EnsureResult{Status: "already_present", Item: &m}, nil
		}
	}
	extra := fmt.Sprintf("length %d, uri %q", n, uri)
	appr, err := b.approvalGate(ctx, gateReq{op: uservault.OpEnsure, itemKey: "name:" + name, itemName: name, extra: extra, caller: cleanCaller(req.Caller), approvalID: req.ApprovalID})
	if err != nil {
		return uservault.EnsureResult{}, err
	}
	if appr != nil {
		return uservault.EnsureResult{Status: "approval_required", Approval: appr}, nil
	}
	pw, err := b.bw.Generate(ctx, n)
	if err != nil {
		return uservault.EnsureResult{}, err
	}
	s, _, err := b.sessionFor(ctx, true)
	if err != nil || !b.stillLive(gen) {
		return uservault.EnsureResult{}, errors.New("the vault was locked during the request; nothing was created")
	}
	it := Item{Type: 1, Name: name, FolderID: fid, Login: &Login{Password: pw}}
	if uri != "" {
		it.Login.URIs = []LoginURI{{URI: uri}}
	}
	created, err := b.bw.CreateItem(ctx, s, it)
	if err != nil {
		return uservault.EnsureResult{}, err
	}
	m := b.meta(created)
	b.audit(map[string]any{"event": "ensure", "item_id_hash": m.IDHash, "value_hash": m.ValueHash, "caller": cleanCaller(req.Caller)})
	return uservault.EnsureResult{Status: "created", Item: &m, Length: n}, nil
}

// cleanCaller keeps a caller label to one short line of plain text with no
// links, so it cannot dress up the approval page or a notification.
func cleanCaller(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) {
			r = ' '
		}
		sb.WriteRune(r)
	}
	out := strings.Join(strings.Fields(sb.String()), " ")
	out = strings.ReplaceAll(out, "://", " ")
	if r := []rune(out); len(r) > 120 {
		out = string(r[:120])
	}
	return out
}

// notify runs notify_command with the message on stdin. Messages carry links,
// names and id hashes, never values, and no caller-supplied text.
func (b *Broker) notify(ctx context.Context, msg string) bool {
	if len(b.cfg.NotifyCmd) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, b.cfg.NotifyCmd[0], b.cfg.NotifyCmd[1:]...)
	cmd.Env = minimalEnv()
	cmd.Stdin = strings.NewReader(msg)
	return cmd.Run() == nil
}

func minimalEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
}

// runCapture runs a credential command and returns its trimmed stdout. The
// output never goes into an error.
func runCapture(ctx context.Context, argv []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = minimalEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s failed", filepath.Base(argv[0]))
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return "", fmt.Errorf("%s printed nothing", filepath.Base(argv[0]))
	}
	return s, nil
}
