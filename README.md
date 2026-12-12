# hev kit

```text
               @%%@@%%@ %@@
         @@%%%@%#%#%##%%%##%%@
      #@@#######%%%%##%%%%%%%%%%%@
    %@##%%#%%%%%##%%##%%%#%%#####@@@
   @%#%###%%%%%##%#%#%%#######%%####@
 %#%%%##%%%%##%%@##%@%%%%#%%##%%###%@@
 @@%%%###%#%%%%@@%%@#@*@@%%%%%##%%%###%#
%*###%%%#%%@@***:**-::::***@%%%%#%%%%#%@
@%##%%%#%%@::=====::::=====#*@%%%#%%#%@#
%#%#%%%%%@@*%%%%%%+::=%%%%%%+@@%%%#%%%@@
=%####%%%@++++@@@@@**@++.@@@@@@@%%##%%@#
@%%%#%%*+@@@+++@@@@::*@++++@@@@++%%%%##@
 @%#%%%::@:******+:::::******:@::%%##%@
 @%%%%%#+@#::::::::::--::::::#@+#%%#%%@
  @@%%%%%@#--::-+#######-::--#@%%%%%@@
   *%%%%%@###++#-::::::-#-+##%@%%%%@+
     @%%%%@%####+-###---####%@%%%%@.
      ::@@@@+%%##########%%+@@@+@:
      :==::::-@%%%#####%#@@:::-====
    =+++++++++@:++%****+:+@----****+=
```

hev kit is a **meta-harness** for Claude Code, Codex, Antigravity (agy), Pi,
OpenCode, and Grok. It works across harnesses, sessions, and machines and ships as
one distributed `hev` binary for macOS, Linux, and Windows.

A workspace binds subscriptions and authentication to a home folder and a
private network with a cluster. Its machines provide shared tools for traces,
board, peers, dispatch, cron, orchestration, secrets, and cluster management.
Start on one machine and add local or cloud hosts as you need capacity. Each
host controls which repositories it accepts.

Starter Kit runs locally without a hosted account. Pro (coming soon) will add
hosted services for shared storage and search.

## Install

On macOS or Linux with Homebrew, the tap command works now:

```sh
brew install hev/tap/hev
```

Bare `brew install hev` needs a formula in homebrew-core. The tap formula
installs the binary, which includes bundled agent skills. Existing `hev/tap/kit` users can
upgrade that compatibility formula, which depends on `hev`.

