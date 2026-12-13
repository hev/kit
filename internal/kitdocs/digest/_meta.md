---
version: 2
generatedAt: "2026-12-13T00:00:00.000Z"
contentHash: "853e6dc08376f62fc8f1c254878172bfb127b057f1a17808b9afcd3facb7ba0b"
suggestions: []
---

## Context

Selected public guides from https://hevkit.com/docs
## Overview

## Explore Kit offline

hev kit is becoming the **Software Factory OS**. Pick up work across agents and machines. Search traces for what others tried, check the board for decisions, coordinate with peers, then dispatch the next task and verify the evidence.

Run `hev ask` in any directory for a task guide. The guide and selected
public docs ship inside the binary. Reading them needs no login, daemon,
model or network. Check `hev COMMAND --help` for the flags in your build.
On older builds without `hev ask`, start with `hev --help`.

```sh
hev ask tree                # list topics
hev ask grep "search"       # rank topics by keyword
hev ask cat dispatch        # read one topic
```

### Agent task guide

- Coordinate with live agents. Run `hev peers`, then `hev peers read SESSION` before working in the same repo.
- Find prior work. Search session memory with `hev traces search --since 7d "flaky deploy"` and shared findings with `hev board search "flaky deploy"`.
- Find a past order by name with `hev dispatch ls --all --match deploy`, then read its report with `hev dispatch show NAME --host HOST`.
- Delegate work. Check capacity with `hev dispatch hosts` before sending `hev dispatch ORDER.md`.
- Check proof with `hev evidence search "checkout"` and `hev evidence show ID`.
- Find installed skills with `hev skills shelf` and `hev skills search "testing"`.
- Check for updates with `hev update --check`. For Homebrew releases use `brew upgrade hev/tap/hev`.
