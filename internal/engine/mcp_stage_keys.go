// mcp_stage_keys.go — revoke_keys on the scoped "stage" tool set: the
// kernel-native, owner-only revoke of Stage share links (keys).
//
// Why a native tool. Once group:stage-keys names the kernel (the live node,
// since 2026-12-14), POST /v1/stage/keys/{id}/revoke answers 409
// kernel_owns_keys to every caller and writes nothing (stageKeysFenceOpen,
// serve_share_links.go). That fence stays exactly as it is: it is what keeps a
// Python mirror from revoking the kernel's keys. Its own doc comment names the
// kernel as the only writer from then on, with the importer, pairing and the
// native stage tools calling the store in-process past it. This is that
// native writer for revokes. It has no Python twin; the name and the result
// are the kernel's own, in the style of the other native tools (a str result
// holding Python json.dumps text, pyJSON).
//
// Who may call. Only the owner principal, on the OAuth door: a registered
// OAuth seat (stageOAuthSeats) whose door-recorded principal is oauthActor
// (chaz), with the door's own grant record on the context and naming the same
// client. A guest, a key-door caller (attributed to its own share link, with
// Who set, and refused this tool before its handler, stage_key_scope.go), the
// claude.ai client (legacy claude-web), a relayed non-owner principal, an
// unregistered client and a caller no door attributed (an operator on the main
// listener) are refused.
// Nothing a caller passes is read for this: only what the door recorded.
//
// Who may revoke for real. A dry run is open to every owner seat above. A
// real run (dry_run=false) is narrower: only the Duet seat (cog-duet) and
// the owner's own Stage Web seat (stage-web) may end keys
// (stageRevokeKeysRealSeats). Dot and Codex, model seats on other surfaces,
// may plan a revoke but not carry it out, so a key cut off for good is cut
// off from one of two known seats. A refused real run writes nothing.
//
// What it does. The caller names exactly which links to end, by link id
// and/or by fingerprint (the first 12 hex digits of sha256 of the raw key,
// which is a prefix of the stored integrity hash, so no raw value is ever
// needed). holder and status only narrow that list; there is no revoke-all.
// dry_run defaults to true: it changes nothing and returns what would be
// revoked, with counts per holder and per fingerprint. dry_run=false revokes
// each planned link through ShareLinkStore.Revoke, so the ledger is written
// before memory as for every revoke, and returns the same summary plus
// revoked and failed counts. A real run also needs the kernel to own the key
// store (group:stage-keys = kernel); while Python owns it, the HTTP route is
// the revoke path and this tool refuses rather than diverge from Python.
//
// Ids and fingerprints that match nothing, that name an already revoked
// link, that the filters leave out, or (for a fingerprint) that match more
// than one link, are reported, not errors, and are never revoked. No raw key
// value or full hash is ever read, returned or logged here.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// StageKeyStore is revoke_keys' view of the share-link store
// (*ShareLinkStore in production).
type StageKeyStore interface {
	PlanRevoke(sel ShareLinkRevokeSelection) (ShareLinkRevokePlan, error)
	Revoke(linkID string) (*ShareLink, error)
}

const (
	stageRevokeKeysNotOwner = "revoke_keys is the owner's alone: only Chaz's own registered connector seat may revoke keys; nothing was revoked"
	stageRevokeKeysNotOwned = "the kernel does not own the key store (" + StageKeysSubject + " is not kernel); " +
		"revoke through the Stage while it owns the keys; nothing was revoked"
	stageRevokeKeysNotRealSeat = "a real revoke runs only from the Duet seat or Chaz's own Stage Web seat; " +
		"this seat may dry-run only; nothing was revoked"
)

// stageRevokeKeysRealSeats are the owner seats (client ids) that may run
// revoke_keys with dry_run=false. Every other owner seat may dry-run only.
var stageRevokeKeysRealSeats = map[string]bool{
	stageOAuthDuetClient:     true,
	stageOAuthStageWebClient: true,
}

const stageRevokeKeysDescription = "Revoke Stage keys (share links) the kernel owns. Owner only (Chaz's own connector seats);\n" +
	"    a real revoke (dry_run=false) runs only from the Duet seat or Chaz's Stage Web seat.\n" +
	"    Name exactly which keys: `link_ids` and/or `fingerprints` (12 lowercase hex digits, the start of sha256 of\n" +
	"    the key value). There is no revoke-all. `holder` (the issued-to actor) and `status` (live or expired) only\n" +
	"    narrow the named keys. `dry_run` defaults to true and changes nothing; pass dry_run=false to revoke.\n" +
	"    Output JSON: {dry_run, kernel_owns_keys, matched, targets: [{link_id, fingerprint, holder, kind, surface,\n" +
	"    status}], by_holder, by_fingerprint, already_revoked, unknown, excluded: [{ref, link_id, reason}],\n" +
	"    ambiguous: [{fingerprint, link_ids}]} and, when not a dry run, {revoked, failed, failures: [{link_id,\n" +
	"    reason}]}. Never returns a key value."

