#!/usr/bin/env bash
# ensure-claude-code.sh — shared installer step: Claude Code is a declared
# prerequisite of a CogOS node.
#
# Why: the kernel's claude-oauth provider reads the installed Claude Code
# version (internal/engine/provider_claudeoauth.go, detectClaudeCodeVersion)
# and falls back to a pinned constant when no `claude` binary is on PATH.
# Anthropic refuses newer models to stale client versions ("Claude Code X does
# not support this model; version Y or newer is required"), so a node without
# `claude` silently loses those models. `cog doctor` reports the same gap.
#
# Sourced (not executed) by scripts/setup.sh and scripts/setup-dev.sh. The
# caller supplies info/ok/warn helpers. Idempotent: skips when a working
# `claude` already exists. Windows: see
# https://code.claude.com/docs/en/setup#install-claude-code.
#
# Verified before run: nothing downloaded here is executed until it has been
# checked. We do not pipe https://claude.ai/install.sh into a shell. We take the
# same steps it does, with a signature check it does not make:
#   1. Fetch the release's manifest.json and its detached signature.
#   2. Check the signature against Anthropic's release key. The key's
#      fingerprint is pinned below, copied from the docs site and not from the
#      download host, so a compromised download host cannot vouch for itself.
#   3. Check that the manifest is for the version we asked for, and that the
#      binary's SHA256 equals the manifest's.
#   4. Only then run the binary's own `install` subcommand.
# Without gpg: on macOS the binary's Apple code signature (Anthropic's Team ID)
# stands in for step 2; elsewhere we refuse, because a checksum served by the
# same host as the binary only catches corruption.
# Reference: https://code.claude.com/docs/en/setup#binary-integrity-and-code-signing
#
# Failure is a warning, not an abort: a node can run without Claude Code, it
# just cannot use the claude-oauth provider's newer models.
#
# no-pipefail: sourced library — 'set -e'/'pipefail' here would mutate the
# calling shell's option state; the callers already set their own.

CLAUDE_CODE_RELEASES="https://downloads.claude.ai/claude-code-releases"
CLAUDE_CODE_KEY_URL="https://downloads.claude.ai/keys/claude-code.asc"
CLAUDE_CODE_KEY_FPR="31DDDE24DDFAB679F42D7BD2BAA929FF1A7ECACE"
CLAUDE_CODE_DOCS="https://code.claude.com/docs/en/setup"

# _cc_platform — print the manifest's platform name, e.g. linux-x64-musl.
_cc_platform() {
    local os arch
    case "$(uname -s)" in
        Darwin) os="darwin" ;;
        Linux) os="linux" ;;
        *) return 1 ;;
    esac
    case "$(uname -m)" in
        x86_64 | amd64) arch="x64" ;;
        arm64 | aarch64) arch="arm64" ;;
        *) return 1 ;;
    esac
    # A shell under Rosetta reports x86_64 on Apple silicon.
    if [ "$os" = darwin ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null)" = 1 ]; then
        arch="arm64"
    fi
    if [ "$os" = linux ] && ldd /bin/ls 2>&1 | grep -q musl; then
        arch="$arch-musl"
    fi
    echo "$os-$arch"
}

_cc_sha256() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | cut -d' ' -f1
    else
        shasum -a 256 "$1" | cut -d' ' -f1
    fi
}

# _cc_manifest_checksum MANIFEST PLATFORM — print the platform's SHA256, or
# nothing. [^{}]* keeps the match inside that one platform's own object.
_cc_manifest_checksum() {
    tr -d ' \t\r\n' <"$1" |
        sed -n 's/.*"'"$2"'":{[^{}]*"checksum":"\([0-9a-f]\{64\}\)".*/\1/p'
}

# _cc_signed_by_anthropic DIR — true when DIR/manifest.json.sig is a good
# signature over DIR/manifest.json by the pinned key. Uses a throwaway keyring,
# so the user's own keys and trust settings neither help nor change.
_cc_signed_by_anthropic() {
    local status
    mkdir -m 700 "$1/gpg" || return 1
    gpg --homedir "$1/gpg" --batch --quiet --import "$1/key.asc" >/dev/null 2>&1 || return 1
    status="$(gpg --homedir "$1/gpg" --batch --status-fd 1 \
        --verify "$1/manifest.json.sig" "$1/manifest.json" 2>/dev/null)" || return 1
    # GOODSIG excludes expired and revoked keys; the last VALIDSIG field is the
    # primary key's fingerprint.
    printf '%s\n' "$status" | grep -q '^\[GNUPG:\] GOODSIG ' || return 1
    printf '%s\n' "$status" | grep -q "^\[GNUPG:\] VALIDSIG .* $CLAUDE_CODE_KEY_FPR\$"
}

