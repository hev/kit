# Offline real-agent preparation: blocked before task generation

This is a preparation draft for an opt-in synthetic Kit development harness.
No harness, task pair, scorer, adapter, or authenticated launch is implemented
or authorized by this document. Product behavior is unchanged. Synthetic
results, if eventually produced, cannot support held-out benchmark claims,
model parity, graph value, or competitor benefit.

The governing order requires a hard stop before creating task bodies when
supervisor/task/scorer separation cannot be enforced. That prerequisite has
not been established here. This document records the boundary needed to
resume; it is not a completed offline acceptance handoff.

## Missing primitive

Provide an independently controlled, offline task-generation/scoring boundary
whose supervisor-facing interface exports only opaque identifiers, hashes,
and bounded manifests. The evaluated agent must have a separate sandbox and
receive only its admitted task, repository, and cutoff history. Hidden tests,
gold, generator/scorer storage, and other sessions must remain inaccessible.
The privileged supervisor must never receive untrusted task bodies or gold,
including through stdout, stderr, failure diagnostics, tool results, reports,
or repository changes.

The native Kit Firecracker worker is a potential execution component, not
proof of this additional separation. See [sandbox documentation](sandbox.md),
[guest protocol](../internal/sandbox/assets/guest.py), and
[host request/result types](../internal/sandbox/runtime_linux.go). Its general
command execution and output/file/bundle return paths do not themselves
establish an independent task custodian or a manifest-only export policy.
A VM-runtime availability check cannot establish those properties either.
No claim is made that Kit cannot support a future implementation.

Do not substitute a same-user hidden directory, file permissions, a task-text
instruction, or a fake transport for an enforced boundary. Do not acquire
upstream benchmark bodies, previous evaluation transcripts, dataset viewers,
gold, or source-acquisition artifacts to work around this stop. No dependency
on retrieval-only PR #495, a kit-2 acknowledgement, or another evaluation's
branch is required for this isolated scope.

## Deferred offline acceptance work

All items below remain unverified. They are requirements, not test results.

1. An independent generator must create one fresh synthetic coding transfer
   task and one conflict/supersession/evidence task without prior benchmark
   exposure. Freeze hashes of each task, repository, complete admitted history,
   cutoff, scorer, and budgets before any outcomes. Record custody and
   generation/scoring/agent isolation receipts without exporting bodies.
2. Build an opt-in adapter using native Kit, or explicitly permitted Kit-managed
   agy Neon, codex Sol, and claude Opus designs. Preserve requested alias,
   harness identity, actual served model ID, included entitlement, and any
   harness differences separately. Reject missing or mismatched identities;
   prohibit silent substitution, fallback, and direct API readers.
3. Fake transports may exercise offline plumbing only. They must never launch
   a model, resolve credentials, probe an authenticated route, use hosted
   storage, or imply actual model parity or performance. No secrets may be
   read or provisioned. All evidence receipts remain local.
4. Prove identical canonical tool allowlists and schema digests, identical
   initial repo/history/cutoff, and fresh HOME/state per session. Use negative
   isolation checks for live checkout, credentials, host sockets, other
   sessions, hidden tests/gold, network, and hosted storage. Test hostile task
   content as data that cannot elevate instructions or expand permissions.
5. Predeclare positive timeout, token, turn, and output limits. Reject absent,
   invalid, exceeded, or unaccountable limits; kill descendants and fail closed.
   Verify missing served-ID and included-entitlement receipts block launch.
   Installed CLI releases and binary hashes, tool-schema digest, initial state,
   scorer pins, and residual gaps must be recorded. No release or schema pin
   should be inferred from documentation or a binary path.
6. Preserve first-attempt commands, stdout/stderr, exit codes, and outcome
   receipts, including failures. A test that fails then passes is flaky:
   report it by name and fix it if in scope; never retry until green.
7. Produce a separate exact-head **done** handoff for independent adversarial
   review after offline acceptance is complete and before any authenticated
   run. This blocked draft does not satisfy that handoff. No direct owner
   notification, merge, deployment, release, mirror, live hosted evidence,
   Turbopuffer, private data, or model inference is authorized.

## Requirements before any later authenticated proposal

This order does not authorize the first live pair. The standing 12-session
pilot is a later scope, requiring its own authorization after independent
review. A downstream proposal must enumerate, rather than assume:

- The actual installed Kit and allowed managed-harness releases and hashes;
  the explicit Neon/Sol/Opus aliases, route owners, and served-ID receipt
  mechanism. No model route was exercised by this preparation.
- Evidence of included subscription entitlements and no additional paid spend,
  obtained by a later authorized preflight without exposing credentials.
