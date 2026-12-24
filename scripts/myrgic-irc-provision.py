#!/usr/bin/env python3
"""Provision the private Myrgic IRC (Ergo) for the cogos kernel relay.

Idempotent. Run on the node that hosts Ergo, as the user that owns it. It never
prints a secret. Steps:
  accounts  over the current plaintext loopback listener: create the accounts,
            register #myrgic and restrict it to them
  config    back up and edit ircd.yaml: loopback TLS listener material, SASL
            required, durable history; the caller then restarts the service
  relay     write the kernel's COG_STAGE_IRC_CONFIG file
  check     over TLS: every account joins and reads; an outsider cannot join
"""
import argparse, base64, json, os, secrets, shutil, socket, ssl, subprocess, sys, time

CHAN = "#myrgic"
p = argparse.ArgumentParser()
p.add_argument("step", choices=["accounts", "config", "relay", "check"])
p.add_argument("--ircd-dir", default=os.path.expanduser("~/.local/share/myrgic-irc/ircd"))
p.add_argument("--conf-dir", default=os.path.expanduser("~/.config/myrgic-irc"))
p.add_argument("--in-container-dir", default="/ircd")
p.add_argument("--plain", default="127.0.0.1:16667")
p.add_argument("--tls", default="127.0.0.1:16697")
p.add_argument("--tls-listen", default=":6697")
p.add_argument("--accounts", default="Chaz,Vroku,Rook,Cog")
p.add_argument("--grant-id-file", help="relay step: 0600 file holding the Stage Web grant id for Chaz")
p.add_argument("--journal-dir", default=os.path.expanduser("~/.local/share/myrgic-irc/relay-journal"))
a = p.parse_args()
names = a.accounts.split(",")
acc_file = os.path.join(a.conf_dir, "accounts.json")
tls_dir = os.path.join(a.ircd_dir, "tls")
SERVER_NAME = "irc.myrgic.internal"