// registerStageKeysTools adds revoke_keys. Called from registerStageTools.
func (m *MCPServer) registerStageKeysTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:        "revoke_keys",
		Title:       "Revoke Stage keys",
		Description: stageRevokeKeysDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Revoke Stage keys", ReadOnlyHint: false,
			DestructiveHint: stageBool(true), IdempotentHint: true, OpenWorldHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "revoke_keysArguments",
			Properties: map[string]*jsonschema.Schema{
				"link_ids":     {Type: "array", Title: "Link Ids", Items: &jsonschema.Schema{Type: "string"}, Default: json.RawMessage("[]")},
				"fingerprints": {Type: "array", Title: "Fingerprints", Items: &jsonschema.Schema{Type: "string"}, Default: json.RawMessage("[]")},
				"holder":       {Type: "string", Title: "Holder", Default: json.RawMessage(`""`)},
				"status":       {Type: "string", Title: "Status", Default: json.RawMessage(`""`)},
				"dry_run":      {Type: "boolean", Title: "Dry Run", Default: json.RawMessage("true")},
			},
		},
		OutputSchema: stageTextOutputSchema("revoke_keys"),
	}, stageRawText(stageRevokeKeysArgs, m.stageRevokeKeysText))
}

type stageRevokeKeysIn struct {
	Sel    ShareLinkRevokeSelection
	DryRun bool
}

// stageRevokeKeysArgs decodes revoke_keys' arguments strictly: the lists are
// JSON arrays of strings, the filters strings, dry_run a JSON boolean. Any
// other argument is refused, so a misspelt filter never widens a revoke.
func stageRevokeKeysArgs(raw json.RawMessage) (stageRevokeKeysIn, error) {
	in := stageRevokeKeysIn{DryRun: true}
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	for k := range args {
		switch k {
		case "link_ids", "fingerprints", "holder", "status", "dry_run":
		default:
			return in, fmt.Errorf("unknown argument %q", clipRunes(k, 64))
		}
	}
	strList := func(name string) ([]string, error) {
		v, ok := args[name]
		if !ok {
			return nil, nil
		}
		var out []string
		if strings.TrimSpace(string(v)) == "null" || json.Unmarshal(v, &out) != nil {
			return nil, fmt.Errorf("%s must be a list of strings", name)
		}
		return out, nil
	}
	if in.Sel.LinkIDs, err = strList("link_ids"); err != nil {
		return in, err
	}
	for i, id := range in.Sel.LinkIDs {
		in.Sel.LinkIDs[i] = strings.TrimSpace(id)
	}
	if in.Sel.Fingerprints, err = strList("fingerprints"); err != nil {
		return in, err
	}
	for i, fp := range in.Sel.Fingerprints {
		in.Sel.Fingerprints[i] = normalizeShareLinkFingerprint(fp)
	}
	empty := ""
	if in.Sel.Holder, err = stageStrArg(args, "holder", &empty); err != nil {
		return in, err
	}
	if in.Sel.Status, err = stageStrArg(args, "status", &empty); err != nil {
		return in, err
	}
	in.Sel.Holder = strings.TrimSpace(in.Sel.Holder)
	in.Sel.Status = strings.ToLower(strings.TrimSpace(in.Sel.Status))
	if v, ok := args["dry_run"]; ok {
		if err := json.Unmarshal(v, &in.DryRun); err != nil || strings.TrimSpace(string(v)) == "null" {
			return in, fmt.Errorf("dry_run must be true or false")
		}
	}
	return in, nil
}

// stageCallerIsKeyOwner reports whether the caller is the owner principal on
// the OAuth door (see the file header). Only the door's own records are read.
func stageCallerIsKeyOwner(ctx context.Context) bool {
	sess, onDoor := stageOAuthGrantFromContext(ctx)
	if !onDoor {
		return false
	}
	a, ok := stageAttributionFromContext(ctx)
	if !ok || a.Guest != "" || a.Legacy || a.Who != "" {
		return false
	}
	if a.ClientID == "" || a.ClientID != sess.ClientID {
		return false
	}
	if _, seat := stageOAuthSeats[a.ClientID]; !seat {
		return false
	}
	principal, _ := a.Origin["principal"].(string)
	return principal == oauthActor
}

