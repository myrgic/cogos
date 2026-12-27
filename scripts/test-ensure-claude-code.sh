#!/usr/bin/env bash
# test-ensure-claude-code.sh — functional tests for the verified download in
# scripts/lib/ensure-claude-code.sh. No network: a stub `curl` serves a fake
# release signed by a throwaway key, and the lib's pinned fingerprint is
# swapped for that key's after sourcing.
#
# The property under test: a download that fails any check is never executed.
# The fake `claude` writes a marker file when it runs, so each refusal asserts
# that the marker is absent as well as that the right warning was printed.
#
# Usage: ./scripts/test-ensure-claude-code.sh
# Exit 0 if every case passes, 1 otherwise. Skips when gpg is unavailable.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if ! command -v gpg >/dev/null 2>&1; then
    echo "SKIP: gpg not installed"
    exit 0
fi

WORK="$(mktemp -d /tmp/cctest.XXXXXX)" # short: gpg-agent socket paths are length-limited
cleanup() {
    for h in "$WORK/good" "$WORK/evil"; do
        gpgconf --homedir "$h" --kill gpg-agent >/dev/null 2>&1 || true
    done
    rm -rf "$WORK"
}
trap cleanup EXIT

VERSION=9.8.7
pass=0
fail=0

make_key() { # HOME NAME
    mkdir -m 700 "$1"
    gpg --homedir "$1" --batch --quiet --pinentry-mode loopback --passphrase '' \
        --quick-gen-key "$2" ed25519 sign never >/dev/null 2>&1
    gpg --homedir "$1" --armor --export >"$1/pub.asc" 2>/dev/null
}
fingerprint() { gpg --homedir "$1" --with-colons --list-keys 2>/dev/null | awk -F: '/^fpr/ && !n++ {print $10}'; }
sign() { # KEYHOME MANIFEST
    gpg --homedir "$1" --batch --yes --quiet --pinentry-mode loopback --passphrase '' \
        --output "$2.sig" --detach-sign "$2" 2>/dev/null
}
sha() { if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1; }

make_key "$WORK/good" "Test Release <good@example.com>"
make_key "$WORK/evil" "Test Release <evil@example.com>"
GOOD_FPR="$(fingerprint "$WORK/good")"

# shellcheck source=lib/ensure-claude-code.sh
. "$REPO_ROOT/scripts/lib/ensure-claude-code.sh"
PLATFORM="$(_cc_platform)"

mkdir "$WORK/bin"
cat >"$WORK/bin/curl" <<'STUB'
#!/usr/bin/env bash
# Serves $SITE: the URL's last parts name the file; missing file = HTTP error.
out=""
while [ $# -gt 1 ]; do
    [ "$1" = -o ] && { out="$2"; shift; }
    shift
done
case "$1" in
    */keys/*) f="$SITE/key.asc" ;;
    */latest) f="$SITE/latest" ;;
    */claude) f="$SITE/claude" ;;
    *) f="$SITE/${1##*/}" ;;
esac
[ -f "$f" ] || exit 22
if [ -n "$out" ]; then cp "$f" "$out"; else cat "$f"; fi
STUB
chmod +x "$WORK/bin/curl"

# A clean, correctly signed release. Each case then breaks one thing.
new_site() {
    export SITE="$WORK/site" FAKE_HOME="$WORK/home" MARKER="$WORK/ran"
    rm -rf "$SITE" "$FAKE_HOME" "$MARKER"
    mkdir "$SITE" "$FAKE_HOME"
    printf '%s' "$VERSION" >"$SITE/latest"
    cat >"$SITE/claude" <<BIN
#!/bin/sh
echo "\$*" >>"$MARKER"
[ "\$1" = install ] && mkdir -p "\$HOME/.local/bin" && cp "\$0" "\$HOME/.local/bin/claude"
echo "$VERSION (Claude Code)"
BIN
    write_manifest "$VERSION" "$PLATFORM" "$(sha "$SITE/claude")"
    sign "$WORK/good" "$SITE/manifest.json"
    cp "$WORK/good/pub.asc" "$SITE/key.asc"
}
# The decoy platforms carry a wrong checksum, so matching the wrong one fails.
write_manifest() { # VERSION PLATFORM CHECKSUM
    local decoy
    decoy="$(printf 'a%.0s' $(seq 64))"
    cat >"$SITE/manifest.json" <<JSON
{
  "version": "$1",
  "platforms": {
    "aaa-x64": { "binary": "claude", "checksum": "$decoy", "size": 1 },
    "$2": { "binary": "claude", "checksum": "$3", "size": 2,
            "zst": { "binary": "claude.zst", "checksum": "$decoy" } },
    "$2-other": { "binary": "claude", "checksum": "$decoy", "size": 3 }
  }
}
JSON
}

