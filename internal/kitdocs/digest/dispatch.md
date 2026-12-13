---
id: "dispatch"
title: "Watch a run"
heading: null
group: null
order: 1
url: "/docs/dispatch"
anchor: null
terms: []
hash: "ee8cbe89d651eaf59eb39b6edb0c4a652e355e3a0bf4a313999d13bb20d38ef0"
mode: "agent-primary"
facts: []
sources: [{"chunkId":"dispatch","url":"/docs/dispatch","anchor":null}]
---

## Watch a run

To find a past order, use `hev dispatch ls --all --match deploy`. The filter
matches part of the order name, ignoring case. Take the name and host from
a matching row and run `hev dispatch show NAME --host HOST` for the report.

```sh
hev dispatch ls
hev dispatch ls --all --json
hev dispatch show api-rate-limit-headers
hev dispatch logs api-rate-limit-headers -f
hev dispatch attach api-rate-limit-headers
hev dispatch hosts
```

- **`ls`** lists runs on every host, checked in parallel. By default it shows
  runs that are running, died, need review, or have validation pending,
  running or failed. `--all` adds finished runs. An unreachable host takes one
  line. Columns: name, host, state, validation, age, PR, trace, error.
- **`show NAME`** prints `meta.json`, `status.md`, `report.md`, `result.json`,
  `inbox.md`, `validation.json` and `verdict.json`, then a trace hint once the
  session ID is known. `--json` also includes `order.md`.
- **`logs NAME`** prints the harness output. `-f` follows it, fetching only new
  bytes, until the run ends.
- **`attach NAME`** attaches to the run's tmux session, over SSH for remote
  hosts. For a local host, inside tmux, it switches your client instead. For
  a Windows host it
  prints the log path and suggests `logs -f`.
- **`hosts`** shows cap, running, free slots, reachability and the installed
  `hev` version per host, and flags version mismatches.

Commands that take a NAME search every host. If the name exists on more than
one, pass `--host`.

If you know the exact name and want passages from its sessions, use
[`hev traces search --order NAME QUERY`](/docs/traces#search-a-dispatch-order-while-signed-in-to-kit).
To search across orders, leave off `--order`.
