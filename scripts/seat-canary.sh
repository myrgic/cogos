#!/usr/bin/env bash
# seat-canary.sh — one real front-seat turn against a running kernel, for the
# deploy gate.
#
# /health can stay green while the kernel's own front seat (Hermes, on its
# inference-only grant) is refused every turn: that is what happened when the
# inference-only rule went live with seat_grant_ids empty. This script makes
# the same call the seat makes, POST /v1/chat/completions with the seat's
# grant as a Bearer token and the seat's model, and fails unless it answers
# 200 with a non-empty reply. A deploy should run it after the health check
# and report success only when it passes (and roll back when it fails).
#
# It prints the HTTP status, the error type when there is one, and the
# /health seat_grants counts. It never prints the token, the grant id or the
# reply text.
#
# The token is read from SEAT_TOKEN_FILE (a file holding only the token), or
# else from the environment variable named by SEAT_TOKEN_ENV (default
# COGOS_HERMES_GRANT). It is passed to curl in a header file, never on the
# command line.
#
# Usage:
#   SEAT_TOKEN_FILE=/path/to/token scripts/seat-canary.sh [kernel-url]
#   COGOS_HERMES_GRANT=... scripts/seat-canary.sh http://127.0.0.1:6932
#
# Env:
#   SEAT_MODEL       model the seat asks for (default: foreground)
#   SEAT_TIMEOUT     seconds to wait for the turn (default: 120)
#
# Exit: 0 the turn answered; 1 it did not; 2 bad usage or no token.
#
# One turn costs one short completion on whatever provider the seat's model
# resolves to.

set -euo pipefail

KERNEL_URL="${1:-http://127.0.0.1:6932}"
KERNEL_URL="${KERNEL_URL%/}"
SEAT_MODEL="${SEAT_MODEL:-foreground}"
SEAT_TIMEOUT="${SEAT_TIMEOUT:-120}"
SEAT_TOKEN_ENV="${SEAT_TOKEN_ENV:-COGOS_HERMES_GRANT}"

if [[ ! "$SEAT_TOKEN_ENV" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]]; then
	echo "seat-canary: SEAT_TOKEN_ENV is not a variable name" >&2
	exit 2
fi

token=""
if [[ -n "${SEAT_TOKEN_FILE:-}" ]]; then
	if [[ ! -r "$SEAT_TOKEN_FILE" ]]; then
		echo "seat-canary: SEAT_TOKEN_FILE is not readable" >&2
		exit 2
	fi
	token="$(tr -d '\r\n' <"$SEAT_TOKEN_FILE")"
else
	token="${!SEAT_TOKEN_ENV:-}"
fi
if [[ -z "$token" ]]; then
	echo "seat-canary: no seat token (set SEAT_TOKEN_FILE or $SEAT_TOKEN_ENV)" >&2
	exit 2
fi

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT
umask 077
printf 'Authorization: Bearer %s\n' "$token" >"$workdir/headers"
unset token

body="$(python3 -c 'import json,sys
print(json.dumps({"model": sys.argv[1], "max_tokens": 16, "stream": False,
    "messages": [{"role": "user", "content": "Reply with the single word OK."}]}))' "$SEAT_MODEL")"

status="$(curl -sS -o "$workdir/resp" -w '%{http_code}' \
	--max-time "$SEAT_TIMEOUT" \
	-H @"$workdir/headers" \
	-H 'Content-Type: application/json' \
	--data-binary "$body" \
	"$KERNEL_URL/v1/chat/completions")" || true
[[ "$status" =~ ^[0-9]{3}$ ]] || status=000

seat_counts=unreadable
if curl -sS --max-time 10 -o "$workdir/health" "$KERNEL_URL/health" 2>/dev/null; then
	seat_counts="$(python3 -c 'import json,sys
try:
    print(json.dumps(json.load(open(sys.argv[1])).get("seat_grants")))
except Exception:
    print("unreadable")' "$workdir/health" 2>/dev/null)" || seat_counts=unreadable
fi

if [[ "$status" != "200" ]]; then
	errtype="$(python3 -c 'import json,sys
try:
    d=json.load(open(sys.argv[1]))
    e=d.get("error")
    print(e.get("type") or e.get("code") if isinstance(e,dict) else (d.get("code") or e or "unknown"))
except Exception:
    print("unreadable")' "$workdir/resp" 2>/dev/null || echo unreadable)"
	echo "seat-canary: FAIL status=$status error=$errtype seat_grants=$seat_counts"
	exit 1
fi

if ! python3 -c 'import json,sys
d=json.load(open(sys.argv[1]))
c=d["choices"][0]["message"].get("content") or ""
sys.exit(0 if str(c).strip() else 1)' "$workdir/resp" 2>/dev/null; then
	echo "seat-canary: FAIL status=200 empty-or-unreadable reply seat_grants=$seat_counts"
	exit 1
fi

echo "seat-canary: OK status=200 model=$SEAT_MODEL seat_grants=$seat_counts"