- An independently reviewed authenticated sandbox with minimal credential
  injection limited to the selected launch, no host workspace/socket access,
  no hidden scorer access, and model transport constrained separately from
  task/tool network access. Blanket network denial in offline probes does not
  demonstrate that later authenticated boundary.
- Exact positive wall-time/token/turn/output caps, effort policy, accounting,
  cancellation/descendant cleanup, and fail-closed behavior per real harness.
  Fake transport accounting is insufficient for authenticated cap claims.
- Frozen task/repo/history/cutoff/scorer/tool-schema manifests and fresh-state
  evidence, plus adversarial review and independent validator receipts for
  the exact candidate head. No task or scorer hashes exist at this stop.

## Governing standing priority and stop rules

The following instructions are carried unchanged from the governing order for
future proposals. They do not expand this draft's bounded offline authority.
Hindsight remains runtime halted; fixture results cannot authorize promotion.


NEW standing priority from Adam. Persist in checkpoint and lg14-eval/verify/final orders. Run realistic end-to-end memory evaluation IN KIT using Neon, Sol and Opus as the actual agents/readers. Separate versioned track from frozen controlled Qwen comparison. Coordinate with macbook/kit-2 to reuse harness and avoid overlap. At first free slot start lg14-eval in kit on non-graph pilot and harness, do not wait for graph merges or Hindsight. Keep lg14-semantic/extract running. Preflight installed Kit model routes, included subscriptions only, no new paid spend. Prefer native Kit with explicit model aliases and actual served ID receipts; if unavailable use Kit-managed agy Neon, codex Sol, claude Opus with identical Kit tool surface, record harness differences and separate results. No silent substitution or fallback. No custom direct API reader. Verify tool parity and no extra context. Isolated fresh sessions without live workspace access, public/synthetic corpus only, sandbox repo execution with hidden tests and gold outside agent access, no credential exposure. No untrusted task text in privileged agent. Pin releases and verify licenses/splits. Based on kit-2 priority lead VibeMemBench https://huggingface.co/datasets/Tongyi-ConvAI/VibeMemBench real coding transfer with prior histories and held-out tests. Add Kit multi-session failed-run to superseding fix to evidence incl distractors, wrong revisions and missing proof. Diagnose using https://github.com/HUST-AI-HYZ/MemoryAgentBench conflict resolution and https://github.com/yixuantt/MultiHop-RAG supporting evidence. LongMemEval stays calibration. First pilot two fixed public development tasks per model (coding plus conflict), memory disabled vs Kit Starter = 12 bounded sessions, validate one pair first. Same starting repo, cutoff, tools, budgets, effort policy and fresh state. No test case shopping. Add hybrid vs hybrid+graph on identical tasks when ready. Include Hindsight only after independent remedy and parity, halted currently; Mini v2 validation running. Primary within-model paired pass@1 and regressions on real tasks, evidence completeness/citations and abstention, latency, turns, tokens, failures. Show wins AND harms. Report ceiling if controls near perfect, predefine harder strata (history depth, conflict, distant joins), keep easy cases, no tuning on held-out. Preserve halt/challenge rules. First report route receipts, exact task pins, pilot outputs and blockers; avoid sweeping expensive runs. Do not let duplicated inventory leave work idle, report promptly.



## Standing experimental stop and challenge instruction
Persist this in every experiment order.HALT routine hill climbing and candidate promotion immediately if paired dev complete evidence recall@5 trails matched Hindsight or hybrid by >=10 percentage points on the full dev comparison, two rounds fail to improve, or any leakage, fabricated proof, broken parity or severe control regression occurs. Tiny fixtures only trigger investigation, no performance conclusions. Report gap with counts, uncertainty and failure examples to lyr. Freeze candidate, scorer, corpus and baseline pins. Require fresh independent adversarial review via hev review run and independent validator: try to disprove graph value and favored diagnosis; audit input parity, ingest loss, source mapping, truncation, time, scorer, errors and model/budget parity. Blind-review paired wins AND losses; identify stage via oracle evidence, graph-off, shuffled-edge and strong simple retrieval controls. Record competing hypotheses and falsifiers; run low-cost isolated dev-only diagnostics while promotion halted. Resume remaining bounded dev experiments only after independent challenge and reproducible evidence isolate a cause and a distinct predicted fix with predeclared success and rollback rules. If unresolved, exhausted or sealed miss, stay halted and report options. No test retuning or spend expansion.
No full dev comparison or tuning rounds exist yet; no measured halt threshold has been reached. No promotion authorized by fixture results. Instruction and frozen fixture path delivered via authorized dispatch say to active lg14-hindsight for preservation in reports/orders.
