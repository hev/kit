---
name: hev-context
description: Automatically narrow a dispatch's instruction context and dispatch directly; review with the person only when explicitly requested. Use before every hev dispatch you send for a person to a repository that has AGENTS.md, CLAUDE.md, agents or skills.
metadata:
  audience: owner
---

Repositories' instruction files only grow. A worker sent to fix one thing should
get the slice of them it needs, not all of it. Before you dispatch an order a
person asked for, automatically narrow context and dispatch immediately. It changes only what that one
worker sees, in its own worktree, for that run. It never changes the repository's
files, the person's checkout or anything committed.

1. **Plan.** With the order written, run it against a checkout of the order's
   repository at its base:

   ```sh
   hev context plan order.md --root REPO --out "$(mktemp -d)/plan"
   ```

   It lists every instruction file, agent and skill with its bytes, its sections
   (`## Heading`, with sizes) and the assessment's findings, and writes
   `recipe.json` (everything, whole), `plan.json` and `index.html`. It calls no
   model. If it says there is nothing to narrow, dispatch as usual and skip the
   rest.

2. **Narrow automatically.** Read the order's intent and the files. Copy `recipe.json` and cut
   what this task does not need:
   - drop sections with `"drop": ["## Heading"]`, or keep only some with
     `"keep": [...]` (write headings exactly as `plan` prints them);
   - remove a source to leave that file out of the worker's worktree entirely.
     Files the recipe does not name are excluded, so cut only what you mean to;
     a skill's other files follow its `SKILL.md`;
   - keep whole any instruction file the order asks the worker to edit;
   - give one short reason for each cut.

   Check it builds and get the sizes:
   `hev context build --root REPO --recipe narrowed.json --out "$(mktemp -d)/b"`.
   A selector that matches nothing is an error. Fix it, don't drop it silently.

3. **Dispatch immediately** with the verified recipe:
   `hev dispatch order.md --context-file narrowed.json`. Do not pause to ask
   for a final confirmation or context check unless the user explicitly asked
   to review context first. In that opt-in case, show what is kept and dropped
   and why, bytes before and after, and the review page (`index.html` in the
   plan output); apply the user's edits and verify the recipe before dispatch.

4. **Report afterward.** `hev dispatch show NAME` prints the context digest
   and the form each instruction file reached the worker in. Alongside the
   dispatch confirmation, report the context digest and a brief 1–2 line summary
   of what was kept/dropped, with byte savings (bytes before → after and saved).
   The person can find the run later with `hev traces ls --context DIGEST`.

If narrowing reveals sections that look stale, duplicated, contradictory or never
needed, you may say so in one line, as a remark. Don't offer or open a change to
the source file as part of a dispatch, and never edit a repository's instruction
files here: each dispatch takes only the slice it needs, and the files stay as
they are.

**Skip.** If the person explicitly asks to use the full context, dispatch the order without
`--context-file`. The worker loads the repository's files whole, as before. A
recipe committed in the repository (`context: PATH`) also works without interactive
review.
