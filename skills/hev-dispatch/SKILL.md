---
name: hev-dispatch
description: Write and follow dispatch orders. Use when routing implementation work, inspecting an order, or working as a dispatched worker with acceptance requirements.
metadata:
  audience: owner
---

Write an order with YAML frontmatter naming name, host, repo, base, harness, model, validation and reply. Add concrete Acceptance items. Use configured host names; never guess routing. Add `context: PATH` to name a context recipe in the repository; dispatch builds its bundle at launch and gives the worker the assembled context on standard input (`hev context --help`, `hev context review --run NAME`).

When you dispatch for a person and the order's repository has instruction files (AGENTS.md, CLAUDE.md, `.claude/agents`, `.claude/skills`, `.agents/skills`), follow the `hev-context` skill: run `hev context plan`, auto-narrow `recipe.json` to what the task needs, verify with `hev context build`, and dispatch immediately with `hev dispatch order.md --context-file narrowed.json`. Do not pause for a final confirmation or context check unless the user explicitly asked to review context first; interactive review is opt-in. Report the context digest afterward alongside the dispatch confirmation and a brief 1–2 line summary of what was kept/dropped, with byte savings. If `hev context plan` finds no instruction files, dispatch as usual without a recipe. If the person explicitly asks to use the full context, dispatch without `--context-file`, and the worker loads the files whole. `hev dispatch` itself never prompts; a person dispatching by hand is not asked anything.

To give one run skills from the host's skills shelf, add `skills: [pack/skill, ...]` to the order (or `"skills"` to its context recipe). Only those skills are linked into that worker's harness for the run; at most one may come from a `mode` pack. `hev skills shelf` on the host lists what is pinned (https://hevkit.com/docs/skills-shelf).

```sh
hev dispatch --help
hev dispatch hosts
hev dispatch order.md
hev dispatch show example-order
hev dispatch ls
hev dispatch say example-order --resolve db 'SQLite'
hev dispatch close example-order 'PR merged by hand'
hev dispatch order-b.md --supersedes HOST/example-order
hev steer example-order 'Scope changed: use candidate B' --level urgent
hev steer ls example-order
```

For independent validation, `hev dispatch validate SOURCE/NAME` uses
`[validation].host`. If `hev dispatch validate --help` lists `--validator-host`,
use `hev dispatch validate SOURCE/NAME --validator-host TARGET` for a separate
admitted validator. Never combine it with `--host`. With an unqualified name,
legacy `--host` selects the validator in a coordinator session and the source in an
orchestrator. Check the verdict against the current implementation head.

Workers read the full ../order.md, check ../inbox.md between steps, keep ../status.md current, and write ../report.md with acceptance evidence and named failures. Workers also write ../review-notes.json beside report.md, kit's anchored dispatch notes format with `head`: a short changeset summary, one summary per changed file, and annotations only where rationale helps a reviewer, with `author` = run name and model and `source` = run name. A review run writes each finding as an annotation tagged `["finding","fail"]` or `["finding","note"]` with `confidence`, sets `head` to the SHA it reviewed, and keeps the `VERDICT:` first line of report.md. Missing notes never fail a run. Review a run with `hev review run NAME --host HOST`. Follow explicit order instructions about commits and publishing. Never rerun a failed test just to obtain green.

Workers and orchestrator rounds may record durable progress with `hev dispatch journal MESSAGE` (`--kind progress|blocker|result|...`, `--head SHA`, `--round N`, `--json`; the order is detected inside a run or round, else pass `--name NAME`). Entries are redacted and bounded, and host-side hevd mirrors them with status.md lines and the report summary to the hosted order ledger; no key or network is needed in the worker. Read the timeline with `hev dispatch show NAME --journal` (also `journal` in `--json`), which works from the hosted ledger when the host is unreachable.

Workers end by making the last line of ../status.md exactly one marker: `done`, `blocked: <reason>`, or `needs-decision <KEY>: <question>`. Ask for a decision only when the order leaves a real choice open, and stop after writing it. A run that needs a decision shows as `needs-review`, and `ls` shows its key and question in the DECISION column. Answer it with `say NAME --resolve KEY ANSWER`, which records the answer and reworks the same branch and PR. Use plain `say` for other notes. A blocked run shows as `blocked` with its reason.

When all the work you are authorized to do is complete and only a human step remains (a merge, a `sudo` command, a deploy), end with `done`, not `blocked:`, and name the handoff in report.md. Use `blocked:` only when something stops you from finishing your own part.

Close the loop on runs whose work finished another way. `hev dispatch close NAME [REASON...]` (or `--reason`, `--superseded-by [HOST/]OTHER`, `--host`, `--json`) marks an ended run `closed`: a terminal state that `ls` hides by default, follow-through treats as settled, and the dashboard ranks with `done`. It settles an open decision without a rework, keeps the log, reports, worktree and the worker's own reason, and refuses while the run is running. A later `rework`, `retry` or `amend` starts a fresh attempt and reopens it. When a new order replaces an old run (a `-b` order, another host), dispatch it with `--supersedes [HOST/]OLD_NAME` (or `supersedes:` in the frontmatter): the new run joins the old run's trace unless `--trace` is set, and once it is admitted the old run is closed with `superseded_by` pointing at it. If that close fails, dispatch warns and the new run still goes ahead; close the old one by hand.

Before you pick up a repository's work yourself or dispatch a fresh order for it, check `hev dispatch ls` for that repository's open `blocked` and `needs-review` runs. Prefer `rework`, `amend` or `say --resolve` on the existing run. If you do take the work another way, `close` the old run, or dispatch with `--supersedes`, in the same turn, so it stops surfacing as needing you.

`say` is a note: the worker sees it at its next turn, which for a long headless run may be never. When facts change under a busy worker, use `hev steer NAME MESSAGE --level urgent`: it lands at the worker's next tool call and blocks its file writes, git commit/push, `hev dispatch` and `gh pr` writes until the worker acknowledges. `--level halt` ends its turn (the run shows `halted`); `--level redirect` halts, commits a checkpoint and reworks the same run with your message. `hev steer` prints the delivery the run gets; `ls` shows receipts as `q1 i0 a2` (queued, injected, acked). Reading inbox.md is not an acknowledgement.

When you are the worker and kit injects a steering message, read it, act on it, then run the exact ack command it gives (`hev steer ack ID`); mutating tool calls stay blocked until you do. Do not ack what you have not acted on. On a halt, call no more tools and end your turn with one line saying where you stopped.

Owners: a run's or orchestrator's `reply` names one session, and when that session is cleared its notices fail (`notify failed: ... no pane ... matches`). When asked, `hev dispatch ls --orphaned` and `hev orchestrate ls --orphaned` list open runs and live orchestrators whose owner is gone (an asleep host is not gone), each with its exact adopt command. `hev dispatch adopt NAME [--to HOST/SESSION]` re-points a run and retries its failed notice; `hev orchestrate adopt NAME [--host HOST]` re-points a live orchestrator to you without stopping it. `hev orchestrate retire` (old name `handoff`) ends an orchestrator; never use it to change the owner.
