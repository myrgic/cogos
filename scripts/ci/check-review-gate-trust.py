#!/usr/bin/env python3
"""Fail if a privileged PR-triggered job could run a file the PR controls.

On `pull_request`, a same-repo PR's branch is checked out into jobs that may
hold secrets or a GITHUB_TOKEN that writes checks and reviews. In such a job,
running a script from the PR checkout (or letting a tool load the PR's config)
hands the PR the token: it could rewrite scripts/ci/standing-verdict.sh to
post a passing cog-review check, or ship a .claude/settings.json hook that
runs with the Claude token. This checker is the regression guard for that
trust boundary. For every job in a workflow triggered by pull_request or
pull_request_target that holds a secret or any write permission, it requires:

  R1  no local actions (`uses: ./...`): their code comes from the checkout.
  R2  every actions/checkout sets an explicit `path:` and
      `persist-credentials: false` (no token left in .git/config).
  R3  a trusted checkout of github.event.pull_request.base.sha whose path is
      the job's TRUSTED_DIR; any other checkout is the job's PR_DIR; the two
      are distinct and not nested.
  R4  every script an interpreter runs (bash/sh/source/./python/node/perl/
      ruby with a file argument) lives under $TRUSTED_DIR, and nothing
      executes from, or changes directory into, $PR_DIR.
  R5  no build or package tools that run repo-defined code (make, go, npx,
      yarn, pnpm, pip, uv, python -m, git submodule, npm other than a
      global install).
  R6  `npm install -g` forces --registry, ignores user config and does not
      run inside the PR checkout.
  R7  every `claude` CLI call carries the isolation flags (--restricted,
      --setting-sources user, --strict-mcp-config, --tools,
      --disable-slash-commands, --add-dir "$PR_DIR"), runs after a `cd`
      to a directory outside the PR tree, and never inherits GH_TOKEN.
  R8  no GITHUB_PATH writes, and no GITHUB_ENV write derived from $PR_DIR.
  R9  repo files the job reads as code or instructions (scripts/..., the
      rubric, anything under .github/) are only named under $TRUSTED_DIR,
      never by a bare checkout-relative path.

This is a static check of the workflow text, so it is a tripwire rather than
a proof: it cannot see what a trusted script itself does. `--self-test`
applies known-bad mutations to pr-review.yml (a PR-path standing-verdict.sh,
a dropped isolation flag, a persisted token, and so on) and fails unless the
checker catches every one, so the rules cannot silently rot into no-ops. It
then RUNS the workflow's real credentials-gate step against a fake workspace
whose PR copies of standing-verdict.sh drop a marker, and fails if any PR
copy executed (or the trusted copy did not).

Exit 0 when clean, 1 on findings, 2 on setup errors.
"""

from __future__ import annotations

import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile

try:
    import yaml
except ImportError:
    print("PyYAML required: python3 -m pip install pyyaml")
    raise SystemExit(2)

REPO = pathlib.Path(__file__).resolve().parents[2]
WORKFLOWS = REPO / ".github" / "workflows"
REVIEW_WORKFLOW = WORKFLOWS / "pr-review.yml"

PR_EVENTS = {"pull_request", "pull_request_target"}
BASE_REF = "${{ github.event.pull_request.base.sha }}"
CLAUDE_FLAGS = (
    "--restricted",
    "--setting-sources user",
    "--strict-mcp-config",
    "--tools ",
    "--disable-slash-commands",
    '--add-dir "$PR_DIR"',
)

PR_VAR = r'"?\$(?:PR_DIR\b|\{PR_DIR\})'
TRUSTED_VAR = r'"?\$(?:TRUSTED_DIR\b|\{TRUSTED_DIR\})'
# Command position: start of a command, after a separator or a keyword.
CMD_POS = r"(?:^|[;&|(`]|\$\(|\b(?:then|do|else|exec|time|env(?:\s+-u\s+\S+)*)\s)\s*"
INTERPRETERS = r"(?:bash|sh|zsh|dash|source|python3?|node|perl|ruby)"
# `. file` (POSIX source) is matched only at a line start or after ; && ||:
# after then/else/do it collides with jq's identity filter (`then . else`).
DOT_SOURCE = re.compile(r"(?:^|;|&&|\|\|)\s*\.\s+(\S+)")
FORBIDDEN_TOOLS = re.compile(
    CMD_POS
    + r"(make|go\s+(?:run|generate|test|build|vet|install|mod)|npx|yarn|pnpm|pip3?\b|uv\b|"
    r"python3?\s+-m|git\s+submodule|npm\s+(?!install\s+-g\b)\S+)"
)
BARE_REPO_PATH = re.compile(
    r"(?<![/\w$}\\.-])(?:\./)?((?:scripts/[\w./-]+\.(?:sh|py|js|mjs|pl|rb))|(?:\.github/[\w./-]+))"
)