// stageRevokeKeysText is revoke_keys' body.
func (m *MCPServer) stageRevokeKeysText(ctx context.Context, in stageRevokeKeysIn) string {
	w := m.stageReady()
	if w == nil || w.b.Keys == nil {
		return stageErr(stageNotReady, true)
	}
	if !stageCallerIsKeyOwner(ctx) {
		return stageErr(stageRevokeKeysNotOwner, false)
	}
	a, _ := stageAttributionFromContext(ctx)
	if !in.DryRun && !stageRevokeKeysRealSeats[a.ClientID] {
		return stageErr(stageRevokeKeysNotRealSeat, false)
	}
	owned := w.b.KernelMayWrite(StageKeysSubject)
	if !in.DryRun && !owned {
		return stageErr(stageRevokeKeysNotOwned, false)
	}
	plan, err := w.b.Keys.PlanRevoke(in.Sel)
	if err != nil {
		return stageErr(err.Error()+"; nothing was revoked", false)
	}

	out := pyObj{{"dry_run", in.DryRun}, {"kernel_owns_keys", owned}, {"matched", len(plan.Targets)}}
	targets := make([]pyObj, 0, len(plan.Targets))
	for _, t := range plan.Targets {
		targets = append(targets, pyObj{{"link_id", t.LinkID}, {"fingerprint", t.Fingerprint}, {"holder", t.Holder},
			{"kind", t.Kind}, {"surface", t.Surface}, {"status", t.Status}})
	}
	out = append(out, pyKV{"targets", targets},
		pyKV{"by_holder", stageCountObj(plan.ByHolder())},
		pyKV{"by_fingerprint", stageCountObj(plan.ByFingerprint())},
		pyKV{"already_revoked", stageNonNil(plan.AlreadyRevoked)},
		pyKV{"unknown", stageNonNil(plan.Unknown)})
	excluded := make([]pyObj, 0, len(plan.Excluded))
	for _, e := range plan.Excluded {
		excluded = append(excluded, pyObj{{"ref", e.Ref}, {"link_id", e.LinkID}, {"reason", e.Reason}})
	}
	ambiguous := make([]pyObj, 0, len(plan.Ambiguous))
	for _, x := range plan.Ambiguous {
		ambiguous = append(ambiguous, pyObj{{"fingerprint", x.Fingerprint}, {"link_ids", x.LinkIDs}})
	}
	out = append(out, pyKV{"excluded", excluded}, pyKV{"ambiguous", ambiguous})

	if in.DryRun {
		slog.Info("stage: revoke_keys dry run", "client", a.ClientID, "matched", len(plan.Targets),
			"already_revoked", len(plan.AlreadyRevoked), "unknown", len(plan.Unknown),
			"excluded", len(plan.Excluded), "ambiguous", len(plan.Ambiguous))
		return pyJSON(out)
	}

	revoked := 0
	revokedIDs := make([]string, 0, len(plan.Targets))
	failures := make([]pyObj, 0)
	for _, t := range plan.Targets {
		_, err := w.b.Keys.Revoke(t.LinkID)
		switch {
		case err == nil:
			revoked++
			revokedIDs = append(revokedIDs, t.LinkID)
		case errors.Is(err, ErrShareLinkLedgerAppendFailed):
			failures = append(failures, pyObj{{"link_id", t.LinkID}, {"reason", "ledger_unavailable: still live"}})
		case errors.Is(err, ErrShareLinkNotFound):
			// Revoked or superseded between the plan and the write.
			failures = append(failures, pyObj{{"link_id", t.LinkID}, {"reason", "gone before the revoke"}})
		default:
			failures = append(failures, pyObj{{"link_id", t.LinkID}, {"reason", "revoke failed"}})
		}
	}
	slog.Info("stage: revoke_keys", "client", a.ClientID, "matched", len(plan.Targets),
		"revoked", revoked, "failed", len(failures), "link_ids", strings.Join(revokedIDs, ","))
	out = append(out, pyKV{"revoked", revoked}, pyKV{"failed", len(failures)}, pyKV{"failures", failures})
	return pyJSON(out)
}

// stageCountObj is a count map as an object with sorted keys.
func stageCountObj(m map[string]int) pyObj {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(pyObj, 0, len(keys))
	for _, k := range keys {
		out = append(out, pyKV{k, m[k]})
	}
	return out
}

func stageNonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
