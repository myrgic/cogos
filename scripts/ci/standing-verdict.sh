#!/usr/bin/env bash
# standing-verdict.sh — is the latest cog-review check on this head a REAL verdict?
#
# Ledger L24. `cog-review` is a required check, so any infra failure that
# publishes a blocking check-run can DEMOTE a verdict that already judged the
# same commit. On PR #605 the reviewer approved 022c4d9, a later run on the
# SAME SHA flaked three times, published verdict:error, and the failing
# check-run replaced the passing one — wedging a merge-ready PR on reviewer
# noise, and making a re-run strictly riskier than doing nothing.
#
# There is more than one infra exit (the reviewer's own `error` verdict, and
# the sandbox canary's fail-closed check). Guarding only one of them is the
# same class of bug, so the rule lives here and both callers use it.
#
# Prints a COUNT to stdout (0 or 1: only the latest run is read):
#   >0  the latest cog-review check on this head is a completed real verdict
#       (approve / request_changes / comment) — an INFRA failure must stand
#       down rather than demote it.
#    0  it is not (none, an error, or an in_progress check, such as the one
#       a non-push run posts before it reviews) — publish the blocking check
#       exactly as before.
#
# Fail-closed by construction: every failure mode below (API error, malformed
# JSON, missing output, in-progress run) yields 0, i.e. "publish and block".
# Only positive evidence of a completed non-error verdict suppresses.
#
# Deliberately NOT suppressed for real verdicts: approve / request_changes /
# comment are judgements about the code and must be able to supersede each
# other in either direction, including approve -> request_changes. Only
# verdicts that judged nothing defer.
#
# Usage: standing-verdict.sh <owner/repo> <head_sha>
#
# errexit is safe here despite every failure path needing to yield 0: the two
# commands that can fail (gh api, jq) are guarded by `|| RUNS=""` and
# `|| COUNT=0`, which suppress errexit for those pipelines, and the `case`
# below normalises anything non-numeric. Callers additionally wrap the
# invocation in `|| echo 0`.
set -euo pipefail

REPO_FULL="${1:?usage: standing-verdict.sh <owner/repo> <head_sha>}"
HEAD_SHA="${2:?usage: standing-verdict.sh <owner/repo> <head_sha>}"

# The verdict is read ONLY from the marker the gate itself writes: the last
# `<!-- cog-review:v1 {json} -->` in the check-run's output.summary, parsed as
# strict JSON, whose head_sha is this head and whose verdict is one of the
# three real ones. Not from any other text in the summary: the summary also
# carries the reviewer's own prose, and a `"verdict":"approve"` written there
# must not make an `error` check count as a standing verdict. The last
# marker is the gate's only because the publish step rewrites `<!--` and
# `-->` (to `&lt;!--` and `--&gt;`) in every string and every object key of
# the reviewer's output, AFTER normalising it: the normaliser turns a
# non-string note or finding into its JSON text, keys included. The model
# can emit both sequences; if one ever reached the summary raw, a forged
# marker after the gate's would be the one read here. The check-review-gate-
# trust.py behavior test `inject` posts such an output and runs this script
# on the result. output.text is never written by the gate and is not read.
#
# Only the LATEST cog-review check-run on this head: filter=latest, named
# explicitly though it is the API default, returns the most recently created
# run of that name (the one the required check is taken to read). An older
# verdict under a newer error or in_progress run does not stand: it no
# longer decides the check. Filtered by name, so it is never the first 30
# check-runs of every name; --paginate is kept as a guard.
RUNS=$(gh api "repos/$REPO_FULL/commits/$HEAD_SHA/check-runs?check_name=cog-review&filter=latest&per_page=100" \
  --paginate 2>/dev/null) || RUNS=""
COUNT=$(printf '%s' "$RUNS" | jq -s --arg sha "$HEAD_SHA" '
  [ .[] | (.check_runs // [])[]
    | select(.name == "cog-review" and .status == "completed")
    | (.output.summary // "")
    | split("<!-- cog-review:v1 ")
    | select(length > 1)
    | last
    | select(test("-->\\s*$"))
    | sub("\\s*-->\\s*$"; "")
    | (try fromjson catch null)
    | select(type == "object" and .head_sha == $sha)
    | .verdict
    | select(. == "approve" or . == "request_changes" or . == "comment") ]
  | length' 2>/dev/null) || COUNT=0

# Guard against a non-numeric result (empty output, jq error, API hiccup):
# anything that is not a plain integer means "no evidence", which is 0.
case "$COUNT" in
  ''|*[!0-9]*) COUNT=0 ;;
esac

printf '%s' "$COUNT"