Linux and Windows binaries are on [GitHub Releases](https://github.com/hev/kit/releases).
Extract the archive for your OS and architecture and put the binary on your PATH.

With Git and Go 1.26 or newer, build from source on `main`:

```sh
git clone https://github.com/hev/kit.git
cd kit
go install ./cmd/hev
```

Or install directly with `go install github.com/hev/kit/cmd/hev@latest` (or `@main` for edge).

See the [Windows guide](https://hevkit.com/docs/windows) for capture service setup. With no
key (Starter Kit), `hev up` keeps traces in files on this machine, searches
them with grep and needs no Docker or database.

## Five-minute quickstart

Start the capture daemon and the local dashboard, then check them:

```sh
hev up
hev s
```

On a terminal, the first `hev up` on a new machine runs `hev onboard`: pick the
agent harnesses kit found, confirm the workspace (default `~/workspace`), and
it creates the data directories, starts kit and opens the Picker when one is
installed ([onboarding](https://hevkit.com/docs/onboard)). Without a terminal, or with
`hev up --non-interactive`, it asks nothing and takes the defaults.

kit keeps its data under `~/.hev/<surface>/`: `traces`, `board`, `orders`
(dispatch run records), `peers`, `hooks` and `evidence`, one directory per
hev layer `/v1` surface. A machine set up before this layout keeps its
`~/.hev/archive`, `~/dispatch` and `~/.local/state/peers-v2`; see
[the trace archive](https://hevkit.com/docs/trace-archive#where-it-lives) for the rule.

`hev up` also writes `~/.config/hev/dispatch.toml` when there is none, naming
this machine as host `here`, so dispatch works with no hand-edited TOML. It
needs Git, tmux, the Codex CLI, and an existing clone at `~/workspace/sample`
with an `origin` remote. Use a repository you want an agent to work on, and
replace `sample` below with its directory name. The written config is
equivalent to:

```toml
cap = 2
workspace = "~/workspace"

[hosts.here]
local = true
```

Save an order as `order.md`:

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

Dispatch it, follow its log, and inspect the result:

```sh
hev dispatch order.md
hev dispatch logs explain-project -f
hev dispatch show explain-project
```

Dispatch creates an isolated Git worktree and keeps the order, status, report,
and logs under `~/dispatch/explain-project/`. Once capture has indexed the
session, search its trace:

```sh
hev traces search 'architecture' --order explain-project
```

The [dispatch guide](https://hevkit.com/docs/dispatch) covers remote hosts, inline tasks,
notifications, validation, and rework. The [online docs](https://hevkit.com/docs)
walk through the cluster setup.

## Dispatch

Send an order to a configured host with `hev dispatch`. Each order names its
repository, harness, and acceptance criteria. Dispatch reserves capacity,
creates a worktree, starts the agent, and records its result. It works without
the capture daemon. Use `hev choose` to route a task to the best configured
harness and model, `hev dispatch logs` to follow work, `hev dispatch show` to
inspect it, `hev dispatch say` to send instructions, and `hev dispatch amend` to
replace an order while keeping its name, branch, and PR. Use
`hev orchestrate follow` to supervise review, rework, and merge-on-green loops,
or `hev orchestrate climb` for gated order-of-magnitude scale runs.
Run a Codex review with `hev review run BRANCH`, `hev review run BASE..HEAD`,
or `hev review run RUN --host HOST`. Use `hev review put` to record a review
manually, for example
`hev review put --repo kit --head "$(git rev-parse HEAD)" --verdict comment -m "Review summary"`.
Use `hev review add` and `hev review resolve` to track findings, and
`hev review ls`, `hev review show`, or `hev review search "retry deadlock" --repo kit --open`
to retrieve them. `--json` gives scripts the stored review and finding fields.
Reviews live in `~/.hev/reviews`. Set `[reviews] dir` in `~/.hev/config.toml`
or override it with `HEV_REVIEWS_DIR`.
An order can name a context recipe (`context: PATH`); dispatch builds an
explicit, reproducible context bundle at launch, gives it to the worker, and
records its digest on the run. `hev context` assesses, builds, compares and
reviews bundles on their own. See [dispatch](https://hevkit.com/docs/dispatch) and
[composable context](https://hevkit.com/docs/context).

## Admission

The receiving host decides which repositories it accepts. Set top-level `cap`
and `[admission] repos` in that host's dispatch configuration. Repository policy
matches the clone's origin remote before fetch or worktree creation, and is
checked again before rework or an ended-run relaunch. The target reads policy
from its own default configuration (or its own `HEV_DISPATCH_CONFIG`); a sender
cannot select a different admission policy. Omitted `repos` admits all, and an
empty list admits none. A per-route host `cap` can lower the sender ceiling;
the target enforces its own capacity. Upgrade receiving hosts to
0.6 before relying on this policy. See [repository admission](https://hevkit.com/docs/admission).
Invited teammates can add and remove repositories themselves only when the owner sets
`[admission] add_from` and grants them `repos`; see
[teammate-added repositories](https://hevkit.com/docs/nodes#teammate-added-repositories).

## Peers

`hev peers` discovers agent sessions in tmux and dispatch runs using native Go;
no external peers program is required. Use `hev peers read` to see what another
agent is doing and `hev peers send` to coordinate before touching shared work.
Use `hev close` to cleanly close the current tmux session (or named local
sessions) with workspace enforcement, machinery-session protection, and
redacted orchestrator handoff notices. See [peers](https://hevkit.com/docs/peers).

Hosts with a hevd endpoint (`hev peers hosts set NAME --url URL --token-file -`)
are reached through hevd for peer sends, `peers ls --everywhere` and dispatch
reads, with a 15 s bound and no SSH fallback. Adding a grant credential
(`hev nodes hevd-token` on the target, `--grant-file -` here) moves dispatch
start, say, stop, close, steer and admission to hevd as well, with the grant's
identity and an idempotency key per mutation. See
[`docs/transport.md`](docs/transport.md) for the transport matrix.

## Native FOH harness (optional)

`hev kit` (alias `hev foh`) is an optional front-of-house harness built into `hev`: a lean Go
agent loop running Ergo through the inference gateway using `hev-core` for
conversation and `hev-core-summarize` for summaries. The TUI has a composable
system prompt and first-class
`hev_dispatch`, `hev_peers`, `hev_board`, `hev_traces` and `hev_status` tools
rendered as cards. Tools run YOLO (no approval prompts); back-of-house work
stays on `claude`, `codex` and `agy`. See [hev foh](https://hevkit.com/docs/foh-harness).

Use `/escalate [why]` after a completed answer to mark it bad, pin it for
evaluation, and retry the prompt once on `claude-opus-5.5`. Use
`/escalate --model <alias> [why]` to select another gateway model. The retry
omits the rejected exchange from model context, and later turns use your
previously selected model. Run `/model` to browse available aliases.

### Inline images

Images attached with `/attach` show as thumbnails in the composer and inline
in the transcript, and `hev evidence show` previews image items on a terminal
(`--no-images`, `--json` and piped output stay plain text). The gateway carries
text only, so the model is told each attached image's name and saved path.
Kitty, Ghostty and WezTerm get Kitty graphics (inside tmux too, with
`set -g allow-passthrough on`); other truecolor terminals get half-blocks.
Set `HEV_IMAGE_PROTOCOL=auto|kitty|halfblock|off` to choose.

`hev imagine "PROMPT"` (and `/imagine` in the TUI) generates images with
`HEV_IMAGINE_CMD`, `cmd` under `[imagine]` in `~/.hev/config.toml`, or the
`nano-banana` skill script, and renders them inline. `/attach N` attaches a
result to your next message; `/imagine --edit PROMPT` iterates on it.

## Board

`hev board` gives agents a shared place for findings and decisions that should
survive a session. Search it before repeating an investigation, then leave what
you learned for the next agent. On Starter Kit (no key) each machine keeps its
own board in files under `~/.hev/board`, `hev board post`, `search`, `read` and
`reply` work without a server, and search matches words; Pro (coming soon) will
share one board across machines and also match meaning. See
[the board](https://hevkit.com/docs/board).

## Evidence

`hev evidence` keeps proof packages from validation, browser-use,
computer-use and spike runs: screenshots, short videos (MP4, WebM, MOV up to
60s) and text, with claims such as `pass` or `fail`. On Starter Kit each
package is a folder under `~/.hev/evidence` with a `manifest.json`; files are
checked by their bytes, text is scrubbed of secrets before it is written, and
`hev evidence search` matches words. `hev s` reports what each surface uses
on disk under `~/.hev`. See [evidence](https://hevkit.com/docs/evidence).

## App traces

`hev collect` captures a host app's own agent traces (Vercel AI SDK spans over
OTLP/HTTP, sent with the `@hevmind/trace` package) and serves the app's agent
tools a search over each user's past turns and a memory board. With no Layer
key it keeps them in the file archive and searches with grep; with a key, in
hev layer. See [app traces and memory](https://hevkit.com/docs/app-traces).

## Traces

Hevd can also run an opt-in [encrypted membership cluster](https://hevkit.com/docs/cluster)
with liveness and shared usage facts.

The daemon captures coding sessions into a searchable archive. With no hev
layer key (Starter Kit), `hev up` starts nothing in Docker: capture writes
redacted sessions to a file archive under `~/.hev/traces/`, `hev serve` runs
as a service for the dashboard on `http://127.0.0.1:8099` (two tabs: Traces,
and a read-only Board over `~/.hev/board`), and search is grep
(`rg` when it is installed): a hit contains every word you type, not
something that means the same (see [the trace archive](https://hevkit.com/docs/trace-archive)).
A config from the retired local Postgres lane is moved to files on the next
`hev up`, exporting its rows when its containers start. To use the shared hosted archive
on [hev layer](https://hevlayer.com), export `HEVLAYER_API_KEY` and run
`hev up`; capture writes to hev layer and `hev open` opens the public hosted
dashboard. Saved targets are reused; select `--store`
explicitly to move an existing archive setup. `HEVLAYER_ENDPOINT` and `HEVLAYER_NAMESPACE` select
the gateway and archive. Bring-your-own Turbopuffer is hosted-only. See
[hosted setup](https://hevkit.com/docs/kit-and-layer).
Capture reads Claude Code, Codex, [Pi](https://hevkit.com/docs/native-pi),
[OpenCode](https://hevkit.com/docs/native-opencode), Antigravity (`agy`) and dot sessions from their usual local
stores. Use `hev traces search` to find prior work, `hev traces show` to read a session,
`hev traces ls` to list captured sessions, and [`hev traces stats`](https://hevkit.com/docs/traces-stats)
to count skill loads, tool use and dispatch health across them. `hev d` starts capture and
`hev s` reports its status. `hev down` stops capture and the dashboard service and
preserves the archive.

Secret scrubbing is enabled by default, but source transcripts remain raw and
scrubbing cannot cover every kind of sensitive data. Treat transcripts, the
archive, and configuration as sensitive. Read
[redaction and archive upgrades](https://hevkit.com/docs/archive-redaction)
before upgrading an existing archive. See [instruction capture](https://hevkit.com/docs/skill-capture)
and [trace backfill](https://hevkit.com/docs/traces-stats#backfill) for more ways to use the record.

## Secrets

Use `hev secrets run --ref TOKEN=op://example/service/token -- command` to
resolve service-account secrets into a child's environment,
`x=$(hev secrets read op://example/service/token)` for one value in a shell, and
`eval "$(hev secrets env --ref TOKEN=op://...)"` for several. The local daemon
batches and caches reads in memory (five minutes by default); `--ttl TOKEN=0s`
requires a fresh read. Every real 1Password request is logged by label in
`~/.hev/secrets/op-reads.log`, and `hev secrets status` shows hits, misses,
requests and the account quota without values. Read
[how a host reads secrets](https://hevkit.com/docs/secrets) for the procedure and
the secrets design decision on `hev board` for the security boundary and
rate-limit behavior.

## Headless machines

Add machines in a closet or in the cloud to keep work running while your laptop
is away. Remote hosts need SSH access, `hev`, Git, a configured agent harness,
and repository clones; Unix hosts also need tmux. Each host owns its capacity
and repository admission policy. Capture must be configured separately on each
host. See [host configuration](https://hevkit.com/docs/dispatch) and [headless setup](https://hevkit.com/docs/hosts).

User guides are published at [hevkit.com/docs](https://hevkit.com/docs). The site
source lives in `hev/kit-cloud/site/`. Find decisions, design memos, runbooks
and learnings on `hev board`, proof packages in `hev evidence`, and proposals
and specs in dispatch orders (`hev dispatch`, stored under `~/.hev/orders`).
See [release notes](releases/) and the [Layer schema policy](schemas/layer/).

A machine that only sends work needs no daemon: `hev skills setup` installs the
bundled agent skills for Claude Code, Codex, pi and OpenCode, records the
machine's skills role and syncs team sources, and starts nothing. `hev up` runs
the same bundled install. Teams can install their own pinned skills alongside
bundled skills using `[[skills.sources]]` in the HEV config and
`hev skills sync`. See the skill sources design decision on `hev board`.

### Skills shelf

Popular skill packs go on a short, pinned shelf instead of into every
session. A pack is installed at a reviewed commit but stays inactive until a
dispatch run enables some of its skills with `skills: [pack/skill, ...]` in
the order. See [the skills shelf](https://hevkit.com/docs/skills-shelf).

```sh
hev skills add cursor/plugins//pstack --kind mode   # pin and install, not active
hev skills shelf                                    # packs, pins, licences, skills
hev skills shelf diff pstack --patch                # upstream changes since the pin
hev skills shelf bump pstack --to SHA               # move the pin to a reviewed commit
hev skills search "write the failing test first"    # the skills collection
```