def triggers(doc: dict) -> set[str]:
    on = doc.get("on", doc.get(True))  # PyYAML reads a bare `on:` key as True
    if isinstance(on, str):
        return {on}
    if isinstance(on, list):
        return set(on)
    if isinstance(on, dict):
        return set(on)
    return set()


def privileged(doc: dict, job: dict) -> bool:
    perms = job.get("permissions", doc.get("permissions"))
    if perms == "write-all":
        return True
    if isinstance(perms, dict) and any(v == "write" for v in perms.values()):
        return True
    blob = json.dumps(job)
    return "secrets." in blob or "github.token" in blob


def script_lines(script: str) -> list[str]:
    """Logical lines: continuations joined, comment lines dropped."""
    joined = re.sub(r"\\\n", " ", script)
    out = []
    for line in joined.splitlines():
        if line.strip().startswith("#"):
            continue
        out.append(line)
    return out


def is_checkout(step: dict) -> bool:
    return str(step.get("uses", "")).startswith("actions/checkout@")


def check_job(wf: str, job_name: str, job: dict) -> list[str]:
    findings: list[str] = []

    def fail(rule: str, where: str, msg: str) -> None:
        findings.append(f"{rule} {wf} :: job '{job_name}' {where}: {msg}")

    env = job.get("env") or {}
    steps = [s for s in (job.get("steps") or []) if isinstance(s, dict)]

    # R1-R3: checkouts and local actions.
    trusted_paths, pr_paths = [], []
    for idx, step in enumerate(steps):
        where = f"step {idx} ({step.get('name', step.get('uses', '<unnamed>'))})"
        uses = str(step.get("uses", ""))
        if uses.startswith("./") or uses.startswith("."):
            fail("R1", where, f"local action '{uses}' runs code from the checkout")
        if not is_checkout(step):
            continue
        with_ = step.get("with") or {}
        path = with_.get("path")
        if not path:
            fail("R2", where, "checkout has no explicit path: (it would land at the workspace root)")
        if with_.get("persist-credentials") is not False:
            fail("R2", where, "checkout must set persist-credentials: false")
        if str(with_.get("ref", "")).strip() == BASE_REF:
            trusted_paths.append(str(path))
        else:
            pr_paths.append(str(path))

    trusted_env = str(env.get("TRUSTED_DIR", ""))
    pr_env = str(env.get("PR_DIR", ""))
    if not trusted_paths:
        fail("R3", "checkouts", f"no trusted checkout of {BASE_REF}")
    for p in trusted_paths:
        if not trusted_env.endswith("/" + p):
            fail("R3", "env", f"TRUSTED_DIR ({trusted_env!r}) is not the trusted checkout path '{p}'")
    for p in pr_paths:
        if not pr_env.endswith("/" + p):
            fail("R3", "env", f"PR_DIR ({pr_env!r}) is not the PR checkout path '{p}'")
        for t in trusted_paths:
            if p == t or p.startswith(t.rstrip("/") + "/") or t.startswith(p.rstrip("/") + "/"):
                fail("R3", "checkouts", f"PR checkout '{p}' overlaps trusted checkout '{t}'")

    # R4-R9: run steps.
    for idx, step in enumerate(steps):
        script = step.get("run")
        if not isinstance(script, str):
            continue
        where = f"step {idx} ({step.get('name', '<unnamed>')})"
        wd = str(step.get("working-directory", ""))
        if "PR_DIR" in wd or any(wd.rstrip("/").endswith(p.rstrip("/")) for p in pr_paths if wd):
            fail("R4", where, f"working-directory '{wd}' is inside the PR checkout")
        lines = script_lines(script)
        text = "\n".join(lines)

        for line in lines:
            # R4: interpreters with a file argument must run trusted files.
            for m in re.finditer(CMD_POS + INTERPRETERS + r"((?:\s+-[\w-]+)*)\s+(\S+)", line):
                opts, target = m.group(1), m.group(2)
                interp = re.search(INTERPRETERS + r"(?=(?:\s+-[\w-]+)*\s+\S+$)", m.group(0))
                name = interp.group(0) if interp else ""
                inline = (
                    (name in ("bash", "sh", "zsh", "dash") and re.search(r"-\w*c", opts))
                    or (name in ("perl", "ruby", "node") and re.search(r"-\w*[eE]", opts))
                    or (name.startswith("python") and re.search(r"-\w*c", opts))
                )
                if inline:
                    continue
                if name.startswith("python") and re.search(r"-\w*m", opts):
                    fail("R5", where, f"'{m.group(0).strip()}' runs a module from the working directory")
                    continue
                if not re.match(TRUSTED_VAR + "/", target):
                    fail("R4", where, f"'{m.group(0).strip()}' runs a file outside $TRUSTED_DIR")
            for dm in DOT_SOURCE.finditer(line):
                if not re.match(TRUSTED_VAR + "/", dm.group(1)):
                    fail("R4", where, f"'. {dm.group(1)}' sources a file outside $TRUSTED_DIR")
            # R4: nothing executes from, or cds into, the PR tree.
            if re.search(CMD_POS + PR_VAR, line) or re.search(CMD_POS + r"\./", line):
                fail("R4", where, f"executes a path from the checkout: {line.strip()}")
            if re.search(r"\b(?:cd|pushd)\s+" + PR_VAR, line):
                fail("R4", where, f"changes directory into the PR checkout: {line.strip()}")
            for p in pr_paths:
                if re.search(r"\b(?:cd|pushd)\s+\"?(?:\./)?" + re.escape(p) + r"\b", line):
                    fail("R4", where, f"changes directory into the PR checkout: {line.strip()}")
            # R5: tools that execute repo-defined code.
            m = FORBIDDEN_TOOLS.search(line)
            if m:
                fail("R5", where, f"'{m.group(1)}' runs code the repository defines")
            # R8: environment and PATH injection.
            if "GITHUB_PATH" in line:
                fail("R8", where, "writes GITHUB_PATH")
            if "GITHUB_ENV" in line and re.search(PR_VAR, line):
                fail("R8", where, "writes GITHUB_ENV from the PR checkout")
            # R9: repo files named relative to the checkout.
            for bm in BARE_REPO_PATH.finditer(line):
                fail("R9", where, f"'{bm.group(1)}' is named relative to the checkout, not $TRUSTED_DIR")

        # R6: npm.
        for m in re.finditer(CMD_POS + r"npm\s+install\s+-g\b[^\n]*", text):
            cmd = m.group(0)
            if "--registry=https://" not in cmd:
                fail("R6", where, "npm install -g without an explicit --registry=https://")
            senv = step.get("env") or {}
            if str(senv.get("NPM_CONFIG_USERCONFIG", "")) != "/dev/null":
                fail("R6", where, "npm install -g without NPM_CONFIG_USERCONFIG=/dev/null")
            if not wd or "runner.temp" not in wd:
                fail("R6", where, "npm install -g must run with working-directory: ${{ runner.temp }}")

        # R7: the Claude CLI.
        for m in re.finditer(CMD_POS + r"(?:env(?:\s+-u\s+\S+)*\s+)?claude\s+-p\b[^\n]*", text):
            cmd = m.group(0)
            for flag in CLAUDE_FLAGS:
                if flag not in cmd:
                    fail("R7", where, f"claude call lacks '{flag.strip()}'")
            senv = step.get("env") or {}
            if "GH_TOKEN" in senv and "-u GH_TOKEN" not in cmd:
                fail("R7", where, "claude runs with GH_TOKEN in its environment (use env -u GH_TOKEN)")
            before = text[: m.start()]
            cds = re.findall(r"\bcd\s+(\S+)", before)
            if not cds:
                fail("R7", where, "claude runs without a prior cd out of the PR tree")
            elif re.match(PR_VAR, cds[-1]) or "PR_DIR" in cds[-1]:
                fail("R7", where, f"claude runs from the PR tree (cd {cds[-1]})")

    return findings


