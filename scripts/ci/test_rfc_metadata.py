"""Offline CLI fixtures for RFC metadata; uses only temporary git objects."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("rfc_metadata.py").resolve()


class MetadataTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.repo = Path(tmp.name)
        self.git("init", "-q")
        self.write("docs/rfc-drafts/known.md", "# Known\n")
        self.base = self.commit()
        self.head = self.base

    def git(self, *args):
        return subprocess.check_output(["git", "-c", "user.name=fixture", "-c",
                                        "user.email=test@example.invalid", *args], cwd=self.repo)

    def write(self, path, data):
        path = self.repo / path
        path.parent.mkdir(exist_ok=True, parents=True)
        path.write_text(data)

    def commit(self):
        self.git("add", "-A")
        self.git("commit", "-qm", "fixture")
        return self.git("rev-parse", "HEAD").decode().strip()

    def check(self, body="", ok=True):
        event = self.repo / ".git/event.json"
        event.write_text(json.dumps({"pull_request": {"base": {"sha": self.base},
                        "head": {"sha": self.head}, "body": body}}))
        p = subprocess.run([sys.executable, "-I", str(SCRIPT)], cwd=self.repo,
                           env={**os.environ, "GITHUB_EVENT_PATH": str(event)},
                           capture_output=True, text=True)
        self.assertEqual(p.returncode, 0 if ok else 1, p.stdout + p.stderr)
        return p.stdout + p.stderr

    def test_unrelated_and_optional_implementation_link(self):
        self.write("code.go", "package code\n")
        self.head = self.commit()
        self.assertIn("no RFC documents changed", self.check())
        self.assertIn("1 base reference(s)", self.check("RFC: docs/rfc-drafts/known.md"))

    def test_draft_and_mixed_changes(self):
        self.write("docs/rfc-drafts/new.md", "---\ntype: rfc-draft\n---\n\n# New\n")
        self.head = self.commit()
        self.assertIn("only RFC documents changed", self.check())
        self.write("workflow.yml", "new: true\n")
        self.head = self.commit()
        self.assertIn("mixed change", self.check())

    def test_title_required(self):
        self.write("docs/rfcs/0200-example.md", "no title\n```\n# Not a title\n```\n")
        self.head = self.commit()
        self.assertIn("missing top-level title", self.check(ok=False))

    def test_head_only_reference_not_accepted(self):
        self.write("docs/rfc-drafts/new.md", "# New\n")
        self.head = self.commit()
        self.assertIn("missing on target revision", self.check("RFC: docs/rfc-drafts/new.md", False))

    def test_requires_literal_repo_relative_reference(self):
        for ref in ["", "../docs/rfc-drafts/known.md", "docs/rfc-drafts/../known.md",
                    "https://example.invalid/paper.md"]:
            with self.subTest(ref=ref):
                self.assertIn("exact repo-relative", self.check("RFC: " + ref, False))

    def test_rejects_symlink_without_following_it(self):
        (self.repo / "docs/rfc-drafts/link.md").symlink_to("known.md")
        self.head = self.commit()
        self.assertIn("not a regular", self.check(ok=False))

    def test_deleted_rfc_still_counted_and_ordinary_ci_not_routed(self):
        (self.repo / "docs/rfc-drafts/known.md").unlink()
        self.write("new/path", "unrelated\n")
        self.head = self.commit()
        self.assertIn("mixed change", self.check())

    def test_reference_removed_by_the_same_pr_fails(self):
        (self.repo / "docs/rfc-drafts/known.md").unlink()
        self.head = self.commit()
        self.assertIn("removed in proposal", self.check("RFC: docs/rfc-drafts/known.md", False))

    def test_unknown_base_or_head_fails_not_skips(self):
        self.head = "0" * 40
        self.assertIn("check failed", self.check(ok=False))


if __name__ == "__main__":
    unittest.main()
