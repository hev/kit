---
name: hev-goodbye
description: Wrap up and cleanly close the current tmux session with hev close. Use when the user says goodbye, asks to close or wrap up the session, or asks to run hev close.
metadata:
  audience: all
---

Close a finished tmux session cleanly with `hev close` instead of leaving stale
sessions behind or killing tmux directly.

## Before closing

Briefly check for obvious loose ends before running `hev close`:

1. If working in a git repository, check `git status --short` for uncommitted or
   unpushed changes that would be forgotten.
2. Check for unread or un-acknowledged peer messages (`hev peers inbox --peek --json`).
3. Consider whether any decision, finding, or handoff note should be recorded on
   `hev board` so the next session does not lose it.

If anything would be lost or left unsaved, mention it clearly and ask the user
before closing.

## Closing

When nothing needs saving (or the user confirms):

- Give a brief closing line.
- Run `hev close` with no arguments to close the current tmux session (resolved
  from `$TMUX_PANE`), or run `hev close --dry-run` first if the user asked to
  preview what will be closed and notified.

```sh
hev close
hev close --dry-run
hev close --json
hev peers inbox --peek --json
```

## Rules

- Never use raw `tmux kill-session` to close a session; `hev close` enforces
  workspace scope, protects machinery/orchestrator sessions, closes your own
  session last, and sends redacted `[owner-closed]` handoff notices to
  orchestrators.
- Never close machinery, orchestrator, or other users' sessions.
- Outside tmux (when `$TMUX_PANE` is unset), `hev close` refuses without a
  `SESSION` argument; only pass explicit session names or IDs the user asked to
  close.
