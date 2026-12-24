# Generates calls.json: runs cog-workspace's real hook producers with the
# kernel send stubbed and records each request body. Timestamps are replaced
# with @@TS@@ (isoformat) and @@TSZ@@ (presence); the Go test rewrites them to
# now. Generated from chazmaniandinkle/cog-workspace 2f2e97d0:
#   python3 -I capture.py <cog-workspace checkout> <out>/calls.json
# then keep the entries that have a body.
"""Run cog-workspace's real hook producers with the HTTP send stubbed; print captured calls as JSON."""
import importlib.util, io, json, os, re, sys, types, contextlib
from pathlib import Path

CW = Path(sys.argv[1]).resolve()
OUT = Path(sys.argv[2])
FAKE_WS = "/home/cog-user/workspaces/cog"
FAKE_TTD = "/home/cog-user/workspaces/myrgic/thinking-through-distinction-internal"
SID = "0b1c2d3e-0000-4000-8000-00000000abcd"
os.environ.update({
    "COGOS_WORKSPACE": FAKE_WS, "TTD_REPO": FAKE_TTD, "COGOS_KERNEL_URL": "http://127.0.0.1:9",
    "COGOS_NODE_ID": "node-fake", "COGOS_RUN_DIR": str(OUT.parent / "run"), "COGOS_HOOK_LOG": str(OUT.parent / "run" / "hooks.log"),
    "DOC_ACTIVITY_CANARY_LAND_S": "0",
})
for k in ("CLAUDE_SESSION_ID", "COGOS_URL", "COGOS_PRESENCE_BUS"):
    os.environ.pop(k, None)

captured = []
current = {"name": None}

def stub_request(method, url, *, workspace=None, body=None, headers=None, deadline_s=None, max_bytes=None, grant_source=None, **kw):
    path = "/" + url.split("/", 3)[3]
    captured.append({"name": current["name"], "method": method, "path": path, "body": body.decode()})
    return types.SimpleNamespace(status=200, body=b'{"ok": true, "seq": 1, "hash": "h"}', grant_sent=True, why=None)

stub = types.SimpleNamespace(request=stub_request, read_hook_grant=lambda *a, **k: "fake-hook-grant",
                             kernel_base_url=lambda *a, **k: "http://127.0.0.1:9")

def load(path, name):
    spec = importlib.util.spec_from_file_location(name, str(path))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    mod.kernel_grant = stub
    return mod

sys.path.insert(0, str(CW / ".cog/lib"))
import doc_activity as da  # noqa
da.kernel_grant = stub
import doc_activity_canary as dac  # noqa
dac._poll_probe_bus = lambda *a, **k: True

def run(name, fn):
    current["name"] = name
    before = len(captured)
    with contextlib.redirect_stdout(io.StringIO()):
        fn()
    if len(captured) == before:
        captured.append({"name": name, "method": None, "path": None, "body": None})

def hook_payload(tool, ti, sid=SID):
    d = {"hook_event_name": "PostToolUse", "tool_name": tool, "tool_input": ti}
    if sid is not None:
        d["session_id"] = sid
    return json.dumps(d)

