# Kit real-agent memory pilot v1: blocked preflight

This track evaluates coding transfer and conflict resolution with Neon, Sol and
Opus as actual Kit agents. It is separate from controlled Qwen/LongMemEval
calibration. **Zero evaluated sessions have started; there are no scores.**

`preflight.json` records observations, unresolved gates and proposed caps. Null
fields mean unverified, never a default or a pass. The first disabled/Starter
pair and remaining ten sessions are blocked until every gate below has receipts.
The cap proposal is not yet a frozen, executable experimental manifest.

## Reuse and route gates

The only identified pilot is [draft PR #495](https://github.com/hev/kit/pull/495),
head `1ee5138e13488fe6b4d7d46d81e8eea01c9a9174`. At preflight it was open,
unmerged, and retrieval-only. Its exact contents were inspected without editing,
copying or rerunning them. A request to `macbook/kit-2` for the exact merged
real-agent harness and route/parity contract is pending. Do not create a second
runner or treat this retrieval adapter as agent execution.

Installed Kit identifies as `0.9.0-edge.d44c8f5`, commit
`d44c8f5a98bfe7a8200dd5f79b4a567bf4f73ee8`, with `vcs.modified=true`.
Its binary hash is pinned in the receipt; the commit alone cannot reproduce it.
No native gateway mapping or included-subscription entitlement was established.
No gateway inference or custom direct API reader was used.

| Agent | Explicit managed alias proposed | Observed availability | Missing gate |
| --- | --- | --- | --- |
| Neon | agy `gemini-4-neon-high` | Advertised; Gemini quota remaining | Served ID, release, context and parity |
| Sol | codex `gpt-6.1-sol` | Cached model; ChatGPT login; 80% weekly remaining | Served ID and parity |
| Opus | claude `opus` | Claude 2.1.321 OAuth login | Exact served ID/version, included quota, context and parity |

Both cached and explicit-refresh Kit quota observations reported Claude quota
unavailable. Authentication alone does not establish included availability.
agy's advertised Opus is not substituted for Claude-managed Opus.

## Isolation and tool receipts

One trusted, credential-free shell probe restored a fresh existing small
Firecracker base with network disabled and remote snapshot sync disabled. It
passed on its first attempt: assertions checked absence of the live checkout,
host credential directories and evaluator-only canary, and absence of six
credential/socket environment variables. Restoration took 407 ms. No agent ran.
The guest had `hev` and Codex, and lacked agy and Claude. This proves only those
base-snapshot checks; it does not establish authenticated evaluation isolation.
The output scrubber redacted path keys; the command and exit receipt retain the
assertion definitions. Avoid parsing the repeated redacted keys as distinct data.

A source-only Kit inventory produced 16 complete tool schemas with canonical
JSON SHA-256
`1169c63e12fd9a2baf37807483eb091fc6402b4cb972e7309f00d80dd60be415`.
It includes shell/file tools, live coordination tools, web search and image
generation. This is not a safe evaluation allowlist or evidence of identical
runtime tools. The evaluated harness must restrict capabilities, backend state,
network and filesystem outside the agent, and record the complete effective
schemas plus behavior per route. Equal tool names alone are insufficient.

Require fresh isolated sessions, no host HOME/history/config/mounts, no operator
credentials in tools or the guest, and a broker for included authentication.
Keep scorer, gold and hidden tests in the supervisor's separate boundary. After
the agent exits, score its exported diff in a fresh trusted test sandbox. Never
put task text, history, install scripts or model-generated commands into the
privileged supervisor. A temporary HOME or a worktree alone is insufficient.

## Public sources and task freeze

The initial browser view of the public dataset page returned viewer task and
gold-patch snippets into the privileged supervising session. No evaluated agent
used them and no task was scored. This is supervisor contamination and a
protocol deviation. Later API fetches were metadata/docs only; trajectory bodies
and executable benchmark test scripts were not downloaded or run.

| Source | Exact revision | Declared license / split |
| --- | --- | --- |
| [VibeMemBench](https://huggingface.co/datasets/Tongyi-ConvAI/VibeMemBench) | `11164976b4f920cdb0d0cd570ca572e49acea1e8` | Apache-2.0 card; `test.parquet` only; upstream task licenses vary |
| [MemoryAgentBench code](https://github.com/HUST-AI-HYZ/MemoryAgentBench) | `538026089d1a8a8eff05121d0db89b388f360eba` | MIT |
| [MemoryAgentBench data](https://huggingface.co/datasets/ai-hyz/MemoryAgentBench) | `7ea066982b140a19337e17e60d45d4076e042faf` | MIT card; named competency splits, including `Conflict_Resolution` |
| [MultiHop-RAG code](https://github.com/yixuantt/MultiHop-RAG) | `c1c1287aa60a94acf9c4d20c891c9cd611a0f6e8` | No repository license file found in pinned tree; do not copy code |
| [MultiHopRAG data](https://huggingface.co/datasets/yixuantt/MultiHopRAG) | `71ac0d0bd1f951d2d6b70311f7d2ae404e1ffa82` | ODC-BY card; QA and corpus configs; development boundary unverified |

VibeMemBench's card distinguishes solver fields from hidden construction fields,
gold and tests. Preserve that allowlist. Its history includes target trajectories:
require matching repository and a strictly smaller upstream issue/PR number,
using its documented chronology rule. Exclude the target itself and future
histories. Check the selected task's upstream license independently; the card's
license is insufficient for all repositories.

No development partition was supplied. Freeze exactly two development tasks
(coding and conflict) with task/repo/history/test/gold hashes and cutoff before
any outcome; do not silently relabel test tasks as development or shop cases.
Include a Kit failed-run history superseded by a proved fix, distractors, wrong
revisions and missing proof. Define evidence citations and abstention gold
outside the agent boundary. Do not infer conflict scoring from retrieval hits.

## Bounded execution after gates clear

Reuse the exact merged Kit harness and record release/commit, explicit alias,
actual served ID, effort, prompt/context hash, effective tool schema and sandbox
receipts for every session. The proposed envelope is 600 seconds, 24 model
requests, 96,000 total input tokens, 16,000 total output tokens and 32,000 context
input tokens per session, with high effort identically within each model pair.
These limits require enforcement and versioned freeze before execution; missing
counters are a blocker. Additional paid inference budget is zero.

Validate the Sol coding disabled/Starter pair first with identical repo, cutoff,
tools, budgets, effort and fresh state. The only experimental difference is
memory availability; empty memory and Starter must share the same tool schemas.
Stop for isolation, parity or scoring defects. Only then allow the other ten
sessions, keeping the same two tasks for all models. Preserve first-attempt raw
outputs, diffs, hidden-test logs, citations, abstentions, latency, turns and token
accounting, including failures. Do not retry failures until green; any later
pass after a failure is flaky and must be named.

Report within-model paired pass@1, gains and regressions separately, evidence
completeness/citations and correct abstention. Missing tests or proof cannot
count as success. Keep easy cases and report a ceiling if controls are near
perfect. Predefine harder history-depth, conflict and distant-join strata in a
later version before outcomes; no held-out tuning or pooled incompatible scores.
Graph benefit requires matched hybrid versus hybrid+graph runs. Hindsight
remains halted; semantic/extract work is untouched.

## Governing priority (verbatim)

NEW standing priority from Adam. Persist in checkpoint and lg14-eval/verify/final orders. Run realistic end-to-end memory evaluation IN KIT using Neon, Sol and Opus as the actual agents/readers. Separate versioned track from frozen controlled Qwen comparison. Coordinate with macbook/kit-2 to reuse harness and avoid overlap. At first free slot start lg14-eval in kit on non-graph pilot and harness, do not wait for graph merges or Hindsight. Keep lg14-semantic/extract running. Preflight installed Kit model routes, included subscriptions only, no new paid spend. Prefer native Kit with explicit model aliases and actual served ID receipts; if unavailable use Kit-managed agy Neon, codex Sol, claude Opus with identical Kit tool surface, record harness differences and separate results. No silent substitution or fallback. No custom direct API reader. Verify tool parity and no extra context. Isolated fresh sessions without live workspace access, public/synthetic corpus only, sandbox repo execution with hidden tests and gold outside agent access, no credential exposure. No untrusted task text in privileged agent. Pin releases and verify licenses/splits. Based on kit-2 priority lead VibeMemBench https://huggingface.co/datasets/Tongyi-ConvAI/VibeMemBench real coding transfer with prior histories and held-out tests. Add Kit multi-session failed-run to superseding fix to evidence incl distractors, wrong revisions and missing proof. Diagnose using https://github.com/HUST-AI-HYZ/MemoryAgentBench conflict resolution and https://github.com/yixuantt/MultiHop-RAG supporting evidence. LongMemEval stays calibration. First pilot two fixed public development tasks per model (coding plus conflict), memory disabled vs Kit Starter = 12 bounded sessions, validate one pair first. Same starting repo, cutoff, tools, budgets, effort policy and fresh state. No test case shopping. Add hybrid vs hybrid+graph on identical tasks when ready. Include Hindsight only after independent remedy and parity, halted currently; Mini v2 validation running. Primary within-model paired pass@1 and regressions on real tasks, evidence completeness/citations and abstention, latency, turns, tokens, failures. Show wins AND harms. Report ceiling if controls near perfect, predefine harder strata (history depth, conflict, distant joins), keep easy cases, no tuning on held-out. Preserve halt/challenge rules. First report route receipts, exact task pins, pilot outputs and blockers; avoid sweeping expensive runs. Do not let duplicated inventory leave work idle, report promptly.


## Standing experimental stop and challenge instruction (verbatim)

Persist this in every experiment order.HALT routine hill climbing and candidate promotion immediately if paired dev complete evidence recall@5 trails matched Hindsight or hybrid by >=10 percentage points on the full dev comparison, two rounds fail to improve, or any leakage, fabricated proof, broken parity or severe control regression occurs. Tiny fixtures only trigger investigation, no performance conclusions. Report gap with counts, uncertainty and failure examples to lyr. Freeze candidate, scorer, corpus and baseline pins. Require fresh independent adversarial review via hev review run and independent validator: try to disprove graph value and favored diagnosis; audit input parity, ingest loss, source mapping, truncation, time, scorer, errors and model/budget parity. Blind-review paired wins AND losses; identify stage via oracle evidence, graph-off, shuffled-edge and strong simple retrieval controls. Record competing hypotheses and falsifiers; run low-cost isolated dev-only diagnostics while promotion halted. Resume remaining bounded dev experiments only after independent challenge and reproducible evidence isolate a cause and a distinct predicted fix with predeclared success and rollback rules. If unresolved, exhausted or sealed miss, stay halted and report options. No test retuning or spend expansion.
No full dev comparison or tuning rounds exist yet; no measured halt threshold has been reached. No promotion authorized by fixture results. Instruction and frozen fixture path delivered via authorized dispatch say to active lg14-hindsight for preservation in reports/orders.

## Dispatcher correction

The 2026-12-15T13:56:57Z inbox supersedes the historical Mini-v2-running clause
above: Hindsight's independent current-head verdict is FAIL at
`4f07128913e2e20f413ba0cefc04c9f1aad7b86c`; runtime remains halted. Mini feature
validation also could not launch because its admission file was missing.
These do not block independent non-graph preflight and do not authorize a
substitute route. Downstream verify/final order drafts in the dispatch artifacts
retain the governing priority and stop instruction verbatim plus this correction.

## Evidence packaging deviation

A subsequent `hev evidence put` followed the host's signed-in storage default
and attempted a hosted request despite the order's no-live-cloud restriction.
It was refused with HTTP 503; no package ID was returned and backend write
state is unverified. Storage resolution should have been checked first. The
command was not retried. Its follow-up JSON parser failed on empty output.
The proposed payload contained sanitized preflight/public metadata and trusted
order drafts, with no benchmark target/gold bodies or evaluated credentials.
Receipts remain local dispatch artifacts, with the failure retained explicitly.

## Supervisor contamination gate

The initial public webpage viewer exposure described above means this worker
cannot certify an untouched supervisor context. Freeze this checkpoint and do
not start scored sessions or promote a candidate. Require fresh independent
adversarial review via `hev review run` and an independent validator before
resuming. They must audit source acquisition, task selection, scorer access,
credential/storage routing and runtime parity, and use an unexposed supervising
context for task preparation. Independent review was not launched under the
unresolved route/harness gates. No experimental result exists to promote.
