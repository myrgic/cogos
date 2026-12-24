package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// keysFixture is a stage backend whose revoke_keys store is a real
// ShareLinkStore with counted, in-memory ledger appends.
type keysFixture struct {
	*syncFixture
	st      *ShareLinkStore
	appends *atomic.Int64
	tokens  map[string]string // name -> raw value (test only)
	links   map[string]*ShareLink
}

func newKeysFixture(t *testing.T) *keysFixture {
	t.Helper()
	f := &keysFixture{syncFixture: newSyncFixture(t), tokens: map[string]string{}, links: map[string]*ShareLink{}}
	f.st = NewShareLinkStoreWithLedger(t.TempDir())
	var n atomic.Int64
	f.appends = &n
	f.st.appendEvent = func(string, string, *EventEnvelope) error { n.Add(1); return nil }
	f.wireKeys(f.st, f.own.KernelMayWrite)
	f.setKeysOwner(StageOwnerKernel)
	return f
}

// wireKeys sets the backend's Keys and KernelMayWrite, keeping the rest.
func (f *keysFixture) wireKeys(st StageKeyStore, mayWrite func(string) bool) {
	f.t.Helper()
	w := f.m.stageWiring().Load()
	b := *w.b
	b.Keys = st
	b.KernelMayWrite = mayWrite
	f.m.SetStageBackend(&b)
}

func (f *keysFixture) setKeysOwner(owner string) {
	f.t.Helper()
	cur, err := f.own.Get(StageKeysSubject)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.own.Set(StageKeysSubject, owner, cur.Fence, "test", "keys test"); err != nil {
		f.t.Fatal(err)
	}
}

// seed imports a link for name, held by actor.
func (f *keysFixture) seed(name, actor string) *ShareLink {
	f.t.Helper()
	tok := "raw-key-value-" + name
	in := shareImport(tok, "stage/room/"+name+"/owner")
	in.Actor = actor
	l, err := f.st.Import(in, "")
	if err != nil {
		f.t.Fatal(err)
	}
	f.tokens[name], f.links[name] = tok, l
	return l
}

func (f *keysFixture) fp(name string) string { return sha256Hex(f.tokens[name])[:12] }