ws = lambda rel: f"{FAKE_WS}/{rel}"
# doc_activity.run_hook
run("doc hook Edit", lambda: da.run_hook(hook_payload("Edit", {"file_path": ws("research/x.md"), "old_string": "a", "new_string": "b"})))
run("doc hook Write", lambda: da.run_hook(hook_payload("Write", {"file_path": ws("architecture/a b.cog.md"), "content": "x"})))
run("doc hook MultiEdit non-ASCII", lambda: da.run_hook(hook_payload("MultiEdit", {"file_path": ws("research/café/Ünïcode 文書.md"), "edits": []})))
run("doc hook MultiEdit NFD", lambda: da.run_hook(hook_payload("MultiEdit", {"file_path": ws("research/cafe\u0301-notes.md"), "edits": []})))
run("doc hook NotebookEdit md", lambda: da.run_hook(hook_payload("NotebookEdit", {"notebook_path": ws("research/notebook-notes.md"), "new_source": "x"})))
run("doc hook NotebookEdit ipynb", lambda: da.run_hook(hook_payload("NotebookEdit", {"notebook_path": ws("research/n.ipynb"), "new_source": "x"})))
run("doc hook Edit no session id", lambda: da.run_hook(hook_payload("Edit", {"file_path": ws(".cog/mem/semantic/y.cog.md")}, sid=None)))
run("doc hook Edit commas ampersand", lambda: da.run_hook(hook_payload("Edit", {"file_path": ws(".cog/mem/semantic/Skills, MCP & Tools (v2) @team+x.cog.md")})))
# run_commit
run("doc commit with sha", lambda: da.run_commit("ttd", FAKE_TTD, "0123abcdef0123abcdef0123abcdef0123abcdef", ["chapters/one.md", "corpus/two.tex"]))
run("doc commit without sha", lambda: da.run_commit("ttd", FAKE_TTD, "", ["research/notes.org"]))
# fswatch emit: the heredoc in doc_activity_watch.sh, run as written
sh = (CW / ".cog/lib/doc_activity_watch.sh").read_text()
snippet = sh.split("<<'PY'", 1)[1].split("\n", 1)[1].split("\nPY\n", 1)[0]
def fswatch():
    saved = sys.argv
    sys.argv = ["-", f"{FAKE_TTD}/chapters/two.md", "ttd", FAKE_TTD]
    try:
        exec(compile(snippet, "doc_activity_watch.sh:heredoc", "exec"), {"__name__": "__main__"})
    finally:
        sys.argv = saved
run("doc fswatch", fswatch)
# canary
run("doc canary probe", lambda: dac.probe())
# presence
ps = load(CW / ".cog/hooks/session-start.d/51-presence-started.py", "_ps")
pe = load(CW / ".cog/hooks/session-end.d/51-presence-ended.py", "_pe")
def presence(mod):
    def f():
        saved = sys.stdin
        sys.stdin = io.StringIO(json.dumps({"hook_event_name": "x", "session_id": SID}))
        try:
            mod.main()
        finally:
            sys.stdin = saved
    return f
run("presence started", presence(ps))
run("presence ended", presence(pe))
# attention
at = load(CW / ".cog/hooks/post-tool-use.d/16-attention-signal.py", "_at")
W = at.WORKSPACE_ROOT
def attn(tool, ti, sid=SID):
    def f():
        saved = sys.stdin
        sys.stdin = io.StringIO(hook_payload(tool, ti, sid))
        try:
            at.main()
        finally:
            sys.stdin = saved
    return f
long_pat = ("func \\(s \\*Server\\) handle[A-Z]\\w+\\(w http\\.ResponseWriter, r \\*http\\.Request\\) " * 4)[:200]
assert len(long_pat) == 200
run("attention Read", attn("Read", {"file_path": str(W / "research/x.md")}))
run("attention Edit", attn("Edit", {"file_path": str(W / "internal/engine/serve.go")}))
run("attention Write", attn("Write", {"file_path": str(W / ".cog/mem/working/y.cog.md")}))
run("attention Grep path", attn("Grep", {"pattern": "bus_id", "path": str(W / "internal")}))
run("attention Grep root", attn("Grep", {"pattern": "bus_id", "path": str(W)}))
run("attention Grep pattern", attn("Grep", {"pattern": "func \\w+\\(ctx context\\.Context\\) \\{"}))
run("attention Grep 200-char pattern", attn("Grep", {"pattern": long_pat}))
run("attention Glob", attn("Glob", {"pattern": "**/*.go"}))
run("attention Glob braces", attn("Glob", {"pattern": "src/**/*.{ts,tsx}"}))
run("attention Read CJK", attn("Read", {"file_path": str(W / "research/日本語/メモ.md")}))
run("attention Read no session id", attn("Read", {"file_path": str(W / "README.md")}, sid=None))

TS = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}\+00:00")
TSZ = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ")
for c in captured:
    if c["body"]:
        c["body"] = TSZ.sub("@@TSZ@@", TS.sub("@@TS@@", c["body"]))
OUT.write_text(json.dumps(captured, indent=1, ensure_ascii=False) + "\n")
print(len(captured), "entries;", sum(1 for c in captured if c["body"]), "with a body")
