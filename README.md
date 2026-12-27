# CogOS

**One small program that runs on your computer and looks after everything around your AI tools.**

Claude Code, Codex, Cursor and your own agents each keep their own memory and
their own idea of the machine they run on. CogOS gives them one shared workspace
that outlives any session or model, and it keeps the machinery around them, such
as loaded models, agent worktrees and deployed sites, in the state you wrote down.

It is a single Go binary, a daemon that listens on `127.0.0.1:6931`. There is no
cluster, no VM and no database server. Its state lives in a `.cog/` folder inside
a directory you choose.

```
 Claude Code · Codex · Cursor · your agents
                │  hooks, MCP, HTTP
                ▼
          CogOS kernel              one local daemon
                │  reads and writes
                ▼
 your-project/
 ├─ src/ docs/ .git/                yours, left alone
 └─ .cog/
    ├─ config/                      the state you declare
    ├─ mem/                         memory, as Markdown files
    ├─ run/                         events, traces, logs
    └─ ledger/                      hash-chained record of what happened
```

## Quick start

You need macOS or Linux, `make`, and Go 1.25 or 1.26. (Go 1.27 does not build it
yet: a gRPC dependency fails to compile.)

```sh
git clone https://github.com/myrgic/cogos.git
cd cogos
make build                               # builds ./cog

./cog init --workspace ~/my-project      # adds the .cog/ folder
./cog serve --workspace ~/my-project     # runs in the foreground
```

In another terminal:

```sh
curl -s http://localhost:6931/health
```

`make install` puts the same binary at `~/.cog/bin/cogos`, which is the name the
rest of the documentation uses. To skip building, see
[pre-built binaries](docs/INSTALL.md) for macOS on Apple Silicon, Linux and Windows.
Windows runs, but isn't supported as a daemon.

### Connect Claude Code

The kernel mints a key at first start and keeps it in `~/.cog/vault/node-root-grant`.
With the kernel running, add its MCP server:

```sh
claude mcp add --transport http --scope user \
  cogos http://127.0.0.1:6931/mcp \
  --header "X-Cogos-Grant: $(cat ~/.cog/vault/node-root-grant)"
```

Any other MCP client works the same way, with the same address and header. Once you
have configured a provider, Claude Code's model traffic can go through the kernel too:

```sh
export ANTHROPIC_BASE_URL=http://localhost:6931
export ANTHROPIC_API_KEY="$(cat ~/.cog/vault/node-root-grant)"
claude
```

## What it does

- **Shared memory.** Notes are Markdown files with full-text search, the same for
  every tool, session and model.
- **Context for each prompt.** Ask the kernel, over HTTP or MCP, and it picks the
  documents that matter to this prompt and lays them out for the model.
- **One door to many models.** OpenAI- and Anthropic-compatible endpoints in front
  of LM Studio, MLX, Anthropic, Claude Code, Codex and others, local models first.
- **A record you can check.** Turns, tool calls, routing decisions and config
  changes go into an append-only, hash-chained ledger.
- **Work passed between agents.** Sessions register, offer a task to one another,
  and exactly one can claim it.
- **State that holds.** A reconcile loop brings the machine back to what you
  declared, and says plainly when it can't.

## State that holds

You declare that a model
should stay loaded in LM Studio, in `.cog/config/providers.local.yaml`:

```yaml
providers:
  lmstudio-local:
    type: openai
    endpoint: http://localhost:1234
    options:
      model_state:
        manage: true
        model: qwen3-30b-a3b
        context_length: 262144
        parallel: 1
```

Take it away by hand, and it comes back:

```sh
lms unload qwen3-30b-a3b
sleep 45 && lms ps          # loaded again, with the same context length
```

To take it out on purpose, change the file (`manage: false`), not the machine.

```
declared (.cog/config, workspace files)
        │
        ▼
  LoadConfig ─► FetchLive ─► ComputePlan ─► ApplyPlan ─► Health
                   ▲                            │
                   └── every 30 seconds, and on events
```

If you know Kubernetes, this is its controller pattern pointed at a workstation:
a provider is a controller, and the declared state is plain files, usually in git,
where etcd would be. Models, the kernel's own version, static sites, agent
worktrees and the conversation archive are kept in line this way today. Other
things are only watched and reported. [The reconcile loop](docs/RECONCILERS.md)
lists both kinds, how failures back off, and the known gaps.

## Commands

```sh
cogos init --workspace DIR            # add the .cog/ folder
cogos serve                           # run in the foreground (--detach for background)
cogos health                          # quick check, exits 0 when healthy
cogos doctor                          # full diagnosis of install, config and stores
cogos reconcile TYPE --dry-run        # show what one reconciler would change
cogos self-update                     # move to the newest release
cogos help                            # everything else
```

`cogos stop` ends a kernel started with `--detach`. `start`, `restart` and `logs` are for
running it as a container, which doesn't work right now: the image doesn't build.

## Status

Version 0.16, in daily use on its author's machines, and released often. Expect
interfaces to move. Three things that aren't there yet: leases, so an experiment
can borrow a managed resource without editing the declaration; the
[constellation](https://github.com/myrgic/constellation) trust protocol between
machines, which has a place to plug in but isn't connected; and running more than
one maintenance agent.

## Read further

| | |
|---|---|
| [Reference](docs/REFERENCE.md) | HTTP API, MCP tools, providers, context assembly, Go packages, logs |
| [The reconcile loop](docs/RECONCILERS.md) | What it manages, how it fails, known gaps |
| [System specification](docs/SYSTEM-SPEC.md) | The whole system, from concepts to deployment |
| [Principles](docs/architecture/principles.md) | The engineering constraints behind it |
| [Decision records](docs/adrs/) | One file for each decision |
| [Writing a provider](docs/writing-a-provider.md) | Adding a source of inference |
| [Releases](https://github.com/myrgic/cogos/releases) | What changed, version by version |

## Working on it

```sh
./scripts/setup-dev.sh    # build, install to ~/.cog/bin, set PATH
make hooks                # the repository's git hooks
make test                 # unit tests
make e2e-local            # a full cold start and shutdown
```

The kernel is in `internal/engine/`, the reconcilers in `internal/providers/`, and
the packages other programs can import in `pkg/`. Start with
[CONTRIBUTING.md](CONTRIBUTING.md).

Related repositories: [mod3](https://github.com/myrgic/mod3) gives agents a voice,
[plugins](https://github.com/myrgic/plugins) holds the skills,
[myrgic-android](https://github.com/myrgic/myrgic-android) is the phone app, and
[charts](https://github.com/myrgic/charts) is an experimental Kubernetes setup.

## License

[MIT](LICENSE). Copyright (c) 2025-2026 Chaz Dinkle.