func (f *keysFixture) liveIDs() string {
	var ids []string
	for _, l := range f.st.Snapshot() {
		ids = append(ids, l.LinkID)
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

func (f *keysFixture) revokeKeys(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageRevokeKeysArgs(raw)
	if err != nil {
		f.t.Fatalf("revoke_keys args %s: %v", raw, err)
	}
	return f.m.stageRevokeKeysText(ctx, in)
}

type revokeKeysOut struct {
	DryRun         bool `json:"dry_run"`
	KernelOwnsKeys bool `json:"kernel_owns_keys"`
	Matched        int  `json:"matched"`
	Targets        []struct {
		LinkID      string `json:"link_id"`
		Fingerprint string `json:"fingerprint"`
		Holder      string `json:"holder"`
		Kind        string `json:"kind"`
		Surface     string `json:"surface"`
		Status      string `json:"status"`
	} `json:"targets"`
	ByHolder       map[string]int `json:"by_holder"`
	ByFingerprint  map[string]int `json:"by_fingerprint"`
	AlreadyRevoked []string       `json:"already_revoked"`
	Unknown        []string       `json:"unknown"`
	Excluded       []struct {
		Ref    string `json:"ref"`
		LinkID string `json:"link_id"`
		Reason string `json:"reason"`
	} `json:"excluded"`
	Ambiguous []struct {
		Fingerprint string   `json:"fingerprint"`
		LinkIDs     []string `json:"link_ids"`
	} `json:"ambiguous"`
	Revoked  *int `json:"revoked"`
	Failed   *int `json:"failed"`
	Failures []struct {
		LinkID string `json:"link_id"`
		Reason string `json:"reason"`
	} `json:"failures"`
	Error string `json:"error"`
}

func decodeRevokeKeys(t *testing.T, s string) revokeKeysOut {
	t.Helper()
	var o revokeKeysOut
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		t.Fatalf("revoke_keys output is not JSON: %v\n%s", err, s)
	}
	if o.Error != "" {
		t.Fatalf("revoke_keys refused: %s", s)
	}
	return o
}

// keyOwnerSeat is a registered OAuth seat of the owner as the OAuth door
// records it: the attribution and the door's own grant record.
func keyOwnerSeat(clientID string) context.Context {
	p := stageOAuthPrincipal{Actor: oauthActor, ClientID: clientID, GrantID: "grant-" + clientID}
	return withStageOAuthGrant(withStageAttribution(context.Background(), stageOAuthAttribution(p)), p)
}

// assertNoSecret fails if out carries any raw value or any full hash.
func (f *keysFixture) assertNoSecret(out string) {
	f.t.Helper()
	for name, tok := range f.tokens {
		if strings.Contains(out, tok) || strings.Contains(out, sha256Hex(tok)) {
			f.t.Errorf("output carries %s's raw value or full hash: %s", name, out)
		}
	}
}

// A dry run (the default) returns what would be revoked, with counts per
// holder and per fingerprint, and writes nothing: no ledger append, the
// store unchanged.
func TestRevokeKeys_DryRunWritesNothing(t *testing.T) {
	f := newKeysFixture(t)
	a, b := f.seed("a", "chaz"), f.seed("b", "vroku")
	f.seed("c", "chaz")
	before, appends := f.liveIDs(), f.appends.Load()
	for _, args := range []map[string]any{
		{"link_ids": []string{a.LinkID}, "fingerprints": []string{f.fp("b")}},
		{"link_ids": []string{a.LinkID}, "fingerprints": []string{strings.ToUpper(f.fp("b"))}, "dry_run": true},
	} {
		got := f.revokeKeys(keyOwnerSeat(stageOAuthDuetClient), args)
		f.assertNoSecret(got)
		o := decodeRevokeKeys(t, got)
		if !o.DryRun || o.Revoked != nil || o.Matched != 2 || !o.KernelOwnsKeys {
			t.Fatalf("dry run = %s", got)
		}
		if o.ByHolder["chaz"] != 1 || o.ByHolder["vroku"] != 1 || len(o.ByHolder) != 2 {
			t.Errorf("by_holder = %v", o.ByHolder)
		}
		if o.ByFingerprint[f.fp("a")] != 1 || o.ByFingerprint[f.fp("b")] != 1 || len(o.ByFingerprint) != 2 {
			t.Errorf("by_fingerprint = %v", o.ByFingerprint)
		}
		if o.Targets[0].LinkID != a.LinkID || o.Targets[1].LinkID != b.LinkID || o.Targets[1].Fingerprint != f.fp("b") {
			t.Errorf("targets = %+v", o.Targets)
		}
	}
	if f.liveIDs() != before || f.appends.Load() != appends {
		t.Errorf("a dry run wrote: live %q -> %q, %d appends", before, f.liveIDs(), f.appends.Load()-appends)
	}
}

// Anyone but the owner principal on the OAuth door is refused, dry run or
// not, and nothing is written.
func TestRevokeKeys_NonOwnerRefused(t *testing.T) {
	f := newKeysFixture(t)
	a := f.seed("a", "chaz")
	bg := context.Background()
	duet := stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDuetClient, GrantID: "grant-duet"}
	attr := stageOAuthAttribution(duet)
	otherPrincipal := attr
	otherPrincipal.Origin = map[string]any{"kind": "oauth-client", "client_id": stageOAuthDuetClient, "actor": "cog-duet", "principal": "vroku"}
	whoNamed := attr
	whoNamed.Who = "vroku"
	legacyNamed := attr
	legacyNamed.Legacy = true
	guestNamed := attr
	guestNamed.Guest = "vroku"
	unregistered := attr
	unregistered.ClientID = "https://evil.example/client.json"
	onDoor := func(a StageAttribution, p stageOAuthPrincipal) context.Context {
		return withStageOAuthGrant(withStageAttribution(bg, a), p)
	}
	claude := stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthClaudeAIClient, GrantID: "grant-claude"}
	callers := map[string]context.Context{
		"unattributed operator":       bg,
		"key door claude-web":         seat("link-web"),
		"claude.ai oauth":             onDoor(stageOAuthAttribution(claude), claude),
		"guest":                       withStageAttribution(bg, StageAttribution{Guest: "vroku", By: "vroku"}),
		"owner seat, no door grant":   ownerSeat(stageOAuthDuetClient),
		"door grant, no attribution":  withStageOAuthGrant(bg, duet),
		"other principal":             onDoor(otherPrincipal, duet),
		"non-owner who":               onDoor(whoNamed, duet),
		"legacy flag":                 onDoor(legacyNamed, duet),
		"guest flag":                  onDoor(guestNamed, duet),
		"unregistered client":         onDoor(unregistered, stageOAuthPrincipal{Actor: oauthActor, ClientID: unregistered.ClientID, GrantID: "g"}),
		"grant of another client":     onDoor(attr, stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDotClient, GrantID: "g"}),
		"unregistered Dot (sync fix)": dotSeat(),
	}
	before, appends := f.liveIDs(), f.appends.Load()
	want := stageErr(stageRevokeKeysNotOwner, false)
	for name, ctx := range callers {
		for _, dry := range []bool{true, false} {
			if got := f.revokeKeys(ctx, map[string]any{"link_ids": []string{a.LinkID}, "dry_run": dry}); got != want {
				t.Errorf("%s (dry_run %v): %s, want %s", name, dry, got, want)
			}
		}
	}
	if f.liveIDs() != before || f.appends.Load() != appends {
		t.Fatalf("a refused caller wrote: live %q -> %q", before, f.liveIDs())
	}
	// Each of the owner's registered seats may.
	for _, cid := range []string{stageOAuthStageWebClient, stageOAuthDuetClient, stageOAuthDotClient, stageOAuthCodexClient, stageOAuthAndroidClient} {
		if o := decodeRevokeKeys(t, f.revokeKeys(keyOwnerSeat(cid), map[string]any{"link_ids": []string{a.LinkID}})); o.Matched != 1 {
			t.Errorf("owner seat %s: matched %d", cid, o.Matched)
		}
	}
}