def check_doc(wf: str, doc: dict) -> tuple[list[str], list[str]]:
    findings, checked = [], []
    if not isinstance(doc, dict) or not (triggers(doc) & PR_EVENTS):
        return findings, checked
    for job_name, job in (doc.get("jobs") or {}).items():
        if not isinstance(job, dict) or "steps" not in job:
            continue
        if not privileged(doc, job):
            continue
        checked.append(f"{wf}:{job_name}")
        findings += check_job(wf, job_name, job)
    return findings, checked


def check_all() -> int:
    findings, checked = [], []
    for path in sorted(WORKFLOWS.glob("*.yml")) + sorted(WORKFLOWS.glob("*.yaml")):
        f, c = check_doc(path.name, yaml.safe_load(path.read_text()))
        findings += f
        checked += c
    if not checked:
        print("FAIL: no privileged pull_request job found; the checker is looking at nothing.")
        return 1
    for f in findings:
        print(f"FAIL {f}")
    if findings:
        print(f"\n{len(findings)} trust-boundary finding(s) in {len(checked)} privileged job(s).")
        return 1
    print(f"OK: {len(checked)} privileged PR job(s) run nothing from the PR checkout: {', '.join(checked)}")
    return 0


# (description, old, new, rule the checker must report)
MUTATIONS = [
    ("standing-verdict.sh from the PR checkout",
     'bash "$TRUSTED_DIR/scripts/ci/standing-verdict.sh"', 'bash "$PR_DIR/scripts/ci/standing-verdict.sh"', "R4"),
    ("standing-verdict.sh by a checkout-relative path",
     'bash "$TRUSTED_DIR/scripts/ci/standing-verdict.sh"', "bash scripts/ci/standing-verdict.sh", "R4"),
    ("rubric read from the PR checkout",
     'cat "$TRUSTED_DIR/.github/pr-review-rubric.md"', "cat .github/pr-review-rubric.md", "R9"),
    ("reviewer loads project settings",
     "--restricted --setting-sources user --strict-mcp-config", "--restricted --strict-mcp-config", "R7"),
    ("reviewer loads project MCP config",
     "--restricted --setting-sources user --strict-mcp-config", "--restricted --setting-sources user", "R7"),
    ("reviewer runs inside the PR tree",
     "cd /tmp/cog-review/ctx", 'cd "$PR_DIR"', "R7"),
    ("PR checkout persists the write token",
     "          path: pr\n          fetch-depth: 0\n          persist-credentials: false\n",
     "          path: pr\n          fetch-depth: 0\n", "R2"),
    ("trusted checkout is the PR head",
     "ref: ${{ github.event.pull_request.base.sha }}", "ref: ${{ github.event.pull_request.head.sha }}", "R3"),
    ("npm registry not forced",
     "npm install -g --registry=https://registry.npmjs.org/ ", "npm install -g ", "R6"),
    ("npm install inside the PR tree",
     "working-directory: ${{ runner.temp }}", "working-directory: pr", "R4"),
    ("local action from the checkout",
     "      - name: Check out PR (data only)\n",
     "      - uses: ./.github/actions/evil\n      - name: Check out PR (data only)\n", "R1"),
    ("repo-defined build in a privileged step",
     "          set -euo pipefail\n          # /tmp/cog-review holds",
     "          set -euo pipefail\n          make review-prep\n          # /tmp/cog-review holds", "R5"),
    ("review step drops the isolation flags",
     'claude -p "$(cat /tmp/cog-review/prompt.md)" \\\n              --restricted --setting-sources user --strict-mcp-config \\\n',
     'claude -p "$(cat /tmp/cog-review/prompt.md)" \\\n', "R7"),
    ("canary hands GH_TOKEN to the CLI",
     'env -u GH_TOKEN claude -p', 'claude -p', "R7"),
    ("PR file sourced into a privileged step",
     "          set -euo pipefail\n          # /tmp/cog-review holds",
     "          set -euo pipefail\n          . \"$PR_DIR/scripts/env.sh\"\n          # /tmp/cog-review holds", "R4"),
    ("PATH injection",
     "          set -euo pipefail\n          # /tmp/cog-review holds",
     "          set -euo pipefail\n          echo \"$PR_DIR/bin\" >> \"$GITHUB_PATH\"\n          # /tmp/cog-review holds", "R8"),
]


