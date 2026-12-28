# CI on the kernel (prototype)

Status: **prototype, shadow only.** Nothing here gates a merge or posts to GitHub yet.

Workflows are a kind of thing CogOS declares, not a GitHub Actions file. A workflow is declared once in `.cog/workflows/` and any runner that can run workflows may execute it. The kernel's own node is the first such runner; GitHub Actions is the second. This doc covers the first workflow moved this way: CI (`build`, `test`, `lint`, `e2e`), declared in `.cog/workflows/ci.hcl` and run by `cog-ci-shadow` (`internal/cishadow`).

## Phases

1. **Shadow, local only (this change).** The node runs the declared jobs on commits of `main` and writes one record per commit under `.cog/ci-shadow/<sha>.json`, with each job set beside the Actions check run of the same name on the same commit (`match`, `mismatch`, `actions-missing`, `shadow-no-result`). Actions stays the source of every required check.
2. **Shadow, posted.** The node posts its results to GitHub as commit statuses under names that cannot satisfy a required check: `kernel/build`, `kernel/test`, `kernel/lint`, `kernel/e2e`. Pull request heads are run too, which needs the isolation step below first.
3. **Graduation.** Once the shadow names match Actions on the same commits for long enough, the node posts the real names, the required checks are pinned to the posting account, and the Actions CI workflow is removed. The restart button's proof of review moves in the same step, since it reads a check that Actions posts today.

Phases 2 and 3 each need a decision from the repository owner before they start (see "What needs the owner").

## Which account posts results

Phase 1 posts nothing and reads GitHub without a token.

From phase 2 on, results are posted by **one dedicated GitHub App installed on the repository with a single permission: Commit statuses, read and write.** Not a person's token, not the Actions `GITHUB_TOKEN`, and not the review gate's token. Reasons:

- The required checks on `main` accept a status from any source today. Any account that can write statuses could post a passing `build`. Posting from a dedicated App lets graduation pin each required check to that App's id, so only the runner's own results count.
- An App's installation token is short-lived and scoped to the one repository and the one permission. If the node is compromised, the token can mark a commit's status and nothing else: no pushes, no merges, no settings, no secrets.
- The App's private key lives only on the node that runs CI, readable only by the runner's own account (not the kernel's).

The comparison in phase 1 already counts only Actions' own check runs (`app.slug = github-actions`), so a status posted by anyone else under the same name does not change the shadow's verdict.

## Isolation

What runs is whatever the commit under test contains, so the runner treats it as untrusted even on `main`.

- **The declaration comes from `main`'s tip, never from the commit under test.** A branch cannot rewrite its own checks.
- **Only commits on `main`.** Phase 1 refuses any commit that is not an ancestor of `main`'s tip, including one that was on `main` and was later rewritten away. Every such commit reached `main` through review.
- **Each job gets a fresh checkout** from a local mirror of `main` only (no other refs, no tags), its own throwaway `HOME` and XDG directories, the runner's temp directory as `TMPDIR` (shared, see below), and an environment built from nothing: no variable of the runner's is passed on. Go's build and module caches are shared between runs; `GOTOOLCHAIN=local`, so a commit cannot make the runner download a toolchain.
- **Every step runs in its own process group**, killed when the step ends, when the job's timeout passes, or when the run is cancelled.
- **The runner refuses to start if its own environment holds a credential-looking variable** (`*TOKEN*`, `*SECRET*`, `*API_KEY*`, `SSH_AUTH_SOCK` and similar), because a job runs as the same user and could read the runner's environment through `/proc`.
- **Every GitHub call is a GET** to the GitHub API over https, without a token, through a transport that refuses any other method, host or redirect.
- **Each step writes straight to its log file**, so a process a step leaves behind cannot keep the runner waiting. On Linux the runner adopts anything a step orphans, including a process that left its group with `setsid`, and kills it when the step ends.

Running as the same user is the gap phase 2 closes. Today a job can read anything the runner's account can: files on disk (including any credentials stored there), the environment of that account's other processes, and the shared git mirror and Go caches, which it could also tamper with for later runs. That is why phase 1 runs only commits that reached `main` through review, and why the runner should run under an account that holds no credentials. Before pull request heads run, jobs run as a dedicated unprivileged account that cannot read the kernel's state, keys or configuration, with caches of its own. Phase 1 records `isolation: "same-user, default-branch commits only"` in every record so the gap stays visible.

## What needs the owner

- Phase 2: the dedicated unprivileged account on the node, and the GitHub App (its creation, installation and key).
- Phase 3: pinning the required checks to the App, retiring the Actions CI workflow, and moving the restart button's proof.

## Running it

```sh
env -i PATH="$PATH" HOME="$HOME" XDG_RUNTIME_DIR="$XDG_RUNTIME_DIR" cog-ci-shadow run --root "$WORKSPACE"
```

Without `--sha` it tests `main`'s tip. `--jobs build,e2e` runs a subset, `--keep` keeps the checkouts and job logs, `--no-compare` skips reading GitHub, and `--dry-run` runs everything but writes no record. Exit status is 0 when every job passed, 3 when one did not, 1 when the run itself failed.

Jobs need these programs on `PATH`: `git`, `go`, `gcc`, `rg`, `jq`, `golangci-lint`, `python3` (with PyYAML), `shellcheck`, `make` and `curl`. A job whose program is missing is recorded as `unavailable`, never as a pass.

Run folders go under the user's runtime directory by default (`$XDG_RUNTIME_DIR/cog-ci-shadow`); with no runtime directory, `--work` is required. The runtime directory is a small memory-backed folder that is removed when the user's last session ends, unless lingering is on for that user; a run removes its own folder unless `--keep` is given. The folder has to sit outside the home, because some of the repository's tests refuse a temp folder inside the user's home, and outside the temp directory jobs get as `TMPDIR`, because each job's `HOME` is in its run folder and some tests refuse a temp folder that holds the user's home. The runner refuses a work folder (`--work`) that is a link, is owned by another user, is open to group or others, or lies inside that temp directory. The cache (`--cache`, default `~/.cache/cog-ci-shadow`) may stay in the home.

## Differences from Actions to keep in mind

- The declaration is read from `main`'s tip and applied to whatever commit is tested. Testing an older commit with a newer declaration can show a `mismatch` that is only the declaration's change; the record keeps the declaration's hash.
- Jobs get a throwaway `HOME`, but tests that look the user up in the user database still see the real home. Keep `--work` outside it.
- Runs use GitHub's runners' umask, 022, whatever the node's own is, so the checkout and the files jobs make are not group-writable; some tests refuse a group-writable parent folder.
- Keep agent CLIs off the `PATH` the runner is started with, which jobs get as theirs. Some tests start a coding-agent CLI when they find one on `PATH` and skip otherwise; GitHub's runners have none, so they skip there. On the node they would start it with the job's throwaway `HOME`, fail with no login, and turn `test` into a `mismatch`. A folder of symlinks to only the tools the jobs need (`go`, `golangci-lint`, `shellcheck`), ahead of the system directories, is enough.
- Jobs get the runner's own temp directory as `TMPDIR` (`$TMPDIR` if the runner has one, else `/tmp`), as on GitHub's runners, not a private folder of their own. Some tests accept the system temp directory as a sticky, world-writable parent of the folders they make and refuse any other, so a private `TMPDIR` made them fail; start the runner without a private `TMPDIR` of its own. The temp directory is shared, so a job's temp files are readable by other local users if the job makes them readable, a fixed temp name can collide with another process or a second runner, and files a job leaves there are not cleaned up and stay for later runs.
- Steps run with `bash -eo pipefail`, which is stricter than Actions' default `bash -e`.
- An Actions run that was cancelled, skipped or neutral is not a result; the job shows `actions-missing`.

- Actions installs Go 1.25's latest patch and golangci-lint v2.11 for each run; the node uses what it has installed. A version difference shows up as a `mismatch` and is fixed on the node.
- `windows-build`, `fixture-hygiene`, `changelog` and the advisory doctor job are not mirrored yet; none of them is a required check.
