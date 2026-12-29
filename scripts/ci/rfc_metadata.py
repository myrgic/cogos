"""Read-only mechanical RFC check for pull_request, not a test router or approval."""
import json
import os
import re
import subprocess
import sys
from pathlib import Path


def git(*args):
    return subprocess.check_output(["git", *args])


DIR = re.compile(rb"docs/(?:rfc-drafts|rfcs)/[^/]+\.md\Z")
REF = re.compile(r"docs/(?:rfc-drafts|rfcs)/[a-zA-Z0-9][a-zA-Z0-9._-]*\.md\Z")


def blob(revision, path):
    # Literal tree lookup: symlinks and submodules are not design documents.
    entry = git("--literal-pathspecs", "ls-tree", "-z", revision, "--", path)
    if not entry:
        return None
    mode, kind, oid = entry.split(b"\t", 1)[0].split()
    if (mode, kind) != (b"100644", b"blob"):
        raise ValueError("not a regular non-executable document: " + repr(path))
    return oid


def check(pr):
    base, head = pr["base"]["sha"], pr["head"]["sha"]
    for rev in (base, head):
        if not re.fullmatch("[0-9a-f]{40}", rev):
            raise ValueError("invalid event revision")
    # Three-dot compares the actual proposal, not newer base-branch edits.
    # No path filter or rename heuristics: additions/deletions are explicit.
    paths = git("diff", "--no-ext-diff", "--no-renames", "--name-only", "-z",
                base + "..." + head, "--").split(b"\0")
    changed = [p for p in paths if p]
    rfcs = [p for p in changed if DIR.fullmatch(p)]
    refs = set()
    for line in (pr.get("body") or "").splitlines():
        if line.startswith("RFC:"):
            ref = line[4:].strip()
            if not REF.fullmatch(ref):
                raise ValueError("RFC: expects one exact repo-relative RFC path per line")
            refs.add(ref)
    for ref in sorted(refs):
        if blob(base, ref) is None:
            raise ValueError("RFC reference missing on target revision: " + repr(ref))
        if blob(head, ref) is None:
            raise ValueError("RFC reference removed in proposal: " + repr(ref))
    for path in rfcs:
        oid = blob(head, path)
        if oid is None:  # deletion; nothing to read from head
            continue
        # Guard memory before reading content. Existing RFCs are well below 2 MiB.
        if int(git("cat-file", "-s", oid)) > 2 * 1024 * 1024:
            raise ValueError("RFC exceeds the 2 MiB metadata-check limit: " + repr(path))
        content = git("cat-file", "blob", oid).decode("utf-8")
        # Public RFCs put the title first, optionally after YAML frontmatter.
        lines = content.splitlines()
        if lines and lines[0] == "---":
            try:
                lines = lines[lines.index("---", 1) + 1:]
            except ValueError:
                raise ValueError("unterminated frontmatter: " + repr(path))
        first = next((line for line in lines if line.strip()), "")
        if not re.fullmatch(r"# [^\s].*", first):
            raise ValueError("missing top-level title: " + repr(path))
    classification = ("no RFC documents changed" if not rfcs else
                      "only RFC documents changed" if len(rfcs) == len(changed) else
                      "mixed change: RFC documents and other paths")
    return (f"{classification}; {len(rfcs)} RFC path change(s), {len(refs)} base reference(s); "
            f"base={base} head={head}. Metadata only; not approval or implementation testing.")


if __name__ == "__main__":
    try:
        with Path(os.environ["GITHUB_EVENT_PATH"]).open(encoding="utf-8") as event:
            print(check(json.load(event)["pull_request"]))
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError) as exc:
        sys.exit("RFC metadata check failed: " + str(exc))