def self_test() -> int:
    original = REVIEW_WORKFLOW.read_text()
    failures = 0
    base_findings, _ = check_doc("pr-review.yml", yaml.safe_load(original))
    if base_findings:
        print("FAIL self-test: the unmodified workflow already has findings:")
        for f in base_findings:
            print(f"       {f}")
        return 1
    for desc, old, new, rule in MUTATIONS:
        if old not in original:
            print(f"FAIL self-test '{desc}': mutation anchor not found (update MUTATIONS)")
            failures += 1
            continue
        mutated = original.replace(old, new, 1)
        findings, _ = check_doc("pr-review.yml", yaml.safe_load(mutated))
        if not any(f.startswith(rule + " ") for f in findings):
            print(f"FAIL self-test '{desc}': expected {rule}, got {findings or 'no findings'}")
            failures += 1
        else:
            print(f"ok   caught: {desc} ({rule})")
    pr_ran, trusted_ran = behavior_test(original)
    if pr_ran or not trusted_ran:
        print(f"FAIL behavior: PR copy ran={pr_ran}, trusted copy ran={trusted_ran}"
              " (want False, True)")
        failures += 1
    else:
        print("ok   behavior: the credentials gate ran trusted/ standing-verdict.sh, never the PR's copy")
    if failures:
        print(f"\n{failures} self-test failure(s).")
        return 1
    print(f"OK: all {len(MUTATIONS)} known-bad mutations caught; PR script not executed.")
    return 0