// The owner revokes exactly the links named, by id and by fingerprint, and
// nothing else; each revoke is one ledger append.
func TestRevokeKeys_OwnerRevokesExactlyTheListed(t *testing.T) {
	f := newKeysFixture(t)
	a, b := f.seed("a", "chaz"), f.seed("b", "vroku")
	c, d := f.seed("c", "chaz"), f.seed("d", "rook")
	appends := f.appends.Load()
	got := f.revokeKeys(keyOwnerSeat(stageOAuthStageWebClient), map[string]any{
		"link_ids": []string{a.LinkID, a.LinkID}, "fingerprints": []string{f.fp("b"), f.fp("a")}, "dry_run": false,
	})
	f.assertNoSecret(got)
	o := decodeRevokeKeys(t, got)
	if o.DryRun || o.Matched != 2 || o.Revoked == nil || *o.Revoked != 2 || *o.Failed != 0 || len(o.Failures) != 0 {
		t.Fatalf("revoke = %s", got)
	}
	if n := f.appends.Load() - appends; n != 2 {
		t.Errorf("%d ledger appends, want 2", n)
	}
	for name, l := range map[string]*ShareLink{"a": a, "b": b} {
		if _, ok := f.st.Resolve(f.tokens[name]); ok {
			t.Errorf("%s (%s) still resolves", name, l.LinkID)
		}
		if !f.st.WasRevoked(l.IntegrityHash) {
			t.Errorf("%s is not recorded as revoked", name)
		}
	}
	for name, l := range map[string]*ShareLink{"c": c, "d": d} {
		if got, ok := f.st.Resolve(f.tokens[name]); !ok || got.LinkID != l.LinkID {
			t.Errorf("%s was not named and no longer resolves", name)
		}
	}
}