# _cc_codesigned_by_anthropic FILE — macOS: Apple-anchored signature, Claude
# Code's identifier, Anthropic's Team ID.
_cc_codesigned_by_anthropic() {
    codesign --verify --strict \
        -R='anchor apple generic and identifier "com.anthropic.claude-code" and certificate leaf[subject.OU] = "Q6L2SF6YDW"' \
        "$1" >/dev/null 2>&1
}

# _cc_install_verified DIR — download into DIR, verify, then install. Every
# failure returns 1 before anything downloaded has run.
_cc_install_verified() {
    local dir="$1" platform version base want got use_gpg=1
    if ! command -v gpg >/dev/null 2>&1; then
        if [ "$(uname -s)" = Darwin ] && command -v codesign >/dev/null 2>&1; then
            use_gpg=0
        else
            warn "gpg not found, so the Claude Code download cannot be verified; install gnupg and re-run"
            return 1
        fi
    fi
    platform="$(_cc_platform)" || { warn "No Claude Code build for this platform"; return 1; }

    version="$(curl -fsSL "$CLAUDE_CODE_RELEASES/latest")" || { warn "Could not read the latest Claude Code version"; return 1; }
    if ! printf '%s' "$version" | tr '\n' ' ' | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+ ?$'; then
        warn "Unexpected answer for the latest Claude Code version"
        return 1
    fi
    base="$CLAUDE_CODE_RELEASES/$version"
    curl -fsSL -o "$dir/manifest.json" "$base/manifest.json" || { warn "Could not download the Claude Code manifest"; return 1; }

    if [ "$use_gpg" = 1 ]; then
        if ! curl -fsSL -o "$dir/manifest.json.sig" "$base/manifest.json.sig" ||
            ! curl -fsSL -o "$dir/key.asc" "$CLAUDE_CODE_KEY_URL"; then
            warn "Could not download the Claude Code signature or signing key"
            return 1
        fi
        if ! _cc_signed_by_anthropic "$dir"; then
            warn "Claude Code manifest is NOT signed by Anthropic's release key; refusing to install"
            return 1
        fi
    fi
    # An old, genuinely signed manifest must not pass for the version we asked for.
    if ! tr -d ' \t\r\n' <"$dir/manifest.json" | grep -qF "\"version\":\"$version\""; then
        warn "Claude Code manifest is not for version $version; refusing to install"
        return 1
    fi
    want="$(_cc_manifest_checksum "$dir/manifest.json" "$platform")"
    if [ -z "$want" ]; then
        warn "Claude Code manifest has no checksum for $platform; refusing to install"
        return 1
    fi

    curl -fsSL -o "$dir/claude" "$base/$platform/claude" || { warn "Could not download Claude Code"; return 1; }
    got="$(_cc_sha256 "$dir/claude")"
    if [ "$got" != "$want" ]; then
        warn "Claude Code checksum does NOT match the published one; refusing to install"
        warn "  published $want"
        warn "  download  $got"
        return 1
    fi
    if [ "$use_gpg" = 0 ] && ! _cc_codesigned_by_anthropic "$dir/claude"; then
        warn "Claude Code binary is NOT code-signed by Anthropic; refusing to install"
        return 1
    fi
    ok "Verified Claude Code $version ($platform)"

    chmod 700 "$dir/claude" && "$dir/claude" install </dev/null
}

ensure_claude_code() {
    local v dir rc
    if command -v claude >/dev/null 2>&1 && v="$(claude --version 2>/dev/null)" && [ -n "$v" ]; then
        ok "Claude Code already installed ($v) -- skipping"
        return 0
    fi
    if ! command -v curl >/dev/null 2>&1; then
        warn "curl not found; install Claude Code manually: $CLAUDE_CODE_DOCS"
        return 0
    fi
    info "Installing Claude Code (verified against Anthropic's release signature)..."
    # Under $HOME, not /tmp: /tmp can be mounted noexec.
    if ! mkdir -p "$HOME/.claude/downloads" || ! dir="$(mktemp -d "$HOME/.claude/downloads/cogos.XXXXXX")"; then
        warn "Could not create a download directory under \$HOME/.claude"
        return 0
    fi
    rc=0
    _cc_install_verified "$dir" || rc=1
    rm -rf "$dir" || true
    if [ "$rc" = 0 ]; then
        # Native installer places the binary in ~/.local/bin.
        if ! command -v claude >/dev/null 2>&1 && [ -x "$HOME/.local/bin/claude" ]; then
            export PATH="$HOME/.local/bin:$PATH"
            warn "Add \$HOME/.local/bin to the PATH of the shell/service that runs cogos"
        fi
        if command -v claude >/dev/null 2>&1; then
            ok "Claude Code installed ($(claude --version 2>/dev/null || echo unknown))"
        else
            warn "Installer ran but 'claude' is not on PATH; see 'cog doctor'"
        fi
    else
        warn "Claude Code was not installed; see $CLAUDE_CODE_DOCS"
        warn "Without it the claude-oauth provider cannot use newer models ('cog doctor' will flag this)"
    fi
    return 0
}