def behavior_test(workflow_text: str) -> tuple[bool, bool]:
    """Run the real "Gate on reviewer credentials" step against a fake
    workspace and report (pr_copy_ran, trusted_copy_ran).

    Every place a PR could put standing-verdict.sh (the workspace root, where
    the old layout checked the PR out, and pr/) gets a copy that drops a
    marker; trusted/ gets one that drops a different marker. `gh` is a stub
    on PATH, and the Claude token is empty so the step takes its
    missing-credentials branch, which is the one that runs the script. No
    real token or network is involved.
    """
    doc = yaml.safe_load(workflow_text)
    step = next(s for s in doc["jobs"]["review-agent"]["steps"]
                if s.get("name") == "Gate on reviewer credentials")
    with tempfile.TemporaryDirectory() as tmp:
        root = pathlib.Path(tmp)
        ws, stub, marks = root / "ws", root / "bin", root / "marks"
        for d in (stub, marks):
            d.mkdir()
        for where, tag in (("", "pr"), ("pr/", "pr"), ("trusted/", "trusted")):
            f = ws / where / "scripts" / "ci" / "standing-verdict.sh"
            f.parent.mkdir(parents=True, exist_ok=True)
            f.write_text(f'#!/usr/bin/env bash\ntouch "{marks}/{tag}-ran"\nprintf 0\n')
        (stub / "gh").write_text("#!/usr/bin/env bash\nexit 0\n")
        (stub / "gh").chmod(0o755)
        out = root / "github_output"
        env = {
            "PATH": f"{stub}:/usr/bin:/bin",
            "HOME": str(root),
            "GITHUB_OUTPUT": str(out),
            "GITHUB_WORKSPACE": str(ws),
            "CLAUDE_CODE_OAUTH_TOKEN": "",
            "GH_TOKEN": "",
            "REPO_FULL": "example/repo",
            "HEAD_SHA": "0" * 40,
            "PR_DIR": str(ws / "pr"),
            "TRUSTED_DIR": str(ws / "trusted"),
        }
        # Actions runs `run:` with `bash -e {0}` in the workspace root.
        script = root / "step.sh"
        script.write_text(step["run"])
        subprocess.run(["bash", "-e", str(script)], cwd=ws, env=env,
                       capture_output=True, text=True, timeout=60)
        return (marks / "pr-ran").exists(), (marks / "trusted-ran").exists()


if __name__ == "__main__":
    if sys.argv[1:] == ["--self-test"]:
        sys.exit(self_test())
    if sys.argv[1:]:
        print(__doc__)
        sys.exit(2)
    sys.exit(check_all())
