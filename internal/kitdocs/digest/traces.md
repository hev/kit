---
id: "traces"
title: "Find prior work"
heading: null
group: null
order: 5
url: "/docs/traces"
anchor: null
terms: []
hash: "270ee9431c7a96ed08bd9e9a4249ca5e34b9ad55f0bb4ab462c80a47bcd9e609"
mode: "agent-primary"
facts: []
sources: [{"chunkId":"traces","url":"/docs/traces","anchor":null}]
---

## Search

```sh
hev traces search "why did the preflight fail"
```

Type what you remember. kit searches prompts, replies and tool calls across
every session and returns the chunks where the words turned up, with their
session.

Add `--also` with another phrasing of the same question. Up to eight phrasings
go in one request and are fused into one ranking. Pair a natural-language
phrasing with the literal tokens you expect, such as an error string, a flag or
a file name. On its own, kit matches every phrasing by words (BM25) over the
file archive, and the command says so, so a miss is not read as "nothing
exists". With a shared archive, each phrasing also gets a semantic leg that
matches meaning.

| Flag | Effect |
| --- | --- |
| `--also` | Another phrasing, fused in the same request. Repeatable. |
| `--since` | Only chunks from this window, such as `2h` or `7d`. |

### Search a dispatch order while signed in to Kit

```sh
hev traces search --order api-rate-limit-headers "why did the 429 test fail"
```

Use the bare dispatch order name, without a host prefix. Kit sends the exact
name to the hosted search endpoint (`GET /v1/traces/search`) for each phrasing.
The service filters by order before ranking and applying the result limit.
Kit returns the best passage per matching session. An unknown order yields no
results, and a failed scoped request returns an error.

Use `--also`, `--harness`, `--since`, `--top` or `--json` with this search.
The hosted search rounds `--since` up to 7, 30 or 90 days, then all time.
The flags `--plan`, `--workdir`, `--context`, `--regex`, `--host` and
`--namespace` are unavailable with signed-in order search.
