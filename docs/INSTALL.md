# Installing a pre-built kernel

To build from source instead, follow the [README](../README.md#quick-start).

## Claude Code

A node expects a `claude` binary on the kernel's PATH
(the claude-oauth provider reads its version; a stale or missing one makes Anthropic
refuse newer models). `scripts/setup.sh` and `scripts/setup-dev.sh` run an idempotent
"Ensuring Claude Code" step. It checks the release manifest's signature against Anthropic's
pinned key and the binary's SHA256 against that manifest, and installs nothing if either
fails. It needs `gpg`, except on macOS, where the binary's code signature is checked if
`gpg` is missing. To install by hand, or on Windows, see
[Claude Code setup](https://code.claude.com/docs/en/setup).

## Pre-built binaries

Each block below refuses to overwrite a
binary a running `cogos` daemon is executing, fetching the same shared
guard `make install` uses (`scripts/lib/refuse-if-running.sh` /
`scripts/lib/refuse-if-running.ps1`) rather than inlining its own copy, and
runs in a subshell/script block so a refusal exits only the install, not
your terminal:

```sh
# macOS Apple Silicon
(
  set -eu
  guard="$(mktemp)"; trap 'rm -f "$guard"' EXIT
  curl -fsSL https://raw.githubusercontent.com/myrgic/cogos/main/scripts/lib/refuse-if-running.sh -o "$guard"
  . "$guard"
  mkdir -p ~/.cog/bin
  refuse_if_running ~/.cog/bin/cogos || exit 1
  curl -L https://github.com/myrgic/cogos/releases/latest/download/cogos-darwin-arm64 -o cogos
  chmod +x cogos && mv cogos ~/.cog/bin/cogos
)
```

```sh
# Linux amd64
(
  set -eu
  guard="$(mktemp)"; trap 'rm -f "$guard"' EXIT
  curl -fsSL https://raw.githubusercontent.com/myrgic/cogos/main/scripts/lib/refuse-if-running.sh -o "$guard"
  . "$guard"
  mkdir -p ~/.cog/bin
  refuse_if_running ~/.cog/bin/cogos || exit 1
  curl -L https://github.com/myrgic/cogos/releases/latest/download/cogos-linux-amd64 -o cogos
  chmod +x cogos && mv cogos ~/.cog/bin/cogos
)
```

```powershell
# Windows amd64 (PowerShell)
$dest = "$HOME\.cog\bin"
New-Item -ItemType Directory -Force -Path $dest | Out-Null
Invoke-WebRequest -Uri https://raw.githubusercontent.com/myrgic/cogos/main/scripts/lib/refuse-if-running.ps1 -OutFile "$env:TEMP\refuse-if-running.ps1"
. "$env:TEMP\refuse-if-running.ps1"
Assert-CogosNotRunning -Target "$dest\cogos.exe"
Invoke-WebRequest -Uri https://github.com/myrgic/cogos/releases/latest/download/cogos-windows-amd64.exe `
    -OutFile "$dest\cogos.exe"
Unblock-File "$dest\cogos.exe"
# Add $dest to your PATH if it isn't already
```

Set `ALLOW_RUNNING_INSTALL=1` (bash) / `$env:ALLOW_RUNNING_INSTALL = '1'`
(PowerShell) to override, if you mean it. See
`scripts/lib/refuse-if-running.sh` for what the guard checks and why it
fails closed rather than assuming "not running" when it can't tell.

Other architectures (linux/arm64) are available on the [Releases page](https://github.com/myrgic/cogos/releases/latest). Intel Macs (darwin/amd64) are not published as a release asset; cross-compile locally with `make darwin-amd64`.

After installing, `cogos doctor` checks build tags, providers, endpoints and
credentials in one pass, and `cogos self-update` moves to the newest release.