def private(path, text):
    fd = os.open(path + ".new", os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as f:
        f.write(text)
    os.chmod(path + ".new", 0o600)
    os.replace(path + ".new", path)


class IRC:
    def __init__(self, addr, nick, sasl=None, tls=False):
        h, port = addr.rsplit(":", 1)
        s = socket.create_connection((h, int(port)), 10)
        if tls:
            ctx = ssl.create_default_context(cafile=os.path.join(tls_dir, "ca.pem"))
            s = ctx.wrap_socket(s, server_hostname=SERVER_NAME)
        s.settimeout(10)
        self.f, self.s = s.makefile("r", encoding="utf-8", errors="replace"), s
        self.send("CAP LS 302", f"NICK {nick}", "USER p 0 * :provision")
        if sasl:
            self.send("CAP REQ :sasl")
            self.wait("ACK")
            self.send("AUTHENTICATE PLAIN")
            self.wait("AUTHENTICATE +")
            self.send("AUTHENTICATE " + base64.b64encode(f"\0{sasl[0]}\0{sasl[1]}".encode()).decode())
            self.wait(" 903 ")
        self.send("CAP END")
        self.wait(" 001 ")

    def send(self, *lines):
        for l in lines:
            self.s.sendall((l + "\r\n").encode())

    def lines(self, secs=10):
        self.s.settimeout(secs)
        while True:
            l = self.f.readline()
            if not l:
                raise SystemExit("IRC connection closed")
            l = l.rstrip()
            if l.startswith("PING"):
                self.send("PONG" + l[4:])
                continue
            yield l

    def wait(self, *want):
        for l in self.lines():
            if any(w in l for w in want):
                return l
            w = l.split(" ")
            if len(w) > 1 and (w[1] in ("904", "433", "464") or w[0] == "ERROR"):
                raise SystemExit("refused by the IRC server: numeric " + w[1])

    def ask(self, cmd):
        """Everything the server says in reply to cmd, up to a PONG marker."""
        mark = secrets.token_hex(6)
        self.send(cmd, "PING " + mark)
        out = []
        for l in self.lines():
            if " PONG " in l and mark in l:
                return out
            out.append(l)


def step_accounts():
    accounts = json.load(open(acc_file)) if os.path.exists(acc_file) else {}
    oper = open(os.path.join(a.conf_dir, "oper.pass")).read().strip()
    first = next((n for n in names if n in accounts), None)
    c = IRC(a.plain, first or "provision-" + secrets.token_hex(3), (first, accounts[first]) if first else None)
    c.send("OPER admin " + oper)
    c.wait(" 381 ")
    for n in names:
        if n not in accounts:
            pw = secrets.token_urlsafe(32)
            reply = " ".join(c.ask(f"NS SAREGISTER {n} {pw}"))
            if "uccess" not in reply:
                raise SystemExit(f"could not create {n}: {reply[-200:].replace(pw, '***')}")
            accounts[n] = pw
            private(acc_file, json.dumps(accounts))
        print("account", n, "ready")
    owner = IRC(a.plain, names[0], (names[0], accounts[names[0]]))
    owner.ask("JOIN " + CHAN)
    print("register:", owner.ask(f"CS REGISTER {CHAN}")[-1].split(" :", 1)[-1])
    owner.ask(f"MODE {CHAN} +ins-t")
    for n in names[1:]:
        owner.ask(f"CS AMODE {CHAN} +v {n}")
    print("access:", " | ".join(l.split(" :", 1)[-1] for l in owner.ask(f"CS AMODE {CHAN}")))
    print("modes:", " ".join(owner.ask(f"MODE {CHAN}")[0].split(" ")[3:]))


def step_config():
    import yaml
    os.makedirs(tls_dir, 0o700, exist_ok=True)
    f = lambda n: os.path.join(tls_dir, n)
    if not os.path.exists(f("cert.pem")):
        run = lambda *c, **k: subprocess.run(c, check=True, capture_output=True, **k)
        ec = ["-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes"]
        run("openssl", "req", "-x509", *ec, "-days", "3650", "-subj", "/CN=Myrgic IRC private CA",
            "-addext", "keyUsage=critical,keyCertSign,cRLSign",
            "-keyout", f("ca.key"), "-out", f("ca.pem"))
        run("openssl", "req", *ec, "-subj", "/CN=" + SERVER_NAME, "-keyout", f("key.pem"), "-out", f("csr.pem"))
        run("openssl", "x509", "-req", "-in", f("csr.pem"), "-CA", f("ca.pem"), "-CAkey", f("ca.key"),
            "-CAcreateserial", "-days", "3650", "-out", f("cert.pem"), "-extfile", "/dev/stdin",
            input=f"subjectAltName=DNS:{SERVER_NAME}\n".encode())
        for n in os.listdir(tls_dir):
            os.chmod(f(n), 0o600)
        shutil.move(f("ca.key"), os.path.join(a.conf_dir, "ca.key"))
    path = os.path.join(a.ircd_dir, "ircd.yaml")
    y = yaml.safe_load(open(path))
    backup = path + ".bak-" + time.strftime("%Y%m%d%H%M%S")
    shutil.copy2(path, backup)
    inside = a.in_container_dir.rstrip("/")
    s = y["server"]
    s["listeners"] = {a.tls_listen: {"tls": {"cert": inside + "/tls/cert.pem", "key": inside + "/tls/key.pem"}, "min-tls-version": 1.2}}
    # Every relay call is a new connection from one loopback address.
    s["ip-limits"] = {**s.get("ip-limits", {}), "count": False, "throttle": False}
    s["relaymsg"] = {**s.get("relaymsg", {}), "enabled": False}
    acc = y["accounts"]
    acc["registration"]["enabled"] = False
    acc["require-sasl"] = {"enabled": True, "exempted": []}
    acc["nick-reservation"].update({"enabled": True, "method": "strict", "force-nick-equals-account": True})
    # Stage calls connect, act and leave. Always-on keeps each account in the
    # channel, so those visits do not fill the history with joins and quits.
    acc["multiclient"].update({"enabled": True, "allowed-by-default": True, "always-on": "mandatory", "auto-away": "opt-in"})
    y["channels"]["registration"].update({"enabled": True, "operator-only": True})
    h = y["history"]
    h["enabled"] = True
    h["restrictions"].update({"expire-time": "90d", "query-cutoff": "none"})
    h["persistent"] = {**h.get("persistent", {}), "enabled": True, "registered-channels": "mandatory",
                       "unregistered-channels": False, "direct-messages": "mandatory"}
    y["datastore"]["sqlite"] = {**(y["datastore"].get("sqlite") or {}), "enabled": True,
                                "database-path": os.path.join(os.path.dirname(y["datastore"]["path"]), "ergo_history.db"),
                                "busy-timeout": "5s", "max-conns": 1}
    private(path, yaml.safe_dump(y, sort_keys=False, allow_unicode=True))
    print("ircd.yaml written; backup", backup)


def step_relay():
    accounts = json.load(open(acc_file))
    grant = open(a.grant_id_file).read().strip()
    os.makedirs(a.journal_dir, 0o700, exist_ok=True)
    os.chmod(a.journal_dir, 0o700)
    out = os.path.join(a.conf_dir, "stage-irc.json")
    private(out, json.dumps({
        "address": a.tls, "server_name": SERVER_NAME, "ca_cert_pem": open(os.path.join(tls_dir, "ca.pem")).read(),
        "journal_dir": a.journal_dir, "owner_only": True,
        "chaz": {"grant_id": grant, "password": accounts[names[0]]},
        "link_seats": [{"account": n, "password": accounts[n]} for n in names[1:]],
    }))
    print("relay config", out, "seats", names)


def step_check():
    accounts = json.load(open(acc_file))
    for n in names:
        c = IRC(a.tls, n, (n, accounts[n]), tls=True)
        ok = any(" JOIN " in l for l in c.ask("JOIN " + CHAN))
        print(n, "joined" if ok else "COULD NOT JOIN")
        if not ok:
            sys.exit(1)
    try:
        IRC(a.tls, "outsider", tls=True)
    except SystemExit:
        print("anonymous connection refused")
    else:
        sys.exit("an anonymous connection was accepted")


{"accounts": step_accounts, "config": step_config, "relay": step_relay, "check": step_check}[a.step]()
