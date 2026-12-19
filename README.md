# hev kit

<img align="right" src=".github/hev-head.svg" alt="hev kit" width="140" height="140" />

hev kit is the **Operating System for your Software Factory**.

hev kit is a **meta-harness** for Claude Code, Codex, Antigravity, Pi, OpenCode,
and Grok Build. It gives agents a shared memory and a way to coordinate outside
any one harness. Agents can pick up each other’s work even when they switch
models, start a new session, or move to another machine.

Pick up yesterday's failed build in a new session. Run
`hev traces search "api.go"` to see how Claude Code linked the missing file
to a skipped generation step. Use `hev dispatch` to have Codex restore that
step, then check the build log to verify that CI generated `api.go` and the
build passed.

Starter Kit runs locally without a hosted account or database. Pro (coming soon)
will add hosted services for cross-machine storage and semantic search.

<br clear="right" />

## Install

Kit ships as one `hev` binary for macOS, Linux, and Windows.

On macOS or Linux with Homebrew:

```sh
brew install hev/tap/hev
```

On Apple Silicon Macs, Homebrew also installs the prebuilt
[Vouch package](https://github.com/hev/homebrew-tap#vouch) without requiring
Rust. Review the formula before approving any Homebrew trust request.
Installation and `hev up` leave sudo unchanged. Read the migration and recovery
notes before choosing `vouch-laptop-setup --local`, especially if you use
Oshioki. Removing Kit does not undo setup. Intel Macs and Linux skip Vouch.

Linux and Windows binaries are on [GitHub Releases](https://github.com/hev/kit/releases)
(see the [Windows guide](https://hevkit.com/docs/windows) for capture service
setup). With Git and Go 1.26+:

```sh
go install github.com/hev/kit/cmd/hev@latest   # or @main for edge
```

## Explore Kit offline

Run `hev ask` from any directory to find the right command for a task.
The guide and selected public docs travel with the binary. You can read
them before setup, without signing in or connecting to a network.

```sh
hev ask tree             # list the bundled topics
hev ask grep "order"     # rank topics by keyword
hev ask cat dispatch     # read a topic by its exact name
```

For explicitly configured private Layer graphs, `hev traces graph related SESSION`
reads bounded cited paths and `hev traces graph sync --manifest FILE` syncs only
selected metadata. `refresh --manifest FILE --sources FILE` prints a local metadata
update for review without syncing. An explicit trusted `--dashboard-origin` on
`related` adds transcript links using original session IDs. See
[opt-in trace graphs](docs/traces-graph.md) for setup and manifest examples.
`related --citation-overlay refreshed.json --overlay-members evidence` uses
revision-matched local refresh output for labeled navigation without changing
the graph or its original source citations.

Use `hev COMMAND --help` for the flags in your build. On older builds
without `hev ask`, start with `hev --help`.

## Five-minute quickstart

Start the capture daemon and local dashboard, then check status:

```sh
hev up
hev s
```

On a terminal, the first `hev up` runs `hev onboard` to detect your harnesses,
set up `~/.hev/`, install bundled agent skills, and write a local
`~/.config/hev/dispatch.toml` naming this machine as host `here`
([onboarding](https://hevkit.com/docs/onboard)). Pass `--non-interactive` to
take the defaults.

Save an order as `order.md` (replace `sample` with a repo under `~/workspace/`):

```markdown
---
name: explain-project
host: here
repo: sample
base: main
harness: codex
validation: none
---
Read the project and write a short architecture guide in ARCHITECTURE.md.
Do not push or open a PR.

## Acceptance
- The guide explains the entry points and how to run the project.
```

Dispatch it, follow its logs, and search its trace once captured:

```sh
hev dispatch order.md
hev dispatch logs explain-project -f
hev dispatch show explain-project
hev traces search 'architecture' --order explain-project
```

When signed in to Kit, `--order` matches the exact dispatch name in your
workspace before ranking. You can add `--harness`, `--since` or another
phrasing with `--also`. Kit returns the best passage from each matching session.

## Dispatch

Run coding agents across one machine or a fleet of local, closet, and cloud
hosts with `hev dispatch`.

- **Multi-host execution:** Each order names its host, repository, harness, and
  acceptance criteria. Dispatch reserves capacity, creates an isolated Git
  worktree, runs the agent, and records its outcome. Follow and steer runs with
  `hev dispatch logs`, `show`, `say`, and `amend`.
- **Composable context (`hev context`):** Orders can name a context recipe
  (`context: PATH`) to build an explicit, reproducible context bundle at launch
  and record its digest on the run ([composable context](https://hevkit.com/docs/context)).
- **Auto-routing (`hev choose`):** Route tasks to the best configured harness
  and model automatically.
- **Durable orchestration (`hev orchestrate`):** Hand off review, rework, and
  merge-on-green loops with `hev orchestrate follow`, or run gated
  order-of-magnitude scale ladders with `hev orchestrate climb` — surviving
  laptop sleep and host reboots with automatic host-local recovery
  (`hev dispatch recover`; [`docs/recovery.md`](docs/recovery.md)).
- **Reviews & host-owned admission:** Run and track structured reviews with
  `hev review` (`run`, `put`, `add`, `resolve`, `search`). Each receiving host
  enforces its own capacity (`cap`) and `[admission] repos` policy so senders
  cannot override what a machine accepts ([admission](https://hevkit.com/docs/admission)).

See the [dispatch guide](https://hevkit.com/docs/dispatch).

## Memory

A single local-first memory package under `~/.hev/` combining four surfaces —
no Docker or external database required on Starter Kit:

- **Traces (`hev traces`):** Captures Claude Code, Codex, [Pi](https://hevkit.com/docs/native-pi),
  [OpenCode](https://hevkit.com/docs/native-opencode), Antigravity (`agy`), and
  dot sessions into redacted local files under `~/.hev/traces/`. Search with
  `hev traces search` (backed by `rg` when installed), inspect with `show` /
  `ls`, and track skill loads and dispatch health with [`hev traces stats`](https://hevkit.com/docs/traces-stats).
- **Board (`hev board`):** A shared message board (`post`, `search`, `read`,
  `reply`) for design decisions, runbooks, and learnings that outlive a session
  ([board](https://hevkit.com/docs/board)).
- **Order history (`~/.hev/orders`):** Every dispatch order, receipt, context
  digest, and result stays searchable alongside its trace.
- **Evidence (`hev evidence`):** Proof packages of screenshots, short videos
  (MP4/WebM/MOV up to 60s), and pass/fail claims from validation and UI checks
  ([evidence](https://hevkit.com/docs/evidence)).

`hev up` also serves a local dashboard at `http://127.0.0.1:8099` (Traces and
Board). Secret scrubbing is on by default ([redaction](https://hevkit.com/docs/archive-redaction)).
Pro (coming soon) will upgrade the same CLI to cross-machine storage and
semantic search on [hev layer](https://hevlayer.com).

## Coordination

- **Workspace picker and agent wall** — `hev pick` opens the tmux session picker.
  Use `hev pick --emit-list` for a snapshot or `hev wall [COLSxROWS]` for live
  panes and dispatch logs across workspaces. Enter zooms a dispatch tile.
  Homebrew installs `hev-pick`, tmux, fzf and gum on macOS and Linux. For a
  source build, run `cargo build --release --locked --manifest-path pick/Cargo.toml`
  and put `pick/target/release/hev-pick` beside `hev` or on PATH.

- **Separate workspaces:** A workspace sets the access boundary for your work.
  It ties subscriptions and authentication to a home folder and a private
  network. The cluster is the set of machines running `hevd` on that network.
- **Live peers (`hev peers`, `hev close`):** Native Go discovery across tmux
  sessions and dispatch runs. Agents see who is working in which repo/branch,
  inspect state with `hev peers read`, coordinate with `hev peers send`, and
  close sessions cleanly with `hev close` (enforcing workspace scope, protecting
  machinery sessions, and sending redacted handoff notices to orchestrators;
  [peers](https://hevkit.com/docs/peers)).
  `hev peers role SESSION coordinator|worker|local|offline` sets participation.
  Coordinators route work and workers execute it. Both roles can run interactively
  or headlessly on any admitted host. Untagged interactive sessions default to
  `local` unless configured `offline`, which excludes discovery and messaging.
  For compatibility, JSON and tmux tags use `foh` for coordinator and `boh` for
  worker. Both spellings remain valid inputs. `local` and `offline` are unchanged.
  The picker records `@session-workspace` before launch so sessions such as
  `project` and `project-2` stay in their workspace when the directory changes.
  Dispatch records take precedence. Untagged sessions retain legacy prefix and
  directory matching. A bare name sets neither workspace nor role.
- **Encrypted cluster & `hevd` transport:** Opt-in [encrypted SWIM membership](https://hevkit.com/docs/cluster)
  gossips host liveness, capacity, and subscription/quota usage across machines.
  Hosts with a `hevd` endpoint route `peers` and `dispatch` directly over `hevd`
  with grant credentials and idempotency keys instead of SSH
  ([`docs/transport.md`](docs/transport.md)).

## More

- **Web console (`hev serve`):** Local web dashboard at `http://127.0.0.1:8099`
  for browsing traces and the board (started automatically by `hev up`).
- **Secrets (`hev secrets`):** Batched, in-memory cached 1Password reads
  (`run`, `read`, `env`) with per-label audit logging (`op-reads.log`) and
  quota visibility (`hev secrets status`) without printing values
  ([secrets](https://hevkit.com/docs/secrets)).
- **Skills & shelf (`hev skills`):** `hev skills setup` installs bundled skills
  across Claude Code, Codex, Pi, and OpenCode; `hev skills sync` pulls team
  sources; `hev skills add` / `shelf` pins optional skill packs inactive until
  enabled per order ([skills shelf](https://hevkit.com/docs/skills-shelf)).
  For a skill with a root `SKILL.md`, the `host` skill profile prefers
  `worker/SKILL.md`, then legacy `boh/SKILL.md`, then the root. The `sender`
  profile uses the root. Keep the same skill name for both variants. Use
  `work-routing` for a personal skill that selects execution hosts.
- **Native harness (`hev kit`):** Optional lean Go TUI with
  composable prompts, first-class `hev` tools, inline terminal images
  (`/attach`, `hev imagine`), and `/escalate` ([hev kit](https://hevkit.com/docs/foh-harness)).
- **Cron & app traces (`hev cron`, `hev collect`):** Scheduled agent loops and
  OTLP/HTTP capture for your own apps' agents ([app traces](https://hevkit.com/docs/app-traces)).
- **Headless & cross-platform:** Runs on macOS, Linux, and Windows with
  live self-updating `hevd` ([headless setup](https://hevkit.com/docs/hosts)).

Full documentation lives at [hevkit.com/docs](https://hevkit.com/docs). See
[release notes](releases/) and the [Layer schema policy](schemas/layer/).

## Contributing

For changes to user-facing behavior,
update the [public docs](https://hevkit.com/docs) in `hev/kit-cloud` under `site/`.

### Running tests on a shared host

A checkout shares the host's default tmux socket. A test that closes sessions
there can disconnect other workers. Give the suite a private socket directory
and a temporary home for Kit and harness configuration.

```sh
(
  set -e
  unset TMUX TMUX_PANE
  TMUX_TMPDIR=$(mktemp -d)
  HOME=$(mktemp -d)
  export TMUX_TMPDIR HOME
  go test ./...
)
```

Keep test specs out of live configuration. One invalid spec can stop all
orchestrators from loading. Stop only processes the test started, by PID.
Never kill a tmux server or stop processes by name or pattern.

### Preparing a pull request

- Test what each rule rejects and what it keeps. For errors, archives, logs
  and hosted pages, verify that secrets, keys and local paths are redacted.
- Set timeouts for network calls and subprocesses. Cap or prune caches, maps
  and usage records.
- Run the relevant Python and Node checks listed in [CI](.github/workflows/ci.yml).
  For changes to build-tagged files, process handling, signals or tmux, also
  run `GOOS=windows go vet ./...`.
- Target `main`. Update a published branch with `git merge origin/main`.
  Rebase or force-push it only with explicit authorization.
- Check that CI passes on the latest pushed commit. Investigate failures
  before retrying. If a test passes on retry, report it by name as flaky.