// A link already revoked, by id or fingerprint, is reported as such; an id or
// fingerprint the store never held is reported as unknown. Neither is an
// error, and the rest of the call still runs.
func TestRevokeKeys_AlreadyRevokedAndUnknownAreReported(t *testing.T) {
	f := newKeysFixture(t)
	a, b := f.seed("a", "chaz"), f.seed("b", "chaz")
	if _, err := f.st.Revoke(a.LinkID); err != nil {
		t.Fatal(err)
	}
	got := f.revokeKeys(keyOwnerSeat(stageOAuthDuetClient), map[string]any{
		"link_ids":     []string{a.LinkID, "link-0000000000000000", b.LinkID},
		"fingerprints": []string{f.fp("a"), "abcdef012345"},
		"dry_run":      false,
	})
	o := decodeRevokeKeys(t, got)
	if strings.Join(o.AlreadyRevoked, ",") != a.LinkID+","+f.fp("a") {
		t.Errorf("already_revoked = %v", o.AlreadyRevoked)
	}
	if strings.Join(o.Unknown, ",") != "link-0000000000000000,abcdef012345" {
		t.Errorf("unknown = %v", o.Unknown)
	}
	if o.Matched != 1 || *o.Revoked != 1 || o.Targets[0].LinkID != b.LinkID {
		t.Errorf("revoke = %s", got)
	}
	// Again: everything is now already revoked or unknown, and nothing fails.
	o = decodeRevokeKeys(t, f.revokeKeys(keyOwnerSeat(stageOAuthDuetClient), map[string]any{"link_ids": []string{b.LinkID}, "dry_run": false}))
	if o.Matched != 0 || *o.Revoked != 0 || *o.Failed != 0 || strings.Join(o.AlreadyRevoked, ",") != b.LinkID {
		t.Errorf("second revoke = %+v", o)
	}
}

