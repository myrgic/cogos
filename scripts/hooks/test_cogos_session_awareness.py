#!/usr/bin/env python3
"""Tests for the session-awareness hook's grant on its peer-awareness read.

Everything is synthetic: a fake token in a fake vault under a temporary HOME,
and a fake kernel on 127.0.0.1 that records each request's method, target,
headers and body. No real vault or kernel is read.

Run: python3 -I scripts/hooks/test_cogos_session_awareness.py
"""
import http.server
import importlib.util
import json
import os
import re
import subprocess
import sys
import tempfile
import threading
import unittest
from pathlib import Path
from unittest import mock

sys.dont_write_bytecode = True  # no __pycache__ next to the hook

HOOK = Path(__file__).resolve().parent / "cogos_session_awareness.py"
FAKE_TOKEN = "fake-hook-grant-0123456789abcdef"
SID = "0b1c2d3e-0000-4000-8000-00000000abcd"
PEER_TARGET = f"/v1/peer-awareness?sid={SID}"
PACKET = "peer one is editing the fake doc right now"


def load_hook():
    spec = importlib.util.spec_from_file_location("cogos_session_awareness_under_test", HOOK)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class FakeKernel:
    """A loopback HTTP server that records requests. redirect_to, when set,
    answers the peer-awareness read with a 302 to that location."""

    def __init__(self):
        self.requests = []
        self.redirect_to = None
        kernel = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def _record(self):
                n = int(self.headers.get("Content-Length") or 0)
                body = self.rfile.read(n) if n else b""
                kernel.requests.append({
                    "method": self.command,
                    "target": self.path,
                    "headers": list(self.headers.items()),
                    "body": body,
                })

            def _reply(self, code, obj=None, location=None):
                data = json.dumps(obj or {}).encode()
                self.send_response(code)
                if location:
                    self.send_header("Location", location)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.send_header("Connection", "close")
                self.end_headers()
                self.wfile.write(data)

            def do_GET(self):
                self._record()
                if self.path.startswith("/v1/peer-awareness") and kernel.redirect_to:
                    self._reply(302, location=kernel.redirect_to)
                elif self.path.startswith("/v1/peer-awareness"):
                    self._reply(200, {"packet": PACKET, "token_count": 12})
                else:
                    self._reply(404)

            def do_POST(self):
                self._record()
                self._reply(200, {"ok": True})

            def log_message(self, *a):
                pass

        self.httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.port = self.httpd.server_address[1]
        self.url = f"http://127.0.0.1:{self.port}"
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)
        self.thread.start()

    def close(self):
        self.httpd.shutdown()
        self.httpd.server_close()

    def gets(self):
        return [r for r in self.requests if r["method"] == "GET"]


class HookGrantTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        root = Path(self.tmp.name)
        self.home = root / "home"
        self.vault = self.home / ".cog" / "vault"
        self.vault.mkdir(parents=True)
        self.workspace = root / "ws"
        (self.workspace / ".cog" / "config").mkdir(parents=True)
        self.kernel = FakeKernel()
        self.addCleanup(self.kernel.close)
        self.addCleanup(self.tmp.cleanup)
        env = {k: v for k, v in os.environ.items()
               if k.lower() not in ("http_proxy", "https_proxy", "all_proxy", "no_proxy")}
        env.pop("COGOS_WORKSPACE", None)
        env["HOME"] = str(self.home)
        patcher = mock.patch.dict(os.environ, env, clear=True)
        patcher.start()
        self.addCleanup(patcher.stop)
        self.hook = load_hook()
        self.hook.KERNEL_URL = self.kernel.url

    def write_grant(self, content=FAKE_TOKEN + "\n", mode=0o600, name="hook-grant"):
        p = self.vault / name
        p.write_text(content)
        os.chmod(p, mode)
        return p

    def prompt(self):
        return self.hook.handle_user_prompt_submit(
            {"hook_event_name": "UserPromptSubmit", "session_id": SID, "cwd": str(self.workspace)})

    def peer_read(self):
        gets = self.kernel.gets()
        self.assertEqual(len(gets), 1, gets)
        return gets[0]

    def grant_values(self, req):
        return [v for k, v in req["headers"] if k.lower() == "x-cogos-grant"]

    # --- the request the kernel's hookReadShape admits ---------------------

    def test_grant_sent_in_hook_read_shape(self):
        self.write_grant()
        out = self.prompt()
        req = self.peer_read()
        self.assertEqual(req["method"], "GET")
        self.assertEqual(req["target"], PEER_TARGET)
        self.assertEqual(req["body"], b"")
        names = sorted(k.lower() for k, _ in req["headers"])
        # Host is not a header to the Go gate (net/http moves it to r.Host);
        # every other name is one hookReadShape allows, each once.
        self.assertEqual(names, ["accept-encoding", "connection", "host", "user-agent", "x-cogos-grant"])
        h = {k.lower(): v for k, v in req["headers"]}
        self.assertEqual(h["accept-encoding"], "identity")
        self.assertEqual(h["connection"], "close")
        self.assertRegex(h["user-agent"], r"^Python-urllib/3\.[0-9]{1,3}$")
        self.assertEqual(h["x-cogos-grant"], FAKE_TOKEN)
        self.assertRegex(SID, r"^[a-z0-9][a-z0-9-]{0,126}[a-z0-9]$")
        ctx = out["hookSpecificOutput"]["additionalContext"]
        self.assertIn(PACKET, ctx)
        self.assertNotIn(FAKE_TOKEN, json.dumps(out))

    def test_only_the_peer_read_carries_the_grant(self):
        self.write_grant()
        self.prompt()
        posts = [r for r in self.kernel.requests if r["method"] == "POST"]
        self.assertEqual(len(posts), 1)  # the heartbeat, unchanged
        self.assertEqual(self.grant_values(posts[0]), [])

    def test_script_never_prints_token(self):
        self.write_grant()
        env = dict(os.environ, COGOS_KERNEL_URL=self.kernel.url)
        inp = json.dumps({"hook_event_name": "UserPromptSubmit", "session_id": SID,
                          "cwd": str(self.workspace)})
        p = subprocess.run([sys.executable, "-I", str(HOOK)], input=inp.encode(),
                           capture_output=True, env=env, timeout=30)
        self.assertEqual(p.returncode, 0)
        self.assertNotIn(FAKE_TOKEN.encode(), p.stdout + p.stderr)
        self.assertIn(PACKET, json.loads(p.stdout)["hookSpecificOutput"]["additionalContext"])
        self.assertEqual(self.grant_values(self.peer_read()), [FAKE_TOKEN])

    # --- vault file refusals: the read goes out with no grant --------------

    def assert_no_grant(self):
        out = self.prompt()
        self.assertEqual(self.grant_values(self.peer_read()), [])
        return out

    def test_no_vault_file(self):
        self.assert_no_grant()

    def test_group_or_other_bits(self):
        for mode in (0o640, 0o604, 0o660, 0o644):
            with self.subTest(mode=oct(mode)):
                self.kernel.requests.clear()
                self.write_grant(mode=mode)
                self.assert_no_grant()

    def test_symlink(self):
        target = self.home / "elsewhere"
        target.write_text(FAKE_TOKEN)
        os.chmod(target, 0o600)
        (self.vault / "hook-grant").symlink_to(target)
        self.assert_no_grant()

    def test_not_a_regular_file(self):
        (self.vault / "hook-grant").mkdir()
        self.assert_no_grant()

    def test_other_owner(self):
        self.write_grant()
        with mock.patch.object(self.hook.os, "getuid", return_value=os.getuid() + 1):
            self.assert_no_grant()

    def test_bad_tokens(self):
        for content in ("", "  \n", "two tokens", "tab\there", "bell\x07", "caf\u00e9",
                        "x" * 4097):
            with self.subTest(content=content[:16]):
                self.kernel.requests.clear()
                self.write_grant(content=content)
                self.assert_no_grant()

    def test_no_node_root_fallback(self):
        self.write_grant(name="node-root-grant")
        self.assert_no_grant()

    # --- kernel URL ---------------------------------------------------------

    def test_hostname_url_gets_no_grant(self):
        self.write_grant()
        self.hook.KERNEL_URL = f"http://localhost:{self.kernel.port}"
        self.assert_no_grant()

    def test_loopback_url_check(self):
        ok = ["http://127.0.0.1:6931", "http://127.0.0.2:1", "http://[::1]:6931", "http://127.0.0.1"]
        bad = ["https://127.0.0.1:6931", "http://localhost:6931", "http://10.0.0.1:6931",
               "http://user@127.0.0.1:6931", "http://127.0.0.1:6931/", "http://127.0.0.1:6931/x",
               "http://127.0.0.1:6931?q", "http://127.0.0.1:99999", "http://127.1:6931",
               "http://0.0.0.0:6931", "http://example.invalid:6931", ""]
        for u in ok:
            self.assertTrue(self.hook._is_loopback_kernel_url(u), u)
        for u in bad:
            self.assertFalse(self.hook._is_loopback_kernel_url(u), u)

    def test_redirect_not_followed(self):
        self.write_grant()
        self.kernel.redirect_to = self.kernel.url + "/elsewhere"
        out = self.prompt()
        self.assertEqual(out, {})
        self.assertEqual(len(self.kernel.gets()), 1)

    def test_proxy_env_ignored_when_grant_sent(self):
        self.write_grant()
        proxy = FakeKernel()
        self.addCleanup(proxy.close)
        with mock.patch.dict(os.environ, {"http_proxy": proxy.url, "HTTP_PROXY": proxy.url}):
            self.prompt()
        self.assertEqual([r for r in proxy.requests if r["method"] == "GET"], [])
        self.assertEqual(self.grant_values(self.peer_read()), [FAKE_TOKEN])

    def test_silent_when_kernel_down(self):
        self.write_grant()
        self.kernel.close()
        self.assertEqual(self.prompt(), {})


if __name__ == "__main__":
    unittest.main()