# PATH without any real claude; $1 (optional) is a tool to hide.
run() {
    local path="$WORK/tools" tool src
    rm -rf "$path"
    mkdir "$path"
    for tool in bash sh gpg gpg-agent uname sysctl ldd grep sed tr cut sha256sum shasum perl mktemp mkdir chmod cp cat; do
        [ "$tool" = "${1:-}" ] && continue
        src="$(command -v "$tool" 2>/dev/null)" && ln -s "$src" "$path/$tool"
    done
    # rm through the caller's own PATH: some sandboxes wrap it, and the wrapper
    # looks for the real one further along.
    printf '#!/bin/sh\nPATH="%s" exec rm "$@"\n' "$PATH" >"$path/rm"
    chmod +x "$path/rm"
    OUT="$(
        HOME="$FAKE_HOME" PATH="$WORK/bin:$path" LIB="$REPO_ROOT/scripts/lib/ensure-claude-code.sh" FPR="$GOOD_FPR" \
            bash -euo pipefail -c '
                info() { echo "info: $*"; }; ok() { echo "ok: $*"; }; warn() { echo "warn: $*"; }
                . "$LIB"
                CLAUDE_CODE_KEY_FPR="$FPR"
                ensure_claude_code' 2>&1
    )" || OUT="$OUT
EXITED NONZERO"
}

check() { # NAME installed|refused EXPECTED-TEXT
    local ran=refused problem=""
    [ -e "$MARKER" ] && ran=installed
    [ "$ran" = "$2" ] || problem="expected $2, got $ran"
    [[ "$OUT" == *"$3"* ]] || problem="$problem; missing text: $3"
    [[ "$OUT" != *"EXITED NONZERO"* ]] || problem="$problem; aborted the caller"
    [ -z "$(ls -A "$FAKE_HOME/.claude/downloads" 2>/dev/null)" ] || problem="$problem; left files behind"
    if [ -z "$problem" ]; then
        echo "PASS: $1"
        pass=$((pass + 1))
    else
        echo "FAIL: $1 ($problem)"
        printf '%s\n' "$OUT" | sed 's/^/    /'
        fail=$((fail + 1))
    fi
}

new_site; run
check "good release installs" installed "Verified Claude Code $VERSION ($PLATFORM)"

new_site; echo "# changed in transit" >>"$SITE/claude"; run
check "changed binary is refused" refused "checksum does NOT match"

new_site; echo "# evil" >>"$SITE/claude"
write_manifest "$VERSION" "$PLATFORM" "$(sha "$SITE/claude")"; run
check "changed binary with a matching but unsigned manifest is refused" refused "NOT signed by Anthropic"

new_site; echo "# evil" >>"$SITE/claude"
write_manifest "$VERSION" "$PLATFORM" "$(sha "$SITE/claude")"
sign "$WORK/evil" "$SITE/manifest.json"; cp "$WORK/evil/pub.asc" "$SITE/key.asc"; run
check "host serving its own key, manifest and binary is refused" refused "NOT signed by Anthropic"

new_site; sign "$WORK/evil" "$SITE/manifest.json"
cat "$WORK/evil/pub.asc" >>"$SITE/key.asc"; run
check "extra key slipped in beside the real one is refused" refused "NOT signed by Anthropic"

new_site; rm "$SITE/manifest.json.sig"; run
check "missing signature is refused" refused "Could not download the Claude Code signature"

new_site; write_manifest 1.0.0 "$PLATFORM" "$(sha "$SITE/claude")"; sign "$WORK/good" "$SITE/manifest.json"; run
check "signed manifest of another version is refused" refused "is not for version $VERSION"

new_site; write_manifest "$VERSION" some-other "$(sha "$SITE/claude")"; sign "$WORK/good" "$SITE/manifest.json"; run
check "platform missing from the manifest is refused" refused "has no checksum for $PLATFORM"

new_site; printf '<html>blocked</html>' >"$SITE/latest"; run
check "non-version answer is refused" refused "Unexpected answer"

new_site; rm "$SITE/claude"; run
check "failed binary download is refused" refused "Could not download Claude Code"

if [ "$(uname -s)" = Linux ]; then
    new_site; run gpg
    check "no gpg on Linux is refused" refused "gpg not found"
fi

echo "$pass passed, $fail failed"
[ "$fail" = 0 ]