// Already-revoked ids and fingerprints are still known after a ledger replay.
func TestRevokeKeys_AlreadyRevokedSurvivesReplay(t *testing.T) {
	resetLedgerCacheForTest()
	t.Cleanup(resetLedgerCacheForTest)
	root := t.TempDir()
	st := NewShareLinkStoreWithLedger(root)
	l, err := st.Import(shareImport("replay-tok", "stage/room/r1/owner"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Revoke(l.LinkID); err != nil {
		t.Fatal(err)
	}
	re, err := RebuildShareLinkStoreFromLedger(root)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := re.PlanRevoke(ShareLinkRevokeSelection{LinkIDs: []string{l.LinkID}, Fingerprints: []string{sha256Hex("replay-tok")[:12]}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 0 || len(plan.Unknown) != 0 || len(plan.AlreadyRevoked) != 2 {
		t.Errorf("plan after replay = %+v", plan)
	}
}

// holder and status only narrow the named links; what they leave out is
// reported and not revoked.
func TestRevokeKeys_FiltersNarrowAndReport(t *testing.T) {
	f := newKeysFixture(t)
	a, b := f.seed("a", "chaz"), f.seed("b", "vroku")
	got := f.revokeKeys(keyOwnerSeat(stageOAuthDuetClient), map[string]any{
		"link_ids": []string{a.LinkID, b.LinkID}, "holder": "vroku", "dry_run": false,
	})
	o := decodeRevokeKeys(t, got)
	if o.Matched != 1 || o.Targets[0].LinkID != b.LinkID || *o.Revoked != 1 {
		t.Fatalf("holder filter = %s", got)
	}
	if len(o.Excluded) != 1 || o.Excluded[0].LinkID != a.LinkID || o.Excluded[0].Reason != "holder" {
		t.Errorf("excluded = %+v", o.Excluded)
	}
	if _, ok := f.st.Resolve(f.tokens["a"]); !ok {
		t.Error("the filtered-out link was revoked")
	}
	o = decodeRevokeKeys(t, f.revokeKeys(keyOwnerSeat(stageOAuthDuetClient), map[string]any{"link_ids": []string{a.LinkID}, "status": "expired"}))
	if o.Matched != 0 || len(o.Excluded) != 1 || o.Excluded[0].Reason != "status" {
		t.Errorf("status filter = %+v", o)
	}
}

// A fingerprint that two links share revokes neither.
func TestRevokeKeys_AmbiguousFingerprintRevokesNothing(t *testing.T) {
	f := newKeysFixture(t)
	prefix := "0123456789ab"
	for i, tail := range []string{strings.Repeat("0", 52), strings.Repeat("1", 52)} {
		in := shareImport("unused", "stage/room/amb"+string(rune('a'+i))+"/owner")
		in.IntegrityHash = prefix + tail
		if _, err := f.st.Import(in, ""); err != nil {
			t.Fatal(err)
		}
	}
	before := f.liveIDs()
	o := decodeRevokeKeys(t, f.revokeKeys(keyOwnerSeat(stageOAuthDuetClient), map[string]any{"fingerprints": []string{prefix}, "dry_run": false}))
	if o.Matched != 0 || *o.Revoked != 0 || len(o.Ambiguous) != 1 || len(o.Ambiguous[0].LinkIDs) != 2 {
		t.Errorf("ambiguous = %+v", o)
	}
	if f.liveIDs() != before {
		t.Error("an ambiguous fingerprint revoked something")
	}
}

// While Python owns the key store, a real run is refused and writes nothing;
// a dry run still answers, and says the kernel does not own the keys.
func TestRevokeKeys_RealRunNeedsKernelOwnership(t *testing.T) {
	f := newKeysFixture(t)
	a := f.seed("a", "chaz")
	f.setKeysOwner(StageOwnerPython)
	appends := f.appends.Load()
	args := map[string]any{"link_ids": []string{a.LinkID}, "dry_run": false}
	if got := f.revokeKeys(keyOwnerSeat(stageOAuthDuetClient), args); got != stageErr(stageRevokeKeysNotOwned, false) {
		t.Errorf("real run under python = %s", got)
	}
	if f.appends.Load() != appends {
		t.Error("a refused real run wrote")
	}
	o := decodeRevokeKeys(t, f.revokeKeys(keyOwnerSeat(stageOAuthDuetClient), map[string]any{"link_ids": []string{a.LinkID}}))
	if o.KernelOwnsKeys || o.Matched != 1 {
		t.Errorf("dry run under python = %+v", o)
	}
}

// The selection must name links; malformed arguments are refused before the
// handler runs.
func TestRevokeKeys_Arguments(t *testing.T) {
	f := newKeysFixture(t)
	if got := f.revokeKeys(keyOwnerSeat(stageOAuthDuetClient), map[string]any{"dry_run": false}); !strings.Contains(got, "no revoke-all") {
		t.Errorf("empty selection = %s", got)
	}
	if got := f.revokeKeys(keyOwnerSeat(stageOAuthDuetClient), map[string]any{"fingerprints": []string{"abc"}}); !strings.Contains(got, `"error"`) {
		t.Errorf("short fingerprint = %s", got)
	}
	in, err := stageRevokeKeysArgs(json.RawMessage(`{}`))
	if err != nil || !in.DryRun {
		t.Errorf("defaults = %+v, %v; want dry_run true", in, err)
	}
	for _, raw := range []string{
		`{"link_ids":"link-1"}`, `{"link_ids":[1]}`, `{"link_ids":null}`, `{"fingerprints":{}}`,
		`{"dry_run":"false"}`, `{"dry_run":null}`, `{"holder":3}`, `{"all":true}`, `[]`,
	} {
		if _, err := stageRevokeKeysArgs(json.RawMessage(raw)); err == nil {
			t.Errorf("args %s were accepted", raw)
		}
	}
}

// The fence is untouched: with group:stage-keys = kernel the HTTP revoke
// route still answers 409 kernel_owns_keys and writes nothing, while the
// native tool revokes the same link from the same store.
func TestRevokeKeys_FenceStillRefusesTheHTTPRoute(t *testing.T) {
	fx := newStageKeysFenceFixture(t)
	fx.setStageKeysOwner(t, StageOwnerKernel)
	before, appends := fx.storeIDs(), fx.appends.Load()
	resp := shareDo(t, fx.ts, "POST", "/v1/stage/keys/"+fx.seeded.LinkID+"/revoke", GrantHeaderName, fx.grant, nil)
	if resp.StatusCode != http.StatusConflict {
		resp.Body.Close()
		t.Fatalf("HTTP revoke under kernel: %d, want 409", resp.StatusCode)
	}
	if kind := stageKeysErrorType(t, resp); kind != "kernel_owns_keys" {
		t.Fatalf("error type %q", kind)
	}
	if fx.storeIDs() != before || fx.appends.Load() != appends {
		t.Fatal("the fenced route wrote")
	}

	f := newKeysFixture(t)
	f.wireKeys(fx.srv.shareLinks, fx.srv.stageOwnership.KernelMayWrite)
	o := decodeRevokeKeys(t, f.revokeKeys(keyOwnerSeat(stageOAuthStageWebClient), map[string]any{
		"link_ids": []string{fx.seeded.LinkID}, "dry_run": false,
	}))
	if *o.Revoked != 1 || !o.KernelOwnsKeys {
		t.Fatalf("native revoke = %+v", o)
	}
	if _, ok := fx.srv.shareLinks.Resolve(stageKeysFenceSeedToken); ok {
		t.Error("the seeded link still resolves after the native revoke")
	}
	if fx.appends.Load() != appends+1 {
		t.Errorf("%d appends, want 1", fx.appends.Load()-appends)
	}
}

// tools/list offers revoke_keys on the stage set, marked destructive, with
// dry_run defaulting to true.
func TestRevokeKeys_ToolsList(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	var tool *mcp.Tool
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		if tl.Name == "revoke_keys" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("revoke_keys is not listed for the stage set")
	}
	if a := tool.Annotations; a == nil || a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
		t.Errorf("annotations = %+v, want destructive", tool.Annotations)
	}
	b, _ := json.Marshal(asJSONValue(t, tool).(map[string]any)["inputSchema"])
	if !strings.Contains(string(b), `"dry_run":{"default":true`) {
		t.Errorf("inputSchema = %s", b)
	}
}

// A real run is narrower than a dry run: only the Duet seat and the owner's
// Stage Web seat may revoke for real. Dot, Codex and the Android app may
// dry-run, but a real run from any of them is refused and writes nothing, and the order of checks
// means that refusal comes before anything else is looked at.
func TestRevokeKeys_RealRunOnlyFromDuetOrStageWeb(t *testing.T) {
	f := newKeysFixture(t)
	a, b := f.seed("a", "chaz"), f.seed("b", "chaz")
	want := stageErr(stageRevokeKeysNotRealSeat, false)
	for _, cid := range []string{stageOAuthDotClient, stageOAuthCodexClient, stageOAuthAndroidClient} {
		before, appends := f.liveIDs(), f.appends.Load()
		if got := f.revokeKeys(keyOwnerSeat(cid), map[string]any{"link_ids": []string{a.LinkID}, "dry_run": false}); got != want {
			t.Errorf("real run from %s = %s, want %s", cid, got, want)
		}
		if f.liveIDs() != before || f.appends.Load() != appends {
			t.Errorf("a refused real run from %s wrote", cid)
		}
		if o := decodeRevokeKeys(t, f.revokeKeys(keyOwnerSeat(cid), map[string]any{"link_ids": []string{a.LinkID}})); !o.DryRun || o.Matched != 1 {
			t.Errorf("dry run from %s = %+v", cid, o)
		}
	}
	// A refused real run from a dry-run-only seat is refused even while
	// Python owns the keys: the seat check comes first.
	f.setKeysOwner(StageOwnerPython)
	if got := f.revokeKeys(keyOwnerSeat(stageOAuthDotClient), map[string]any{"link_ids": []string{a.LinkID}, "dry_run": false}); got != want {
		t.Errorf("real run from Dot under python = %s, want %s", got, want)
	}
	f.setKeysOwner(StageOwnerKernel)
	for cid, l := range map[string]*ShareLink{stageOAuthDuetClient: a, stageOAuthStageWebClient: b} {
		o := decodeRevokeKeys(t, f.revokeKeys(keyOwnerSeat(cid), map[string]any{"link_ids": []string{l.LinkID}, "dry_run": false}))
		if o.DryRun || o.Revoked == nil || *o.Revoked != 1 {
			t.Errorf("real run from %s = %+v", cid, o)
		}
	}
}
